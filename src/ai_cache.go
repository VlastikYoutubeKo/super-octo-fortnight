package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const maxAIMatchCacheEntries = 50000
const aiCooldownMessage = "AI matching is in cooldown"

func isAILimitError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{"429", "quota", "rate limit", "usage limit", "weekly limit", "resource exhausted"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func callAIMatch(remoteAddr string, call func() (map[string]string, error)) (map[string]string, error) {
	if cooling, until := inAICooldown(); cooling {
		return nil, fmt.Errorf("%s until %s", aiCooldownMessage, until.Format(time.RFC3339))
	}
	if !allowAIRequest(remoteAddr) {
		return nil, fmt.Errorf(aiRateLimitMessage)
	}
	matches, err := call()
	if isAILimitError(err) {
		setAICooldown(24 * time.Hour)
	}
	return matches, err
}

var (
	aiMatchCacheMu sync.Mutex
	aiMatchCallMu  sync.Mutex
	aiMatchCache   = map[string]string{}
)

func aiMatchCachePath() string { return filepath.Join(scriptDir, "ai_match_cache.json") }

func clearAIMatchCache() {
	aiMatchCallMu.Lock()
	defer aiMatchCallMu.Unlock()
	aiMatchCacheMu.Lock()
	defer aiMatchCacheMu.Unlock()
	aiMatchCache = map[string]string{}
	if err := os.Remove(aiMatchCachePath()); err != nil && !os.IsNotExist(err) {
		log.Printf("Failed to clear AI match cache: %v", err)
	}
}

func loadAIMatchCache() {
	file, err := os.Open(aiMatchCachePath())
	if err != nil {
		return
	}
	_ = os.Chmod(aiMatchCachePath(), 0600)
	defer file.Close()
	cache := map[string]string{}
	if err := json.NewDecoder(file).Decode(&cache); err != nil {
		log.Printf("Ignoring invalid AI match cache: %v", err)
		return
	}
	if len(cache) > maxAIMatchCacheEntries {
		cache = map[string]string{}
	}
	aiMatchCacheMu.Lock()
	aiMatchCache = cache
	aiMatchCacheMu.Unlock()
}

// MatchWithPersistentCache stores successful channel decisions, including empty
// decisions. The EPG universe is part of the key, so changed guide data can rematch.
func MatchWithPersistentCache(namespace string, channels []string, epg map[string]string, call func([]string) (map[string]string, error)) (map[string]string, error) {
	if len(channels) == 0 {
		return map[string]string{}, nil
	}
	aiMatchCallMu.Lock()
	defer aiMatchCallMu.Unlock()

	universe, err := json.Marshal(epg)
	if err != nil {
		return nil, err
	}
	universeHash := sha256.Sum256(universe)
	results := make(map[string]string, len(channels))
	var missing []string
	keys := make(map[string]string, len(channels))
	seen := make(map[string]bool, len(channels))
	aiMatchCacheMu.Lock()
	for _, channel := range channels {
		if seen[channel] {
			continue
		}
		seen[channel] = true
		keyPayload, _ := json.Marshal([]string{namespace, hex.EncodeToString(universeHash[:]), channel})
		digest := sha256.Sum256(keyPayload)
		key := hex.EncodeToString(digest[:])
		keys[channel] = key
		if value, ok := aiMatchCache[key]; ok {
			results[channel] = value
		} else {
			missing = append(missing, channel)
		}
	}
	aiMatchCacheMu.Unlock()
	if len(missing) == 0 {
		return results, nil
	}

	fresh, err := call(missing)
	if err != nil {
		return results, err
	}
	for _, channel := range missing {
		results[channel] = fresh[channel]
	}

	aiMatchCacheMu.Lock()
	for _, channel := range missing {
		aiMatchCache[keys[channel]] = fresh[channel]
	}
	if len(aiMatchCache) > maxAIMatchCacheEntries {
		aiMatchCache = map[string]string{}
		for _, channel := range missing {
			aiMatchCache[keys[channel]] = fresh[channel]
		}
	}
	data, marshalErr := json.Marshal(aiMatchCache)
	if marshalErr == nil {
		path := aiMatchCachePath()
		tmp := path + ".tmp"
		if writeErr := os.WriteFile(tmp, data, 0600); writeErr == nil {
			_ = os.Chmod(tmp, 0600)
			if renameErr := os.Rename(tmp, path); renameErr != nil {
				_ = os.Remove(tmp)
				log.Printf("Failed to save AI match cache: %v", renameErr)
			}
		} else {
			log.Printf("Failed to write AI match cache: %v", writeErr)
		}
	} else {
		log.Printf("Failed to encode AI match cache: %v", marshalErr)
	}
	aiMatchCacheMu.Unlock()
	return results, nil
}
