package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	allowedIPsCache = map[string]bool{}
	lastDNSCheck    time.Time
	dnsMutex        sync.Mutex
	httpClient      = &http.Client{Timeout: 10 * time.Second}
)

func checkUrlHealth(targetUrl string) bool {
	resp, err := httpClient.Head(targetUrl)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode < 400 {
			return true
		}
	}
	return false
}

func getAllowedIPs() (map[string]bool, bool) {
	configLock.RLock()
	ips := Config.AllowedIPs
	domains := Config.AllowedDomains
	configLock.RUnlock()
	if len(ips) == 0 && len(domains) == 0 {
		return nil, false
	}
	dnsMutex.Lock()
	defer dnsMutex.Unlock()
	now := time.Now()
	if now.Sub(lastDNSCheck) > 5*time.Minute {
		newIPs := map[string]bool{"127.0.0.1": true, "::1": true}
		for _, ip := range ips {
			newIPs[ip] = true
		}
		for _, dom := range domains {
			resolvedIPs, err := net.LookupIP(dom)
			if err == nil {
				for _, ip := range resolvedIPs {
					newIPs[ip.String()] = true
				}
			}
		}
		allowedIPsCache = newIPs
		lastDNSCheck = now
	}
	return allowedIPsCache, true
}

func invalidateAllowedIPsCache() {
	dnsMutex.Lock()
	lastDNSCheck = time.Time{}
	dnsMutex.Unlock()
}

func handleProxy(w http.ResponseWriter, r *http.Request) {
	// Forwarding headers are client-controlled unless a trusted reverse proxy
	// overwrites them. Use the socket peer for the whitelist decision.
	clientIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		clientIP = r.RemoteAddr
	}
	if ip := net.ParseIP(clientIP); ip != nil {
		clientIP = ip.String()
	}

	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	sourceID := parts[0]
	channelID := parts[1]
	// Remove ALL extensions for the key lookup
	cleanID := channelID
	if idx := strings.Index(cleanID, "."); idx != -1 {
		cleanID = cleanID[:idx]
	}

	key := fmt.Sprintf("%s:%s", sourceID, cleanID)

	// === MULTI-ID AUTO-DISCOVERY ===
	// Instead of rewriting the stream key and losing TVH tracking, we collect ALL known IDs
	// for this channel's name. We'll generate local source URLs for every single ID.
	// The stream producer will then naturally test them all and play the first one that returns 200 OK.
	var targetIDs []string
	targetIDs = append(targetIDs, cleanID)

	channelNamesLock.RLock()
	originalName := ChannelNames[key]
	channelNamesLock.RUnlock()

	if originalName != "" {
		norm := NormalizeChannelName(originalName)

		currentIDsLock.RLock()
		altIDs := CurrentIDs[fmt.Sprintf("%s:%s", sourceID, norm)]
		for _, altID := range altIDs {
			if altID != cleanID {
				targetIDs = append(targetIDs, altID)
			}
		}
		currentIDsLock.RUnlock()

		if len(targetIDs) > 1 {
			// Sort numerically descending to try the NEWEST stream ID first,
			// BUT ALWAYS keep the explicitly requested cleanID at index 0!
			for i := 1; i < len(targetIDs)-1; i++ {
				for j := i + 1; j < len(targetIDs); j++ {
					var id1, id2 int
					fmt.Sscanf(targetIDs[i], "%d", &id1)
					fmt.Sscanf(targetIDs[j], "%d", &id2)
					if id2 > id1 {
						targetIDs[i], targetIDs[j] = targetIDs[j], targetIDs[i]
					}
				}
			}
			log.Printf("ID Discovery: Stream %s ('%s') has %d possible IDs. Trying requested %s first, then newest alternates: %v", key, originalName, len(targetIDs), cleanID, targetIDs)
		}
	}

	log.Printf("Proxy Request from %s | Key: %s | Path: %s", clientIP, key, r.URL.Path)

	allowedIPs, enforcementEnabled := getAllowedIPs()
	if enforcementEnabled && !isConfiguredIPAllowed(clientIP, allowedIPs) {
		log.Printf("FORBIDDEN: Access denied for IP %s", clientIP)
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}

	configLock.RLock()
	redirectMode := Config.RedirectMode
	sourceUrls := Config.Sources[sourceID]
	configLock.RUnlock()

	// External Bypass (302 Redirect)
	if redirectMode && !strings.Contains(r.URL.RawQuery, "proxy=1") {
		if len(sourceUrls) > 0 {
			u := strings.Replace(sourceUrls[0], "{channel_id}", cleanID, -1)
			log.Printf("Bypassing %s -> %s", key, u)
			http.Redirect(w, r, u, http.StatusFound)
			return
		}
	}

	streamsLock.Lock()
	s, exists := streams[key]
	if !exists {
		configLock.RLock()
		autoFallback := Config.AutoFallback
		fallbackMode := Config.FallbackMode
		internalM3u8 := Config.InternalM3u8
		configLock.RUnlock()

		var urls []string
		if fallbackMode {
			urls = []string{FallbackURL}
		} else {
			// 1. Add local sources for ALL target IDs
			for _, tID := range targetIDs {
				for _, u := range sourceUrls {
					finalUrl := strings.Replace(u, "{channel_id}", tID, -1)
					if internalM3u8 && strings.HasSuffix(finalUrl, ".ts") {
						m3u8Url := strings.TrimSuffix(finalUrl, ".ts") + ".m3u8"
						urls = append(urls, m3u8Url)
					}
					urls = append(urls, finalUrl)
				}
			}

			if autoFallback {
				urls = append(urls, FallbackURL)
			}
		}

		s = &Stream{Key: key, Urls: urls, Clients: make(map[chan []byte]context.Context), Created: time.Now(), LastDataTime: time.Now()}
		streams[key] = s
	}
	streamsLock.Unlock()

	clientChan := make(chan []byte, BufferQueueSize)
	s.Mu.Lock()
	s.Clients[clientChan] = r.Context()
	clientsCount := len(s.Clients)
	// Snapshot the in-progress GOP so this client can be primed to a decodable start
	// instead of landing mid-GOP; taken under the same lock as registration so no
	// producer chunk is ever missed or duplicated relative to this snapshot.
	primingData := append([]byte(nil), s.GopBuffer...)
	s.Mu.Unlock()

	if !exists {
		go startProducer(s)
	}

	RecordStreamStart(key)
	connectTime := time.Now()

	defer func() {
		s.Mu.Lock()
		delete(s.Clients, clientChan)
		clientsCount = len(s.Clients)
		s.Mu.Unlock()

		duration := int64(time.Since(connectTime).Seconds())
		RecordStreamEnd(key, duration)

		if clientsCount == 0 {
			time.AfterFunc(CleanupDelay, func() { cleanupStream(key) })
		}
	}()

	// Wait for stream to become active
	waitStart := time.Now()
	var gopDeadline time.Time
	for {
		s.Mu.RLock()
		// Send headers as soon as we have ANY data, otherwise TVHeadend's 10-second HTTP connection timeout kills the request
		hasData := s.CurrentBytesRead > 0
		gopReady := s.GopReady
		s.Mu.RUnlock()
		if gopReady {
			break
		}
		if hasData {
			// Data is flowing but hasn't landed on a keyframe boundary yet. Give it a short
			// window to do so before falling through - starting mid-frame is why some DVR
			// recordings come out with no video track at all (TVH's initial probe finds no
			// decodable video in the first bytes it sees). Bounded so we still beat TVH's
			// ~10s HTTP timeout even in the worst case.
			if gopDeadline.IsZero() {
				gopDeadline = time.Now().Add(3 * time.Second)
			}
			if time.Now().After(gopDeadline) {
				break
			}
		}
		if time.Since(waitStart) > 30*time.Second {
			log.Printf("Stream Timeout for %s: no data after 30s", key)
			http.Error(w, "Stream Timeout", http.StatusGatewayTimeout)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	conn, bufrw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	bufrw.WriteString("HTTP/1.0 200 OK\r\nContent-Type: video/mp2t\r\nConnection: keep-alive\r\n\r\n")
	bufrw.Flush()

	if len(primingData) > 0 {
		conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
		if _, err := conn.Write(primingData); err != nil {
			return
		}
		atomic.AddInt64(&s.EgressBytes, int64(len(primingData)))
	}

	var bytesSent int64
	lastWrite := time.Now()

	for {
		select {
		case chunk, ok := <-clientChan:
			if !ok {
				// Channel closed by proxy (e.g., source failover to force client reconnect)
				return
			}
			bytesSent += int64(len(chunk))

			// Artificial bottleneck: Limit to ~10 MB/s (80 Mbps) to prevent TVH buffering on burst.
			// Evaluated every 500 KB to avoid OS sleep precision issues (1ms sleep is often 15ms in reality).
			if bytesSent >= 500000 {
				elapsed := time.Since(lastWrite)
				// 500 KB at 10 MB/s = 50 milliseconds
				if elapsed < 50*time.Millisecond {
					time.Sleep((50 * time.Millisecond) - elapsed)
				}
				bytesSent = 0
				lastWrite = time.Now()
			}

			conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
			if _, err := conn.Write(chunk); err != nil {
				return
			}
			atomic.AddInt64(&s.EgressBytes, int64(len(chunk)))
		case <-time.After(time.Second):
			// The source is gone or being replaced. Keep the connection alive;
			// a dead client is noticed by the failing write.
			s.Mu.RLock()
			active := s.Active
			s.Mu.RUnlock()
			if !active {
				return
			}
			conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
			if _, err := conn.Write(tsNullPackets); err != nil {
				return
			}
		}
	}
}

func isConfiguredIPAllowed(clientIP string, allowed map[string]bool) bool {
	if allowed[clientIP] {
		return true
	}
	client := net.ParseIP(clientIP)
	if client == nil {
		return false
	}
	configLock.RLock()
	defer configLock.RUnlock()
	for _, entry := range Config.AllowedIPs {
		_, network, err := net.ParseCIDR(entry)
		if err == nil && network.Contains(client) {
			return true
		}
	}
	return false
}
