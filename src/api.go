package main

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	aiRateMu      sync.Mutex
	aiRateHistory = map[string][]time.Time{}
)

const aiRateLimitMessage = "AI request rate limit exceeded"

func sendJSON(w http.ResponseWriter, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(data)
}

// Protect every non-UI route with the server-side bearer token.
func apiAuthMiddleware(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
		if r.Method == http.MethodGet && (isUIRequestPath(r.URL.Path) || isHoneypotPath(r.URL.Path)) {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPost && isUIPostPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		publicPlaylist := r.Method == http.MethodGet && (strings.HasPrefix(r.URL.Path, "/api/playlist/") || strings.HasSuffix(r.URL.Path, "/playlist.m3u"))
		if publicPlaylist && (isLoopbackPeer(r.RemoteAddr) || isAllowedAPIClient(r.RemoteAddr)) {
			next.ServeHTTP(w, r)
			return
		}
		// Anything that is not the API looks like an ordinary missing page, so
		// scanners learn nothing from a 401.
		if !strings.HasPrefix(r.URL.Path, "/api/") && !strings.HasSuffix(r.URL.Path, "/playlist.m3u") {
			http.NotFound(w, r)
			return
		}
		if hasValidSession(r) && sameOrigin(r) {
			next.ServeHTTP(w, r)
			return
		}
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if len(auth) != len(token) || subtle.ConstantTimeCompare([]byte(auth), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="TVHeadend Proxy API"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isAllowedAPIClient(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	allowed, enforcementEnabled := getAllowedIPs()
	return enforcementEnabled && isConfiguredIPAllowed(ip.String(), allowed)
}

func isLoopbackPeer(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func allowAIRequest(remoteAddr string) bool {
	peer, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		peer = remoteAddr
	}
	now := time.Now()
	cutoff := now.Add(-time.Hour)
	aiRateMu.Lock()
	defer aiRateMu.Unlock()
	history := aiRateHistory[peer][:0]
	for _, at := range aiRateHistory[peer] {
		if at.After(cutoff) {
			history = append(history, at)
		}
	}
	if len(history) >= 10 {
		aiRateHistory[peer] = history
		return false
	}
	aiRateHistory[peer] = append(history, now)
	return true
}

func isSupportedEngine(engine string) bool {
	switch engine {
	case "http", "ffmpeg", "tsduck", "gstreamer":
		return true
	default:
		return false
	}
}

func setupAPIRoutes(mux *http.ServeMux) {
	setupLoginRoutes(mux)
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		streamsLock.RLock()
		defer streamsLock.RUnlock()

		totalClients := 0
		fallbackCount := 0
		var streamList []map[string]interface{}

		for key, s := range streams {
			s.Mu.RLock()
			clients := len(s.Clients)
			urlStr := "N/A"
			if len(s.Urls) > 0 && s.CurrentUrlIdx < len(s.Urls) {
				urlStr = s.Urls[s.CurrentUrlIdx]
			}
			onFallback := s.OnFallback
			age := time.Since(s.Created).Seconds()
			lastRetry := s.LastRetry

			egressBytes := atomic.LoadInt64(&s.EgressBytes)

			mbps := s.CurrentBitrate
			s.Mu.RUnlock()

			kbps := 0
			if age > 0 {
				nC := clients
				if nC < 1 {
					nC = 1
				}
				kbps = int((float64(egressBytes) * 8.0 / 1000.0) / age / float64(nC))
			}

			totalClients += clients
			if onFallback {
				fallbackCount++
			}

			var nextRetry interface{} = nil
			if onFallback && !lastRetry.IsZero() {
				nr := int(lastRetry.Add(SourceRetryInterval).Sub(time.Now()).Seconds())
				if nr < 0 {
					nr = 0
				}
				nextRetry = nr
			}

			streamList = append(streamList, map[string]interface{}{
				"key":         key,
				"clients":     clients,
				"age":         int(age),
				"url":         urlStr,
				"on_fallback": onFallback,
				"next_retry":  nextRetry,
				"kbps":        kbps,
				"mbps":        mbps,
			})
		}

		if streamList == nil {
			streamList = make([]map[string]interface{}, 0)
		}

		cooldownsLock.RLock()
		var cdList []map[string]interface{}
		now := time.Now()
		for k, v := range cooldowns {
			if v.After(now) {
				cdList = append(cdList, map[string]interface{}{
					"key":       k,
					"remaining": int(v.Sub(now).Seconds()),
				})
			}
		}
		cooldownsLock.RUnlock()

		if cdList == nil {
			cdList = make([]map[string]interface{}, 0)
		}

		configLock.RLock()
		fm := Config.FallbackMode
		af := Config.AutoFallback
		rm := Config.RedirectMode
		im := Config.InternalM3u8
		eng := Config.Engine
		usePx := Config.UseProxiesForStreams
		if eng == "" {
			eng = "http"
		}
		configLock.RUnlock()

		wsStatsLock.RLock()
		stats := wsStats
		wsStatsLock.RUnlock()

		sendJSON(w, map[string]interface{}{
			"streams":          streamList,
			"total_streams":    len(streamList),
			"total_clients":    totalClients,
			"fallback_streams": fallbackCount,
			"fallback_mode":    fm,
			"auto_fallback":    af,
			"redirect_mode":    rm,
			"internal_m3u8":    im,
			"use_proxies":      usePx,
			"engine":           eng,
			"webshare_stats":   stats,
			"retry_interval":   int(SourceRetryInterval.Seconds()), "uptime": int(time.Since(startTime).Seconds()),
			"cooldowns": cdList,
		})
	})

	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		configLock.RLock()
		publicConfig := Config
		publicConfig.GeminiAPIKey = ""
		publicConfig.OllamaAPIKey = ""
		publicConfig.WebshareAPIKey = ""
		sendJSON(w, publicConfig)
		configLock.RUnlock()
	})

	mux.HandleFunc("POST /api/config", func(w http.ResponseWriter, r *http.Request) {
		var data AppConfig
		var fields map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
			http.Error(w, "Invalid config JSON", http.StatusBadRequest)
			return
		}
		configJSON, err := json.Marshal(fields)
		if err != nil {
			http.Error(w, "Invalid config JSON", http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal(configJSON, &data); err != nil {
			http.Error(w, "Invalid config JSON", http.StatusBadRequest)
			return
		}
		if _, ok := fields["engine"]; ok && !isSupportedEngine(data.Engine) {
			http.Error(w, "Unsupported engine", http.StatusBadRequest)
			return
		}
		if fields != nil {
			configLock.Lock()
			if proxyExternallyExposed && (fields["allowed_ips"] != nil || fields["allowed_domains"] != nil) {
				newIPs := Config.AllowedIPs
				newDomains := Config.AllowedDomains
				if data.AllowedIPs != nil {
					newIPs = data.AllowedIPs
				}
				if data.AllowedDomains != nil {
					newDomains = data.AllowedDomains
				}
				if len(newIPs) == 0 && len(newDomains) == 0 {
					configLock.Unlock()
					http.Error(w, "Cannot clear the IP/domain allowlist while the stream proxy listens externally", http.StatusBadRequest)
					return
				}
			}
			if data.Sources != nil {
				Config.Sources = data.Sources
			}
			if _, ok := fields["fallback_mode"]; ok {
				Config.FallbackMode = data.FallbackMode
			}
			if _, ok := fields["auto_fallback"]; ok {
				Config.AutoFallback = data.AutoFallback
			}
			if _, ok := fields["redirect_mode"]; ok {
				Config.RedirectMode = data.RedirectMode
			}
			if _, ok := fields["internal_m3u8"]; ok {
				Config.InternalM3u8 = data.InternalM3u8
			}
			if _, ok := fields["engine"]; ok {
				Config.Engine = data.Engine
			}
			if data.TVHeadend.URL != "" {
				Config.TVHeadend = data.TVHeadend
			}
			if data.Proxies != nil {
				Config.Proxies = data.Proxies
			}
			if data.Ppproxies != nil {
				Config.Ppproxies = data.Ppproxies
			}
			if data.AllowedIPs != nil {
				Config.AllowedIPs = data.AllowedIPs
			}
			if data.AllowedDomains != nil {
				Config.AllowedDomains = data.AllowedDomains
			}
			if _, ok := fields["use_proxies_for_streams"]; ok {
				Config.UseProxiesForStreams = data.UseProxiesForStreams
			}
			if data.GeminiAPIKey != "" {
				Config.GeminiAPIKey = data.GeminiAPIKey
			}
			if data.WebshareAPIKey != "" {
				Config.WebshareAPIKey = data.WebshareAPIKey
			}
			configLock.Unlock()
			if _, ipsChanged := fields["allowed_ips"]; ipsChanged {
				invalidateAllowedIPsCache()
			}
			if _, domainsChanged := fields["allowed_domains"]; domainsChanged {
				invalidateAllowedIPsCache()
			}

			detectXtream()
			saveConfig()
		}
		sendJSON(w, map[string]bool{"success": true})
	})

	mux.HandleFunc("GET /api/sources", func(w http.ResponseWriter, r *http.Request) {
		configLock.RLock()
		sendJSON(w, map[string]interface{}{"sources": Config.Sources})
		configLock.RUnlock()
	})

	mux.HandleFunc("POST /api/sources", func(w http.ResponseWriter, r *http.Request) {
		var data struct {
			Sources map[string][]string `json:"sources"`
		}
		if err := json.NewDecoder(r.Body).Decode(&data); err == nil && data.Sources != nil {
			configLock.Lock()
			Config.Sources = data.Sources
			configLock.Unlock()
			detectXtream()
			saveConfig()
		}
		sendJSON(w, map[string]bool{"success": true})
	})

	mux.HandleFunc("DELETE /api/sources/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		configLock.Lock()
		if _, exists := Config.Sources[id]; exists {
			delete(Config.Sources, id)
			configLock.Unlock()
			saveConfig()
		} else {
			configLock.Unlock()
		}
		sendJSON(w, map[string]bool{"success": true})
	})

	mux.HandleFunc("DELETE /api/streams/{key...}", func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		cleanupStream(key)
		sendJSON(w, map[string]bool{"success": true})
	})

	mux.HandleFunc("POST /api/fallback", func(w http.ResponseWriter, r *http.Request) {
		configLock.Lock()
		Config.FallbackMode = !Config.FallbackMode
		fm := Config.FallbackMode
		configLock.Unlock()
		saveConfig()
		log.Printf("Fallback mode: %v", fm)
		sendJSON(w, map[string]bool{"fallback_mode": fm})
	})

	mux.HandleFunc("POST /api/auto-fallback", func(w http.ResponseWriter, r *http.Request) {
		configLock.Lock()
		Config.AutoFallback = !Config.AutoFallback
		af := Config.AutoFallback
		configLock.Unlock()
		saveConfig()
		log.Printf("Auto-fallback: %v", af)
		sendJSON(w, map[string]bool{"auto_fallback": af})
	})

	mux.HandleFunc("POST /api/redirect", func(w http.ResponseWriter, r *http.Request) {
		configLock.Lock()
		Config.RedirectMode = !Config.RedirectMode
		rm := Config.RedirectMode
		configLock.Unlock()
		saveConfig()
		log.Printf("External Redirect mode: %v", rm)
		sendJSON(w, map[string]bool{"redirect_mode": rm})
	})

	mux.HandleFunc("POST /api/internal_m3u8", func(w http.ResponseWriter, r *http.Request) {
		configLock.Lock()
		Config.InternalM3u8 = !Config.InternalM3u8
		im := Config.InternalM3u8
		configLock.Unlock()
		saveConfig()
		log.Printf("Internal M3U8 mode: %v", im)
		sendJSON(w, map[string]bool{"internal_m3u8": im})
	})

	mux.HandleFunc("POST /api/toggle_proxy", func(w http.ResponseWriter, r *http.Request) {
		configLock.Lock()
		Config.UseProxiesForStreams = !Config.UseProxiesForStreams
		up := Config.UseProxiesForStreams
		configLock.Unlock()
		saveConfig()
		log.Printf("Use Proxies For Streams: %v", up)
		sendJSON(w, map[string]bool{"use_proxies": up})
	})

	mux.HandleFunc("POST /api/engine", func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err == nil && isSupportedEngine(data["engine"]) {
			configLock.Lock()
			Config.Engine = data["engine"]
			eng := Config.Engine
			configLock.Unlock()
			saveConfig()
			log.Printf("Engine set to: %s", eng)
			sendJSON(w, map[string]string{"engine": eng})
		} else {
			http.Error(w, "Bad request", 400)
		}
	})

	mux.HandleFunc("GET /api/xtream/providers", func(w http.ResponseWriter, r *http.Request) {
		configLock.RLock()
		sendJSON(w, map[string]interface{}{"providers": Config.XtreamProviders})
		configLock.RUnlock()
	})

	mux.HandleFunc("GET /api/xtream/providers/{id}/info", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		configLock.RLock()
		provider, exists := Config.XtreamProviders[id]
		configLock.RUnlock()
		if !exists {
			http.Error(w, `{"error":"Not found"}`, 404)
			return
		}
		info := xtreamAPI(provider, "", nil)
		if info != nil {
			sendJSON(w, map[string]interface{}{"info": info})
		} else {
			sendJSON(w, map[string]interface{}{"error": "Failed"})
		}
	})

	mux.HandleFunc("GET /api/xtream/providers/{id}/categories", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		configLock.RLock()
		provider, exists := Config.XtreamProviders[id]
		configLock.RUnlock()
		if !exists {
			http.Error(w, `{"error":"Not found"}`, 404)
			return
		}
		catType := r.URL.Query().Get("type")
		if catType == "" {
			catType = "live"
		}
		cats := getCategories(provider, catType)
		if cats == nil {
			cats = make([]map[string]interface{}, 0)
		}
		sendJSON(w, map[string]interface{}{"categories": cats})
	})

	mux.HandleFunc("GET /api/xtream/providers/{id}/streams", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		configLock.RLock()
		provider, exists := Config.XtreamProviders[id]
		configLock.RUnlock()
		if !exists {
			http.Error(w, `{"error":"Not found"}`, 404)
			return
		}
		catID := r.URL.Query().Get("category_id")
		streamType := r.URL.Query().Get("type")
		if streamType == "" {
			streamType = "live"
		}
		streamsData := getStreams(provider, catID, streamType)
		if streamsData == nil {
			streamsData = make([]interface{}, 0)
		}
		sendJSON(w, map[string]interface{}{"streams": streamsData})
	})

	mux.HandleFunc("GET /api/xtream/providers/{id}/epg/{stream_id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		streamID := r.PathValue("stream_id")
		configLock.RLock()
		provider, exists := Config.XtreamProviders[id]
		configLock.RUnlock()
		if !exists {
			http.Error(w, `{"error":"Not found"}`, 404)
			return
		}
		epg := getEpg(provider, streamID)
		sendJSON(w, map[string]interface{}{"epg": epg})
	})

	mux.HandleFunc("GET /api/xtream/providers/{id}/epg.xml", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		categoryID := r.URL.Query().Get("category_id")

		configLock.RLock()
		provider, exists := Config.XtreamProviders[id]
		configLock.RUnlock()

		if !exists {
			http.Error(w, "Provider not found", 404)
			return
		}

		filterEpg(w, provider, categoryID)
	})

	mux.HandleFunc("POST /api/xtream/test", func(w http.ResponseWriter, r *http.Request) {
		var data map[string]string
		if err := json.NewDecoder(r.Body).Decode(&data); err == nil {
			provider := Provider{
				URL:      data["url"],
				Username: data["username"],
				Password: data["password"],
			}
			res := xtreamAPI(provider, "", nil)
			if res != nil {
				sendJSON(w, map[string]interface{}{"success": true, "data": res})
				return
			}
		}
		sendJSON(w, map[string]interface{}{"error": "Failed"})
	})

	mux.HandleFunc("GET /api/xtream/providers/{id}/category/{category_id}/playlist.m3u", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		categoryID := r.PathValue("category_id")
		configLock.RLock()
		provider, exists := Config.XtreamProviders[id]
		configLock.RUnlock()
		if !exists {
			http.Error(w, `{"error":"Provider not found"}`, 404)
			return
		}

		if provider.SourceID == "" {
			http.Error(w, `{"error":"Provider has no source_id configured"}`, 500)
			return
		}

		streamsData := getStreams(provider, categoryID, "live")
		if streamsData == nil {
			http.Error(w, `{"error":"No streams found in this category"}`, 404)
			return
		}

		proxyHost := strings.Split(r.Host, ":")[0]
		if proxyHost == "" {
			proxyHost = "localhost"
		}

		var m3uLines []string
		m3uLines = append(m3uLines, "#EXTM3U")

		for _, item := range streamsData {
			if m, ok := item.(map[string]interface{}); ok {
				var streamID string
				if val, ok := m["stream_id"]; ok && val != nil {
					if f, isFloat := val.(float64); isFloat {
						streamID = fmt.Sprintf("%.0f", f)
					} else {
						streamID = fmt.Sprintf("%v", val)
					}
				} else if val, ok := m["id"]; ok && val != nil {
					if f, isFloat := val.(float64); isFloat {
						streamID = fmt.Sprintf("%.0f", f)
					} else {
						streamID = fmt.Sprintf("%v", val)
					}
				}

				streamName := fmt.Sprintf("%v", m["name"])
				if IsCategorySeparator(streamName) {
					continue
				}

				epgID := fmt.Sprintf("%v", m["epg_channel_id"])
				if epgID == "<nil>" {
					epgID = ""
				}

				stripCountry := r.URL.Query().Get("strip_country") == "1"
				displayName := CleanChannelNameForM3U(streamName, stripCountry)
				extinf := fmt.Sprintf(`#EXTINF:-1 tvg-id="%s" tvg-name="%s",%s`, epgID, displayName, displayName)
				m3uLines = append(m3uLines, extinf)

				proxyURL := fmt.Sprintf("http://%s:%d/%s/%s.ts", proxyHost, ProxyPort, provider.SourceID, streamID)
				m3uLines = append(m3uLines, proxyURL)
			}
		}

		m3uContent := strings.Join(m3uLines, "\n")
		w.Header().Set("Content-Type", "audio/mpegurl")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="playlist_%s.m3u"`, categoryID))
		w.Write([]byte(m3uContent))
	})

	mux.HandleFunc("GET /api/epg/mapping", func(w http.ResponseWriter, r *http.Request) {
		epgMappingLock.RLock()
		defer epgMappingLock.RUnlock()
		sendJSON(w, EPGMapping)
	})

	mux.HandleFunc("PUT /api/epg/mapping", func(w http.ResponseWriter, r *http.Request) {
		var data struct {
			Channel string `json:"channel"`
			EpgID   string `json:"epg_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			http.Error(w, `{"error":"invalid JSON"}`, 400)
			return
		}
		if data.Channel == "" {
			http.Error(w, `{"error":"channel is required"}`, 400)
			return
		}
		epgMappingLock.Lock()
		EPGMapping[data.Channel] = data.EpgID
		epgMappingLock.Unlock()
		saveEpgMapping()
		sendJSON(w, map[string]bool{"ok": true})
	})

	mux.HandleFunc("DELETE /api/epg/mapping", func(w http.ResponseWriter, r *http.Request) {
		var data struct {
			Channel string `json:"channel"`
		}
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			http.Error(w, `{"error":"invalid JSON"}`, 400)
			return
		}
		if data.Channel == "" {
			http.Error(w, `{"error":"channel is required"}`, 400)
			return
		}
		epgMappingLock.Lock()
		delete(EPGMapping, data.Channel)
		epgMappingLock.Unlock()
		clearAIMatchCache()
		saveEpgMapping()
		sendJSON(w, map[string]bool{"ok": true})
	})

	mux.HandleFunc("GET /api/stats", func(w http.ResponseWriter, r *http.Request) {
		stats := GetChannelStats()
		sendJSON(w, stats)
	})

	mux.HandleFunc("DELETE /api/stats", func(w http.ResponseWriter, r *http.Request) {
		ClearStats()
		sendJSON(w, map[string]bool{"success": true})
	})

	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if isUIRequestPath(r.URL.Path) {
			// fall through to the real admin UI below
		} else if serveHoneypot(w, r) {
			return
		} else {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		session := hasValidSession(r)
		if loginEnabled() && !session {
			renderLogin(w, http.StatusOK, "")
			return
		}

		// 1. Try local file in src directory (allows manual UI overrides), else the embedded page.
		page := defaultHTML
		if data, err := os.ReadFile("src/index.html"); err == nil {
			page = data
		}
		if len(page) > 0 {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if session {
				page = bytes.Replace(page, []byte("<head>"), []byte(`<head><meta name="panel-session" content="1">`), 1)
			}
			w.Write(page)
			return
		}

		// 3. Fallback to basic JSON if everything else fails
		sendJSON(w, map[string]string{"status": "running", "version": "3.0 (Go Production)"})
	})
}
