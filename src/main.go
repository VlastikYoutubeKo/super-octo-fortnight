package main

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed config.example.json
var defaultConfig []byte

//go:embed index.html
var defaultHTML []byte

type TVHConfig struct {
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
}

type Provider struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
	SourceID string `json:"source_id"`
}

type AppConfig struct {
	Sources              map[string][]string `json:"sources"`
	XtreamProviders      map[string]Provider `json:"xtream_providers"`
	FallbackMode         bool                `json:"fallback_mode"`
	AutoFallback         bool                `json:"auto_fallback"`
	RedirectMode         bool                `json:"redirect_mode"`
	InternalM3u8         bool                `json:"internal_m3u8"`
	Engine               string              `json:"engine"`
	TVHeadend            TVHConfig           `json:"tvheadend"`
	Proxies              []string            `json:"proxies"`
	Ppproxies            []string            `json:"ppproxies"`
	AllowedIPs           []string            `json:"allowed_ips"`
	AllowedDomains       []string            `json:"allowed_domains"`
	GeminiAPIKey         string              `json:"gemini_api_key"`
	OllamaAPIUrl         string              `json:"ollama_api_url"`
	OllamaAPIKey         string              `json:"ollama_api_key"`
	OllamaModel          string              `json:"ollama_model"`
	WebshareAPIKey       string              `json:"webshare_api_key"`
	UseProxiesForStreams bool                `json:"use_proxies_for_streams"`
}

type EPGMatcherRule struct {
	Type  string `json:"type"` // "exact", "regex", "prefix"
	Value string `json:"value"`
}

type WebshareStats struct {
	UsedGB     float64 `json:"used_gb"`
	TotalGB    float64 `json:"total_gb"`
	LastUpdate int64   `json:"last_update"`
}

var (
	Config     AppConfig
	ConfigPath = "config.json"
	configLock sync.RWMutex

	wsStats     WebshareStats
	wsStatsLock sync.RWMutex

	streams     = make(map[string]*Stream)
	streamsLock sync.RWMutex
	startTime   time.Time

	// Global Channel Name Cache (SourceID:ChannelID -> Name)
	ChannelNames     = make(map[string]string)
	channelNamesLock sync.RWMutex

	// EPG Mapping (Stream Name -> tvg-id)
	EPGMapping     = make(map[string]string)
	epgMappingLock sync.RWMutex

	cooldowns     = make(map[string]time.Time)
	cooldownsLock sync.RWMutex

	// Persisted across restarts: when an AI provider (Ollama/Gemini) reports a rate/usage
	// limit, we stop retrying it until this time instead of re-hitting it on every M3U
	// generation or process restart.
	aiCooldownUntil time.Time
	aiCooldownLock  sync.RWMutex

	configFilePath         string
	scriptDir              string
	apiToken               string
	proxyExternallyExposed bool
)

const (
	ProxyPort           = 9000
	APIPort             = 9005
	StreamBuffer        = 5264 // 28 TS packets (188 bytes each)
	BufferQueueSize     = 800  // ~4MB read-ahead per client (~15s@2Mbps); small to cut upstream over-fetch and keep ingest≈egress
	DataTimeout         = 60 * time.Second
	StallTimeout        = 20 * time.Second // a source that worked and then sends nothing at all is replaced
	FallbackDelay       = 45 * time.Second // how long a playing channel retries real sources before the placeholder
	CleanupDelay        = 30 * time.Second
	StartupTimeout      = 30 * time.Second
	SourceRetryInterval = 60 * time.Second
	SourceCheckTimeout  = 15 * time.Second
	TVHCheckInterval    = 3 * time.Second
	FallbackURL         = "https://theariatv.github.io/channeldead.mp4"
	TVHGracePeriod      = 60 * time.Second
)

func main() {
	startTime = time.Now()
	exePath, _ := os.Executable()
	scriptDir = filepath.Dir(exePath)
	configFilePath = filepath.Join(scriptDir, "config.json")

	var err error
	apiToken, err = loadOrCreateAPIToken(filepath.Join(scriptDir, "tvh_api_token"))
	if err != nil {
		log.Fatalf("Failed to initialize API token: %v", err)
	}
	uiPath, err = loadOrCreateUIPath(filepath.Join(scriptDir, "ui_path"))
	if err != nil {
		log.Fatalf("Failed to initialize UI path: %v", err)
	}
	initLogin(filepath.Join(scriptDir, "ui_login.json"), apiToken)
	loadConfig()
	detectXtream()
	loadEpgMapping()
	loadEPGPins()
	loadAICooldown()
	loadAIMatchCache()
	InitStats()

	// Download fallback video locally so ffmpeg starts instantly
	go downloadFallbackVideo()

	// Start background channel name refresher
	go refreshChannelNamesLoop()

	go monitorTVH()
	go runTVHWatchdog()
	go monitorSourceRecovery()
	go monitorWebshareStats()
	go monitorAccounts()
	loadHealth()
	go saveHealthLoop()

	mux := http.NewServeMux()
	setupAPIRoutes(mux)
	setupM3URoutes(mux)
	setupMaintainRoutes(mux)
	setupPinRoutes(mux)
	setupAccountRoutes(mux)
	setupHealthRoutes(mux)

	// daily EPG janitor: sanitize mappings + force-correct TVHeadend channel links
	go epgMaintenanceLoop()

	go func() {
		apiAddr := os.Getenv("TVH_API_LISTEN")
		if apiAddr == "" {
			apiAddr = defaultListenAddress(APIPort)
		}
		log.Printf("API running on %s", apiAddr)
		apiHandler := apiAuthMiddleware(mux, apiToken)
		apiServer := &http.Server{
			Addr:              apiAddr,
			Handler:           apiHandler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    1 << 20,
		}
		if err := apiServer.ListenAndServe(); err != nil {
			log.Fatalf("API failed: %v", err)
		}
	}()

	proxyAddr := os.Getenv("TVH_PROXY_LISTEN")
	if proxyAddr == "" {
		proxyAddr = defaultListenAddress(ProxyPort)
	}
	proxyExternallyExposed = !isLoopbackListenAddress(proxyAddr)
	if proxyExternallyExposed && !hasConfiguredAllowlist() {
		log.Fatalf("TVH_PROXY_LISTEN exposes the stream proxy; configure allowed_ips or allowed_domains first")
	}
	log.Printf("Proxy running on %s", proxyAddr)
	server := &http.Server{
		Addr:              proxyAddr,
		Handler:           http.HandlerFunc(handleProxy),
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("Proxy failed: %v", err)
		}
	}()

	<-stop
	log.Println("\nShutting down... cleaning up active pure HTTP streams...")
	streamsLock.Lock()
	for key, stream := range streams {
		stream.Mu.Lock()
		if stream.CancelFunc != nil {
			log.Printf("Stopping pure HTTP stream: %s", key)
			stream.CancelFunc()
		}
		stream.Mu.Unlock()
	}
	streamsLock.Unlock()
	log.Println("Cleanup complete. Goodbye!")
}

func hasConfiguredAllowlist() bool {
	configLock.RLock()
	defer configLock.RUnlock()
	return len(Config.AllowedIPs) > 0 || len(Config.AllowedDomains) > 0
}

func defaultListenAddress(port int) string {
	if hasConfiguredAllowlist() {
		return fmt.Sprintf(":%d", port)
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func loadOrCreateAPIToken(path string) (string, error) {
	if configured := os.Getenv("TVH_API_TOKEN"); configured != "" {
		configured = strings.TrimSpace(configured)
		if len(configured) < 32 {
			return "", fmt.Errorf("TVH_API_TOKEN must contain at least 32 characters")
		}
		return configured, nil
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = os.Chmod(path, 0600)
		token := strings.TrimSpace(string(data))
		if len(token) < 32 {
			return "", fmt.Errorf("%s must contain at least 32 characters", path)
		}
		return token, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	token := hex.EncodeToString(secret)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		if os.IsExist(err) {
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return "", readErr
			}
			configured := strings.TrimSpace(string(data))
			if len(configured) < 32 {
				return "", fmt.Errorf("%s must contain at least 32 characters", path)
			}
			return configured, nil
		}
		return "", err
	}
	if _, err := file.WriteString(token + "\n"); err != nil {
		file.Close()
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	return token, nil
}

func isLoopbackListenAddress(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func loadConfig() {
	if _, err := os.Stat(configFilePath); os.IsNotExist(err) {
		log.Println("config.json not found, creating from example...")
		if err := os.WriteFile(configFilePath, defaultConfig, 0600); err != nil {
			log.Fatalf("Failed to create config: %v", err)
		}
	}

	file, err := os.ReadFile(configFilePath)
	if err != nil {
		log.Fatalf("Failed to read config: %v", err)
	}
	if err := os.Chmod(configFilePath, 0600); err != nil {
		log.Printf("Warning: could not restrict config file permissions: %v", err)
	}

	configLock.Lock()
	if err := json.Unmarshal(file, &Config); err != nil {
		log.Printf("Failed to decode config.json: %v", err)
	}

	configLock.Unlock()
	log.Printf("Loaded config successfully. AutoFallback: %v, Sources: %d", Config.AutoFallback, len(Config.Sources))
}

func downloadFallbackVideo() {
	localPath := filepath.Join(scriptDir, "fallback.mp4")
	if _, err := os.Stat(localPath); err == nil {
		return // already downloaded
	}

	log.Printf("Downloading fallback video to %s...", localPath)
	resp, err := http.Get(FallbackURL)
	if err != nil {
		log.Printf("Warning: failed to download fallback video: %v", err)
		return
	}
	defer resp.Body.Close()

	out, err := os.Create(localPath)
	if err != nil {
		log.Printf("Warning: failed to create fallback video file: %v", err)
		return
	}
	defer out.Close()

	if _, err := io.Copy(out, resp.Body); err != nil {
		log.Printf("Warning: failed to write fallback video: %v", err)
	} else {
		log.Printf("Fallback video successfully downloaded.")
	}
}

func saveConfig() {
	configLock.RLock()
	data, err := json.MarshalIndent(Config, "", "  ")
	configLock.RUnlock()
	if err != nil {
		log.Printf("Failed to marshal config: %v", err)
		return
	}
	tmpPath := configFilePath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		log.Printf("Failed to save config: %v", err)
		return
	}
	_ = os.Chmod(tmpPath, 0600)
	if err := os.Rename(tmpPath, configFilePath); err != nil {
		log.Printf("Failed to save config: %v", err)
		_ = os.Remove(tmpPath)
	} else {
		log.Printf("Config saved to config.json")
	}
}

func loadEpgMapping() {
	mappingFile := filepath.Join(scriptDir, "epg_mapping.json")
	file, err := os.Open(mappingFile)
	if err != nil {
		return
	}
	defer file.Close()

	epgMappingLock.Lock()
	defer epgMappingLock.Unlock()
	json.NewDecoder(file).Decode(&EPGMapping)
	log.Printf("Loaded %d EPG mappings", len(EPGMapping))
}

func saveEpgMapping() {
	mappingFile := filepath.Join(scriptDir, "epg_mapping.json")
	file, err := os.Create(mappingFile)
	if err != nil {
		log.Printf("Failed to create epg mapping file: %v", err)
		return
	}
	defer file.Close()

	epgMappingLock.RLock()
	defer epgMappingLock.RUnlock()
	json.NewEncoder(file).Encode(EPGMapping)
}

func aiCooldownPath() string { return filepath.Join(scriptDir, "ai_cooldown.json") }

func loadAICooldown() {
	file, err := os.Open(aiCooldownPath())
	if err != nil {
		return
	}
	defer file.Close()

	var payload struct {
		Until int64 `json:"until"`
	}
	if err := json.NewDecoder(file).Decode(&payload); err != nil {
		return
	}

	aiCooldownLock.Lock()
	aiCooldownUntil = time.Unix(payload.Until, 0)
	aiCooldownLock.Unlock()

	if remaining := time.Until(aiCooldownUntil); remaining > 0 {
		log.Printf("Auto-EPG AI matching is in cooldown for another %s (persisted from a previous rate-limit hit)", remaining.Round(time.Minute))
	}
}

// setAICooldown records that the AI matcher hit a rate/usage limit, persisting the
// cooldown so a process restart doesn't immediately retry and get rate-limited again.
func setAICooldown(d time.Duration) {
	until := time.Now().Add(d)
	aiCooldownLock.Lock()
	aiCooldownUntil = until
	aiCooldownLock.Unlock()

	file, err := os.Create(aiCooldownPath())
	if err != nil {
		log.Printf("Failed to persist AI cooldown: %v", err)
		return
	}
	defer file.Close()
	json.NewEncoder(file).Encode(map[string]int64{"until": until.Unix()})
	log.Printf("Auto-EPG AI matching hit a rate limit; backing off until %s", until.Format(time.RFC3339))
}

func inAICooldown() (bool, time.Time) {
	aiCooldownLock.RLock()
	defer aiCooldownLock.RUnlock()
	return time.Now().Before(aiCooldownUntil), aiCooldownUntil
}

func getProxies() []string {
	configLock.RLock()
	defer configLock.RUnlock()
	if len(Config.Ppproxies) > 0 {
		return Config.Ppproxies
	}
	return Config.Proxies
}
