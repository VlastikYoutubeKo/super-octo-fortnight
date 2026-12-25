package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type Stream struct {
	Key                 string
	Urls                []string
	Clients             map[chan []byte]context.Context
	Mu                  sync.RWMutex
	CancelFunc          context.CancelFunc
	LastDataTime        time.Time
	Created             time.Time
	OnFallback          bool
	CurrentUrlIdx       int
	Active              bool
	LastRetry           time.Time
	CurrentBytesRead    int64
	CurrentProcessStart time.Time
	CurrentBitrate      float64
	EgressBytes         int64  // total bytes written to clients (atomic); drives the real consumed-bitrate display
	GopBuffer           []byte // raw bytes since the last detected keyframe boundary; primes new/reconnecting clients so they don't land mid-GOP with a frozen decoder
	GopReady            bool   // true once GopBuffer has been aligned to a real keyframe boundary at least once for the current source attempt
}

const maxGopBufferBytes = 8 * 1024 * 1024 // safety cap if a keyframe boundary is never found (e.g. non-standard encoder)

// tsPacketIsKeyframeStart reports whether a 188-byte MPEG-TS packet marks the start of a
// random-access (keyframe) unit, per the adaptation field's random_access_indicator.
func tsPacketIsKeyframeStart(pkt []byte) bool {
	if len(pkt) < 6 || pkt[0] != 0x47 {
		return false
	}
	pusi := pkt[1]&0x40 != 0
	afc := (pkt[3] >> 4) & 0x3
	if !pusi || afc < 2 { // no adaptation field present
		return false
	}
	adaptLen := pkt[4]
	if adaptLen == 0 {
		return false
	}
	return pkt[5]&0x40 != 0 // random_access_indicator
}

// updateGopBuffer keeps a rolling buffer starting at the most recent keyframe boundary, so a
// client that (re)joins a hot stream can be primed straight to a decodable point instead of
// landing mid-GOP, which otherwise shows as a frozen/black frame until the next keyframe.
// Must be called with s.Mu held.
func updateGopBuffer(s *Stream, chunk []byte) {
	lastBoundary := -1
	for off := 0; off+188 <= len(chunk); off += 188 {
		if tsPacketIsKeyframeStart(chunk[off : off+188]) {
			lastBoundary = off
		}
	}
	if lastBoundary >= 0 {
		s.GopBuffer = append([]byte(nil), chunk[lastBoundary:]...)
		s.GopReady = true
	} else {
		s.GopBuffer = append(s.GopBuffer, chunk...)
		if len(s.GopBuffer) > maxGopBufferBytes {
			s.GopBuffer = nil
		}
	}
}

func startProducer(s *Stream) {
	s.Mu.Lock()
	if s.Active {
		s.Mu.Unlock()
		return
	}
	s.Active = true
	s.Mu.Unlock()

	log.Printf("Starting stable producer: %s", s.Key)

	idx := 0
	var lastGood time.Time // when a real source last delivered data; zero until one has
	for {
		s.Mu.RLock()
		if !s.Active {
			s.Mu.RUnlock()
			break
		}
		urlsLen := len(s.Urls)
		if urlsLen == 0 {
			s.Mu.RUnlock()
			time.Sleep(1 * time.Second)
			continue
		}
		if idx >= urlsLen {
			idx = 0 // loop back to the beginning
		}
		srcUrl := s.Urls[idx]
		s.Mu.RUnlock()

		// A channel that was playing gets a few more rounds over the real sources
		// before the placeholder video ends up in somebody's recording.
		if srcUrl == FallbackURL && !lastGood.IsZero() && time.Since(lastGood) < FallbackDelay {
			time.Sleep(2 * time.Second)
			idx = 0
			continue
		}

		s.Mu.Lock()
		s.CurrentUrlIdx = idx
		s.Mu.Unlock()

		userAgents := []string{
			"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36",
			"Mozilla/5.0 (QtEmbedded; U; Linux; C) AppleWebKit/533.3 (KHTML, like Gecko) MAG200 stbapp ver: 2 rev: 234 Safari/533.3",
			"Enigma2 HbbTV/1.1.1 (+PVR+RTSP+DL;openATV;;;)",
			"TiviMate/4.7.0 (Linux; Android 11)",
			"IPTVSmartersPro",
			"VLC/3.0.18 LibVLC/3.0.18",
			"Mozilla/5.0 (SMART-TV; Linux; Tizen 5.0) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/2.2 Chrome/63.0.3239.111 TV Safari/537.36",
		}
		ua := userAgents[rand.Intn(len(userAgents))]

		ctx, cancel := context.WithCancel(context.Background())
		s.Mu.Lock()
		if s.CancelFunc != nil {
			s.CancelFunc()
		}
		s.CancelFunc = cancel
		s.LastDataTime = time.Now()
		s.CurrentBytesRead = 0
		s.GopBuffer = nil
		s.GopReady = false
		s.OnFallback = srcUrl == FallbackURL
		if s.OnFallback {
			s.LastRetry = time.Now()
		}
		s.Mu.Unlock()

		configLock.RLock()
		engine := Config.Engine
		if engine == "" {
			engine = "http"
		}
		configLock.RUnlock()

		var stdoutReader io.Reader
		var cmd *exec.Cmd

		// The fallback video is an MP4 file. It MUST be remuxed to MPEG-TS.
		// The pure HTTP engine cannot do this, so we force ffmpeg.
		currentEngine := engine
		if srcUrl == FallbackURL {
			currentEngine = "ffmpeg"
		}

		if currentEngine != "http" {
			log.Printf("Starting %s engine for %s", currentEngine, s.Key)
			isFallback := (srcUrl == FallbackURL)
			var args []string
			var cmdName string

			if currentEngine == "ffmpeg" {
				cmdName = "ffmpeg"
				if isFallback {
					args = []string{"-hide_banner", "-loglevel", "warning"}
					// Real-time pace: TVHeadend reads at the speed of the stream's own clock, so
					// a faster feed blocks until the write deadline drops the connection.
					args = append(args, "-re", "-stream_loop", "-1")
					srcUrl = filepath.Join(scriptDir, "fallback.mp4")
				} else {
					args = []string{"-hide_banner", "-loglevel", "warning", "-user_agent", ua}

					configLock.RLock()
					useProxies := Config.UseProxiesForStreams
					configLock.RUnlock()

					if useProxies {
						proxies := getProxies()
						if len(proxies) > 0 {
							randomProxy := proxies[rand.Intn(len(proxies))]
							args = append(args, "-http_proxy", randomProxy)
						}
					}

					args = append(args, "-reconnect", "1", "-reconnect_streamed", "1", "-reconnect_delay_max", "5", "-reconnect_on_network_error", "1", "-reconnect_on_http_error", "5xx", "-rw_timeout", "20000000")
				}
				args = append(args, "-analyzeduration", "15000000", "-probesize", "50000000")
				// Removed +igndts as it ignores original DTS, causing PCR and DTS to drift and TVHeadend to drop packets
				args = append(args, "-fflags", "+genpts")
				args = append(args, "-i", srcUrl)
				args = append(args, "-map", "0:v:0?", "-map", "0:a:0?", "-map", "0:s?")
				args = append(args, "-c", "copy")
				if isFallback {
					args = append(args, "-bsf:v", "h264_mp4toannexb")
				} else {
					args = append(args, "-bsf:v", "dump_extra=freq=all")
				}
				args = append(args, "-max_interleave_delta", "0", "-max_muxing_queue_size", "1024")
				// Force muxer to perfectly align PCR and DTS
				args = append(args, "-muxdelay", "0", "-muxpreload", "0", "-avoid_negative_ts", "make_zero")
				args = append(args, "-f", "mpegts", "-mpegts_flags", "initial_discontinuity+resend_headers", "-flush_packets", "1", "pipe:1")

			} else if currentEngine == "tsduck" {
				cmdName = "tsp"
				args = []string{"-I", "http", "--user-agent", ua, "--receive-timeout", "20000"}
				if isFallback {
					args = append(args, "--infinite")
				}
				args = append(args, srcUrl)

				// Do not use -P regulate, as it chokes the stream to 1.5mbps if PCR is calculated wrongly.
				// We already have a 10MB/s bottleneck in proxy.go, and TVH has its own buffers.
				args = append(args, "-P", "continuity", "--fix")
				args = append(args, "-O", "file")

			} else if engine == "gstreamer" {
				cmdName = "gst-launch-1.0"
				args = []string{"-q", "souphttpsrc", "location=" + srcUrl, "user-agent=" + ua, "is-live=true"}
				args = append(args, "!", "tsparse", "set-timestamps=true", "!", "fdsink")
			}

			cmd = exec.CommandContext(ctx, cmdName, args...)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				log.Printf("Failed to pipe source #%d [%s] (%s): %v", idx, s.Key, srcUrl, err)
				cancel()
				time.Sleep(2 * time.Second)
				idx++
				continue
			}
			stdoutReader = stdout

			if err := cmd.Start(); err != nil {
				log.Printf("Failed to start source #%d [%s] (%s): %v", idx, s.Key, srcUrl, err)
				cancel()
				time.Sleep(2 * time.Second)
				idx++
				continue
			}
		} else {
			req, err := http.NewRequestWithContext(ctx, "GET", srcUrl, nil)
			if err != nil {
				cancel()
				time.Sleep(2 * time.Second)
				idx++
				continue
			}
			req.Header.Set("User-Agent", ua)
			req.Header.Set("Accept", "*/*")
			req.Header.Set("Accept-Language", "en-US,en;q=0.9")
			req.Header.Set("Connection", "keep-alive")

			// 3s timeout for connection and headers to instantly skip dead/blocked sources
			transport := &http.Transport{
				DialContext: (&net.Dialer{
					Timeout: 3 * time.Second,
				}).DialContext,
				ResponseHeaderTimeout: 3 * time.Second,
			}

			configLock.RLock()
			useProxies := Config.UseProxiesForStreams
			configLock.RUnlock()

			if useProxies {
				proxies := getProxies()
				if len(proxies) > 0 {
					if proxyUrl, err := url.Parse(proxies[rand.Intn(len(proxies))]); err == nil {
						transport.Proxy = http.ProxyURL(proxyUrl)
					}
				}
			}

			client := &http.Client{Transport: transport}

			resp, err := client.Do(req)
			if err != nil {
				log.Printf("Failed to fetch source #%d [%s] (%s): %v", idx, s.Key, srcUrl, err)
				recordUpstream(s.Key, srcUrl, "connect_error", 0)
				cancel()
				time.Sleep(2 * time.Second)
				idx++
				continue
			}

			if resp.StatusCode != 200 {
				log.Printf("Source #%d [%s] (%s) returned HTTP %d", idx, s.Key, srcUrl, resp.StatusCode)
				recordUpstream(s.Key, srcUrl, fmt.Sprintf("http_%d", resp.StatusCode), 0)
				resp.Body.Close()
				cancel()
				time.Sleep(2 * time.Second)
				idx++
				continue
			}

			// Wrap body so we can close it later
			stdoutReader = resp.Body
		}

		// Set while a chunk is being handed to clients: a slow client must not be
		// mistaken for a stalled source.
		var delivering atomic.Bool

		// Monitoring goroutine
		go func(checkCtx context.Context) {
			lastBytes := int64(0)
			lastEgress := atomic.LoadInt64(&s.EgressBytes)
			lastCheck := time.Now()
			lowDataTicks := 0

			for {
				select {
				case <-checkCtx.Done():
					return
				case <-time.After(2 * time.Second):
				}

				s.Mu.RLock()
				currentBytes := s.CurrentBytesRead
				lastDataTime := s.LastDataTime
				nClients := len(s.Clients)
				s.Mu.RUnlock()

				now := time.Now()
				diffBytes := currentBytes - lastBytes
				lastBytes = currentBytes

				// CurrentBitrate reflects what clients actually consume (egress), not the
				// bursty upstream read-ahead. Averaged per client, smoothed with an EMA.
				currentEgress := atomic.LoadInt64(&s.EgressBytes)
				diffEgress := currentEgress - lastEgress
				lastEgress = currentEgress
				duration := now.Sub(lastCheck).Seconds()
				if duration > 0 {
					if nClients < 1 {
						nClients = 1
					}
					egressRate := (float64(diffEgress) * 8) / (duration * 1000000 * float64(nClients))
					s.Mu.Lock()
					if s.CurrentBitrate <= 0 {
						s.CurrentBitrate = egressRate
					} else {
						s.CurrentBitrate = 0.35*egressRate + 0.65*s.CurrentBitrate
					}
					s.Mu.Unlock()
				}

				// Freeze detection stays on upstream ingest: 25000 bytes in 2 seconds is 100 kbps
				if diffBytes < 25000 {
					lowDataTicks++
				} else {
					lowDataTicks = 0
				}

				stalled := !delivering.Load() && time.Since(lastDataTime) > StallTimeout
				if stalled || time.Since(lastDataTime) > DataTimeout || lowDataTicks > 30 { // kill after 60 seconds of < 100kbps
					log.Printf("DataTimeout [%s]: Stream frozen/low bitrate, killing attempt.", s.Key)
					recordUpstream(s.Key, srcUrl, "frozen", 0)
					cancel()
					break
				}
				lastCheck = now
			}
		}(ctx)

		// Chunks must stay on packet boundaries: they may continue a client's
		// stream that an earlier source started.
		stdoutBody := stdoutReader
		stdoutReader = alignTS(stdoutReader)

		buf := make([]byte, StreamBuffer)
		firstChunk := true
		upstreamDied := false

		for {
			n, err := io.ReadFull(stdoutReader, buf)
			n -= n % tsPacketSize // a source that dies mid-packet must not shift the next one
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])

				s.Mu.Lock()
				s.LastDataTime = time.Now()
				s.CurrentBytesRead += int64(n)
				if !s.OnFallback {
					lastGood = s.LastDataTime
				}

				if firstChunk {
					if s.CurrentBytesRead >= 32768 { // 32KB threshold to declare source as working
						firstChunk = false
						log.Printf("Source #%d (%s) works! Promoting to active stream for %s", idx, srcUrl, s.Key)
						s.CurrentProcessStart = time.Now()
						recordUpstream(s.Key, srcUrl, "ok", 0)
					}
				}

				updateGopBuffer(s, chunk)

				type clientCtx struct {
					ch  chan []byte
					ctx context.Context
				}
				var activeClients []clientCtx
				for ch, ctx := range s.Clients {
					activeClients = append(activeClients, clientCtx{ch: ch, ctx: ctx})
				}
				s.Mu.Unlock()

				// Send EVERY chunk to clients outside the lock.
				// Use blocking send to provide natural backpressure so ffmpeg doesn't blast local MP4s at 1000x speed.
				// Listen to ctx.Done() so we don't block forever if a client dies.
				delivering.Store(true)
				for _, c := range activeClients {
					select {
					case c.ch <- chunk:
					case <-c.ctx.Done():
						// Client disconnected, drop chunk to avoid hanging the producer
					}
				}
				s.Mu.Lock()
				s.LastDataTime = time.Now()
				s.Mu.Unlock()
				delivering.Store(false)
			}

			if err != nil {
				upstreamDied = true
				if err != io.EOF && err != io.ErrUnexpectedEOF && err != context.Canceled {
					log.Printf("Source #%d [%s] died: %v", idx, s.Key, err)
				}
				break
			}

			s.Mu.RLock()
			active := s.Active
			s.Mu.RUnlock()
			if !active {
				break
			}
		}

		if cmd != nil {
			cancel()
			waitErr := cmd.Wait()
			if firstChunk {
				if waitErr != nil {
					log.Printf("Source #%d for %s exited before producing stream data: %v", idx, s.Key, waitErr)
				} else {
					log.Printf("Source #%d for %s ended before producing stream data", idx, s.Key)
				}
			}
		} else {
			if closer, ok := stdoutBody.(io.ReadCloser); ok {
				closer.Close()
			}
			cancel()
		}

		// === CLIENTS STAY CONNECTED ACROSS A SOURCE SWITCH ===
		// TVHeadend does not reconnect an IPTV input whose HTTP connection was closed:
		// a recording then sat at 0 kbps until its scheduled end. The connection is kept
		// open (null packets in the meantime, see handleProxy) and the next source
		// simply continues in it.
		if !firstChunk {
			s.Mu.RLock()
			workedFor := time.Since(s.CurrentProcessStart)
			s.Mu.RUnlock()
			if upstreamDied {
				recordUpstream(s.Key, srcUrl, "session_end", workedFor) // the source broke
			} else {
				recordUpstream(s.Key, srcUrl, "session_stop", workedFor) // everybody left, normal
			}
		}

		s.Mu.Lock()
		s.CurrentProcessStart = time.Time{}
		s.CurrentBytesRead = 0
		s.GopBuffer = nil
		s.GopReady = false
		s.Mu.Unlock()

		s.Mu.RLock()
		if !s.Active {
			s.Mu.RUnlock()
			break
		}
		s.Mu.RUnlock()
		time.Sleep(1 * time.Second)
		idx++
	}

	s.Mu.Lock()
	if s.CancelFunc != nil {
		s.CancelFunc()
	}
	s.CancelFunc = nil
	s.Active = false
	s.Mu.Unlock()
}

func cleanupStream(key string) {
	streamsLock.Lock()
	defer streamsLock.Unlock()

	s, exists := streams[key]
	if !exists {
		return
	}

	s.Mu.Lock()
	defer s.Mu.Unlock()

	if len(s.Clients) > 0 {
		return
	}

	s.Active = false
	if s.CancelFunc != nil {
		s.CancelFunc()
	}
	delete(streams, key)
	log.Printf("Stream ended and cleaned up: %s", key)
}

const tsPacketSize = 188

// alignTS returns a reader that starts on an MPEG-TS packet boundary. Input that
// does not look like MPEG-TS is passed through unchanged.
func alignTS(r io.Reader) io.Reader {
	br := bufio.NewReaderSize(r, 8*tsPacketSize)
	head, _ := br.Peek(4 * tsPacketSize)
	for off := 0; off < tsPacketSize && off+3*tsPacketSize < len(head); off++ {
		if head[off] == 0x47 && head[off+tsPacketSize] == 0x47 && head[off+2*tsPacketSize] == 0x47 && head[off+3*tsPacketSize] == 0x47 {
			_, _ = br.Discard(off)
			break
		}
	}
	return br
}

// tsNullPackets is MPEG-TS stuffing (PID 0x1FFF): receivers ignore it, but it
// keeps their input from timing out while the proxy looks for another source.
var tsNullPackets = func() []byte {
	b := bytes.Repeat([]byte{0xFF}, 7*tsPacketSize)
	for i := 0; i < len(b); i += tsPacketSize {
		copy(b[i:], []byte{0x47, 0x1F, 0xFF, 0x10})
	}
	return b
}()
