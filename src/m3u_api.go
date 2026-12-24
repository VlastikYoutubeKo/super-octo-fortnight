package main

import (
	"crypto/md5"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func mergeMatchResults(dst, src map[string]string) map[string]string {
	if dst == nil {
		dst = make(map[string]string)
	}
	for channel, epgID := range src {
		dst[channel] = epgID
	}
	return dst
}

func setupM3URoutes(mux *http.ServeMux) {
	// 1. Generate M3U for multiple categories
	mux.HandleFunc("GET /api/playlist/bulk.m3u", func(w http.ResponseWriter, r *http.Request) {
		providerID := r.URL.Query().Get("provider")
		categories := r.URL.Query().Get("categories")        // comma separated
		categoryNames := r.URL.Query().Get("category_names") // comma separated
		countries := r.URL.Query().Get("countries")          // comma separated

		if providerID == "" || (categories == "" && categoryNames == "" && countries == "") {
			http.Error(w, "provider and either categories, category_names or countries are required", 400)
			return
		}

		// Check Cache
		hashKey := md5.Sum([]byte(r.URL.RawQuery))
		cacheFile := fmt.Sprintf("m3u_cache_%x.m3u", hashKey)
		if info, err := os.Stat(cacheFile); err == nil && r.URL.Query().Get("force") != "1" {
			// An (almost) empty file is a failed generation, never a valid playlist.
			if time.Since(info.ModTime()) < 12*time.Hour && info.Size() > 16 {
				if data, err := os.ReadFile(cacheFile); err == nil {
					w.Header().Set("Content-Type", "audio/mpegurl")
					w.Header().Set("Content-Disposition", `attachment; filename="bulk_playlist.m3u"`)
					w.Write(withStreamHost(data, streamHost(r)))
					return
				}
			}
		}

		configLock.RLock()
		provider, exists := Config.XtreamProviders[providerID]
		configLock.RUnlock()
		if !exists {
			http.Error(w, "Provider not found", 404)
			return
		}

		proxyHost := streamHost(r)

		epgUrl := r.URL.Query().Get("epg_url")
		if epgUrl != "" {
			if len(epgUrl) > 4096 {
				http.Error(w, "EPG URL is too long", http.StatusBadRequest)
				return
			}
			if err := validateEPGURL(epgUrl); err != nil {
				http.Error(w, "invalid EPG URL: "+err.Error(), http.StatusBadRequest)
				return
			}
		}
		stripCountry := r.URL.Query().Get("strip_country") == "1"

		var allStreams []map[string]interface{}
		var catIDs []string

		if countries != "" {
			countryFilter := strings.Split(strings.ToUpper(countries), ",")
			allCats := getCategories(provider, "live")
			for _, c := range allCats {
				name := strings.TrimSpace(strings.ToUpper(fmt.Sprintf("%v", c["name"])))
				cleanName := strings.TrimPrefix(name, "[")

				for _, cc := range countryFilter {
					cc = strings.TrimSpace(cc)
					if cc == "" {
						continue
					}
					if categoryMatchesCountry(name, cleanName, cc) {
						catIDs = append(catIDs, fmt.Sprintf("%v", c["id"]))
						break
					}
				}
			}
			fmt.Printf("Resolved countries %s to IDs: %v\n", countries, catIDs)
		} else if categoryNames != "" {
			nameFilter := strings.Split(categoryNames, ",")
			nameMap := make(map[string]bool)
			for _, n := range nameFilter {
				nameMap[strings.TrimSpace(strings.ToLower(n))] = true
			}
			allCats := getCategories(provider, "live")
			for _, c := range allCats {
				name := strings.TrimSpace(strings.ToLower(fmt.Sprintf("%v", c["name"])))
				if nameMap[name] {
					catIDs = append(catIDs, fmt.Sprintf("%v", c["id"]))
				}
			}
			fmt.Printf("Resolved category names to IDs: %v\n", catIDs)
		} else {
			catIDs = strings.Split(categories, ",")
		}

		seenNames := make(map[string]bool)

		for _, catID := range catIDs {
			catID = strings.TrimSpace(catID)
			if catID == "" {
				continue
			}

			streamsData := getStreams(provider, catID, "live")
			if streamsData != nil {
				for _, item := range streamsData {
					if m, ok := item.(map[string]interface{}); ok {
						streamName := fmt.Sprintf("%v", m["name"])
						norm := NormalizeChannelName(streamName)

						if !seenNames[norm] {
							seenNames[norm] = true
							allStreams = append(allStreams, m)
						}
					}
				}
			}
		}

		// Collect unmapped
		var unmapped []string
		epgMappingLock.RLock()
		for _, m := range allStreams {
			streamName := fmt.Sprintf("%v", m["name"])
			if IsCategorySeparator(streamName) {
				continue
			}
			if _, ok := EPGMapping[streamName]; !ok {
				unmapped = append(unmapped, streamName)
			}
		}
		epgMappingLock.RUnlock()

		// Run Auto-EPG if requested
		// Run Auto-EPG if requested in a background goroutine so it doesn't block the M3U return
		if epgUrl != "" && len(unmapped) > 0 {
			if len(unmapped) > 500 {
				log.Printf("Auto-EPG: limiting this AI batch from %d to 500 channels", len(unmapped))
				unmapped = unmapped[:500]
			}
			remoteAddr := r.RemoteAddr
			go func(unmappedChannels []string, url string) {
				configLock.RLock()
				apiKey := Config.GeminiAPIKey
				ollamaUrl := Config.OllamaAPIUrl
				ollamaKey := Config.OllamaAPIKey
				ollamaModel := Config.OllamaModel
				configLock.RUnlock()

				if ollamaUrl != "" || apiKey != "" {
					if cooling, until := inAICooldown(); cooling {
						log.Printf("Skipping Auto-EPG while AI matching is in cooldown until %s", until.Format(time.RFC3339))
						return
					}
					epgChannels, err := FetchEPGChannelIDs(url)
					if err != nil {
						epgChannels = make(map[string]string)
						fmt.Printf("Auto-EPG fetch from url failed: %v\n", err)
					}

					tvhChannels, tvhErr := FetchTVHeadendEPGChannels()
					if tvhErr == nil {
						for k, v := range tvhChannels {
							epgChannels[k] = v
						}
					} else {
						fmt.Printf("FetchTVHeadendEPGChannels failed: %v\n", tvhErr)
					}

					if len(epgChannels) > 0 {
						var matched map[string]string
						var matchErr error

						if ollamaUrl != "" {
							matched, matchErr = MatchWithPersistentCache("ollama:"+ollamaUrl+":"+ollamaModel, unmappedChannels, epgChannels, func(channels []string) (map[string]string, error) {
								return callAIMatch(remoteAddr, func() (map[string]string, error) {
									return MatchWithOllama(ollamaUrl, ollamaKey, ollamaModel, channels, epgChannels)
								})
							})
							if isAILimitError(matchErr) {
								setAICooldown(24 * time.Hour)
							}
						} else {
							apiKeys := strings.Split(apiKey, ",")
							for i := range apiKeys {
								apiKeys[i] = strings.TrimSpace(apiKeys[i])
							}
							matched, matchErr = MatchWithPersistentCache("gemini:"+strings.Join(apiKeys, ","), unmappedChannels, epgChannels, func(channels []string) (map[string]string, error) {
								return callAIMatch(remoteAddr, func() (map[string]string, error) {
									return MatchWithGemini(apiKeys, channels, epgChannels)
								})
							})
							if isAILimitError(matchErr) {
								setAICooldown(24 * time.Hour)
							}
						}

						if matchErr != nil {
							if strings.Contains(matchErr.Error(), aiRateLimitMessage) || strings.Contains(matchErr.Error(), aiCooldownMessage) {
								log.Printf("Skipping Auto-EPG: %v", matchErr)
								return
							}
							fmt.Printf("Auto-EPG AI match failed: %v\nFalling back to purely offline fuzzy matching...\n", matchErr)
							matched = make(map[string]string)
							var allIDs []string
							for id := range epgChannels {
								allIDs = append(allIDs, id)
							}
							for _, ch := range unmappedChannels {
								// No AI to veto a bad guess here, so only accept an
								// unambiguous same-country brand match.
								if id := GetBestCandidateStrict(ch, allIDs); id != "" {
									matched[ch] = id
								}
							}
						}

						epgMappingLock.Lock()
						for k, v := range matched {
							if v != "" {
								EPGMapping[k] = v
							}
						}
						epgMappingLock.Unlock()
						saveEpgMapping()
					} else {
						fmt.Printf("Auto-EPG Fetch EPG failed: %v\n", err)
					}
				}
			}(unmapped, epgUrl)
		}

		// An empty result means the provider answered nothing useful (outage, ban,
		// wrong account). Do not cache it and do not hand TVHeadend an empty list:
		// that would make it drop every channel of the network.
		if len(allStreams) == 0 {
			log.Printf("Playlist %s: no channels returned by the provider; not caching", providerID)
			http.Error(w, "provider returned no channels; try again later", http.StatusServiceUnavailable)
			return
		}

		// Generate output
		var m3uLines []string
		m3uLines = append(m3uLines, "#EXTM3U")

		for _, m := range allStreams {
			var streamID string
			if val, ok := m["stream_id"]; ok && val != nil {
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

			epgMappingLock.RLock()
			if mappedID, ok := EPGMapping[streamName]; ok && mappedID != "" {
				epgID = mappedID
			}
			epgMappingLock.RUnlock()

			displayName := CleanChannelNameForM3U(streamName, stripCountry)
			extinf := fmt.Sprintf(`#EXTINF:-1 tvg-id="%s" tvg-name="%s",%s`, epgID, displayName, displayName)
			m3uLines = append(m3uLines, extinf)

			proxyURL := fmt.Sprintf("http://%s:%d/%s/%s.ts", proxyHost, ProxyPort, provider.SourceID, streamID)
			m3uLines = append(m3uLines, proxyURL)
		}

		m3uContent := strings.Join(m3uLines, "\n")
		os.WriteFile(cacheFile, []byte(m3uContent), 0644)

		w.Header().Set("Content-Type", "audio/mpegurl")
		w.Header().Set("Content-Disposition", `attachment; filename="bulk_playlist.m3u"`)
		w.Write([]byte(m3uContent))
	})

	// 2. EPG Matcher with Gemini
	mux.HandleFunc("POST /api/epg/match", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			EpgUrl   string   `json:"epg_url"`
			Channels []string `json:"channels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", 400)
			return
		}
		if len(req.Channels) == 0 || len(req.Channels) > 500 || len(req.EpgUrl) > 4096 {
			http.Error(w, "provide 1 to 500 channels and an EPG URL no longer than 4096 characters", http.StatusBadRequest)
			return
		}
		for _, channel := range req.Channels {
			if len(channel) == 0 || len(channel) > 200 {
				http.Error(w, "channel names must be between 1 and 200 characters", http.StatusBadRequest)
				return
			}
		}
		matched := make(map[string]string)
		var toMatch []string
		epgMappingLock.RLock()
		for _, ch := range req.Channels {
			if id := EPGMapping[ch]; id != "" {
				matched[ch] = id
			} else {
				toMatch = append(toMatch, ch)
			}
		}
		epgMappingLock.RUnlock()
		if len(toMatch) == 0 {
			sendJSON(w, map[string]interface{}{"status": "success", "matched_count": len(matched), "matches": matched, "cached": true})
			return
		}
		if err := validateEPGURL(req.EpgUrl); err != nil {
			http.Error(w, "invalid EPG URL: "+err.Error(), http.StatusBadRequest)
			return
		}

		configLock.RLock()
		apiKey := Config.GeminiAPIKey
		ollamaUrl := Config.OllamaAPIUrl
		ollamaKey := Config.OllamaAPIKey
		ollamaModel := Config.OllamaModel
		configLock.RUnlock()
		if apiKey == "" && ollamaUrl == "" {
			http.Error(w, `{"error":"No AI API Key or Ollama URL is configured in config.json"}`, 400)
			return
		}
		if cooling, until := inAICooldown(); cooling {
			http.Error(w, "AI matching is in cooldown until "+until.Format(time.RFC3339), http.StatusTooManyRequests)
			return
		}

		epgChannels, err := FetchEPGChannelIDs(req.EpgUrl)
		if err != nil {
			epgChannels = make(map[string]string)
			fmt.Printf("Manual match fetch from url failed: %v\n", err)
		}

		tvhChannels, tvhErr := FetchTVHeadendEPGChannels()
		if tvhErr == nil {
			for k, v := range tvhChannels {
				epgChannels[k] = v
			}
		}

		if len(epgChannels) == 0 {
			http.Error(w, `{"error":"Failed to fetch any EPG channels from URL or TVHeadend"}`, 500)
			return
		}
		var matchErr error

		if ollamaUrl != "" {
			fresh, err := MatchWithPersistentCache("ollama:"+ollamaUrl+":"+ollamaModel, toMatch, epgChannels, func(channels []string) (map[string]string, error) {
				return callAIMatch(r.RemoteAddr, func() (map[string]string, error) {
					return MatchWithOllama(ollamaUrl, ollamaKey, ollamaModel, channels, epgChannels)
				})
			})
			matched = mergeMatchResults(matched, fresh)
			matchErr = err
		} else {
			apiKeys := strings.Split(apiKey, ",")
			for i := range apiKeys {
				apiKeys[i] = strings.TrimSpace(apiKeys[i])
			}
			fresh, err := MatchWithPersistentCache("gemini:"+strings.Join(apiKeys, ","), toMatch, epgChannels, func(channels []string) (map[string]string, error) {
				return callAIMatch(r.RemoteAddr, func() (map[string]string, error) {
					return MatchWithGemini(apiKeys, channels, epgChannels)
				})
			})
			matched = mergeMatchResults(matched, fresh)
			matchErr = err
		}

		if matchErr != nil {
			if strings.Contains(matchErr.Error(), aiRateLimitMessage) || strings.Contains(matchErr.Error(), aiCooldownMessage) {
				http.Error(w, matchErr.Error(), http.StatusTooManyRequests)
				return
			}
			if isAILimitError(matchErr) {
				setAICooldown(24 * time.Hour)
			}
			fmt.Printf("Manual AI Match failed: %v. Using purely offline fallback.\n", matchErr)
			var allIDs []string
			for id := range epgChannels {
				allIDs = append(allIDs, id)
			}
			for _, ch := range toMatch {
				if id := GetBestCandidateStrict(ch, allIDs); id != "" {
					matched[ch] = id
				}
			}
		}

		epgMappingLock.Lock()
		for k, v := range matched {
			if v != "" {
				EPGMapping[k] = v
			}
		}
		epgMappingLock.Unlock()

		saveEpgMapping()

		sendJSON(w, map[string]interface{}{
			"status":        "success",
			"matched_count": len(matched),
			"matches":       matched,
		})
	})

}

// Providers name categories either by country code ("CZ | Movies", "[PL]: News")
// or, since the late-2026 relaunch, by region and country name ("EU: CZECH [1080p]",
// "EU: GERMANY SPORTS", and with a pipe: "EU | GERMANY SPORTS"). All styles must keep working.
var countryNames = map[string][]string{
	"PL": {"POLAND"},
	"CZ": {"CZECH", "CZECHIA", "CZECH REPUBLIC"},
	"SK": {"SLOVAKIA"},
	"DE": {"GERMANY"},
	"UK": {"UK", "UNITED KINGDOM", "BRITAIN"},
	"AT": {"AUSTRIA"},
	"FR": {"FRANCE"},
	"ES": {"SPAIN"},
	"PT": {"PORTUGAL"},
}

var regionPrefixRe = regexp.MustCompile(`^[A-Z]{2,4}\s*[:|]\s*`)

// name is the upper-cased category name, cleanName the same without a leading "[".
func categoryMatchesCountry(name, cleanName, cc string) bool {
	cc = strings.ToUpper(cc)
	// code style: exact, or followed by space, -, |, :, ]
	if cleanName == cc || strings.HasPrefix(cleanName, cc+" ") || strings.HasPrefix(cleanName, cc+"-") || strings.HasPrefix(cleanName, cc+"|") || strings.HasPrefix(cleanName, cc+":") || strings.HasPrefix(cleanName, cc+"]") {
		return true
	}
	// "EU: GERMANY SPORTS" style. Bracketed groups such as "[24/7 O-D]: GERMANY"
	// (on-demand libraries) are deliberately not matched.
	if loc := regionPrefixRe.FindStringIndex(name); loc != nil {
		rest := name[loc[1]:]
		for _, n := range countryNames[cc] {
			if rest == n || strings.HasPrefix(rest, n+" ") {
				return true
			}
		}
	}
	return false
}

// streamHost is the host name the caller used to reach us; stream URLs in the
// playlist must point back to that same host.
func streamHost(r *http.Request) string {
	host := strings.Split(r.Host, ":")[0]
	if host == "" {
		host = "localhost"
	}
	return host
}

var streamURLRe = regexp.MustCompile(`(?m)^http://[^/:\s]+:` + strconv.Itoa(ProxyPort) + `/`)

// withStreamHost rewrites the host of every stream URL in a cached playlist.
// The cache is shared by callers that reach us under different names: the EPG
// janitor uses 127.0.0.1, TVHeadend the public address. Serving one caller's
// host to the other makes TVHeadend see every URL as new, delete and recreate
// the whole network - and crash while doing so (2026-12-24).
func withStreamHost(playlist []byte, host string) []byte {
	return streamURLRe.ReplaceAllLiteral(playlist, []byte(fmt.Sprintf("http://%s:%d/", host, ProxyPort)))
}
