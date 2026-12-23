package main

// Upstream account health + ban protection.
//
// Why this exists: providers answer "[Bot-Protection]: You are banned for
// repeated abuse" (HTTP 403) when an IP sends too many player_api.php
// requests, and a paused/expired subscription looks the same as a dead one
// from the outside. This file
//   - throttles every panel API call per upstream host and backs off hard
//     once a ban is seen (instead of hammering a host that already said no),
//   - periodically checks each distinct account ONCE (not once per mirror)
//     and keeps a status table the Web UI and API can show.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var upstreamMinGap = 1500 * time.Millisecond // min spacing between panel API calls to one host

const (
	upstreamBanBase    = 15 * time.Minute // first ban back-off
	upstreamBanMax     = 6 * time.Hour    // back-off ceiling
	accountCheckPeriod = 30 * time.Minute
	accountCheckGap    = 5 * time.Second // spacing between accounts in one sweep
	manualCheckGap     = 60 * time.Second
)

var errUpstreamBanned = errors.New("upstream host is banning this IP")

// ---------------------------------------------------------------- host guard

type hostState struct {
	last        time.Time
	bannedUntil time.Time
	strikes     int
}

type upstreamGuard struct {
	mu    sync.Mutex
	hosts map[string]*hostState
	now   func() time.Time
}

var guard = &upstreamGuard{hosts: map[string]*hostState{}, now: time.Now}

// acquire blocks until a request to host may be sent (min gap) or returns
// errUpstreamBanned while the host is in back-off.
func (g *upstreamGuard) acquire(host string) error {
	for {
		g.mu.Lock()
		hs := g.hosts[host]
		if hs == nil {
			hs = &hostState{}
			g.hosts[host] = hs
		}
		now := g.now()
		if now.Before(hs.bannedUntil) {
			g.mu.Unlock()
			return errUpstreamBanned
		}
		wait := hs.last.Add(upstreamMinGap).Sub(now)
		if wait <= 0 {
			hs.last = now
			g.mu.Unlock()
			return nil
		}
		g.mu.Unlock()
		time.Sleep(wait)
	}
}

func (g *upstreamGuard) reportBan(host string) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	hs := g.hosts[host]
	if hs == nil {
		hs = &hostState{}
		g.hosts[host] = hs
	}
	hs.strikes++
	d := upstreamBanBase << (hs.strikes - 1)
	if d > upstreamBanMax || d <= 0 {
		d = upstreamBanMax
	}
	hs.bannedUntil = g.now().Add(d)
	return hs.bannedUntil
}

func (g *upstreamGuard) reportOK(host string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if hs := g.hosts[host]; hs != nil {
		hs.strikes = 0
		hs.bannedUntil = time.Time{}
	}
}

func (g *upstreamGuard) bannedUntil(host string) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	if hs := g.hosts[host]; hs != nil && g.now().Before(hs.bannedUntil) {
		return hs.bannedUntil
	}
	return time.Time{}
}

func isBanBody(b []byte) bool {
	s := strings.ToLower(string(b))
	return strings.Contains(s, "bot-protection") || strings.Contains(s, "banned for repeated abuse")
}

// guardedDo sends a panel API request through the host guard. A ban response
// is recognised, turned into back-off and returned as errUpstreamBanned.
func guardedDo(client *http.Client, req *http.Request) (*http.Response, error) {
	host := req.URL.Host
	if err := guard.acquire(host); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests || isBanBody(body) {
			until := guard.reportBan(host)
			log.Printf("Upstream %s is banning us (HTTP %d); pausing panel API calls until %s",
				host, resp.StatusCode, until.Format("15:04:05"))
			return nil, errUpstreamBanned
		}
		return nil, fmt.Errorf("API returned status %d", resp.StatusCode)
	}
	guard.reportOK(host)
	return resp, nil
}

// ---------------------------------------------------------- account status

type AccountStatus struct {
	Username    string   `json:"username"`
	Source      string   `json:"source"`
	Domains     []string `json:"domains"`
	State       string   `json:"state"` // ok | expired | banned | error | unknown
	Detail      string   `json:"detail,omitempty"`
	ExpDate     int64    `json:"exp_date,omitempty"`
	ActiveCons  int      `json:"active_cons"`
	MaxCons     int      `json:"max_cons"`
	CheckedAt   int64    `json:"checked_at,omitempty"`
	CheckedHost string   `json:"checked_host,omitempty"`
	BannedUntil int64    `json:"banned_until,omitempty"`
}

var (
	accountStatus   = map[string]*AccountStatus{}
	accountStatusMu sync.RWMutex
	lastManualCheck time.Time
	checkSweepMu    sync.Mutex
)

type accountRef struct {
	Provider
	Domains []string
}

// distinctAccounts folds the per-mirror provider entries into one entry per
// (username, password) so an account is checked once, not once per domain.
func distinctAccounts() []accountRef {
	configLock.RLock()
	defer configLock.RUnlock()
	byKey := map[string]*accountRef{}
	for _, p := range Config.XtreamProviders {
		k := p.Username + "\x00" + p.Password
		a := byKey[k]
		if a == nil {
			a = &accountRef{Provider: p}
			byKey[k] = a
		}
		a.Domains = append(a.Domains, p.URL)
	}
	out := make([]accountRef, 0, len(byKey))
	for _, a := range byKey {
		sort.Strings(a.Domains)
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out
}

func toInt64(v interface{}) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n
	}
	return 0
}

// classifyUserInfo turns a player_api.php user_info block into a state.
func classifyUserInfo(ui map[string]interface{}, now time.Time) (state, detail string, exp int64) {
	exp = toInt64(ui["exp_date"])
	status := strings.ToLower(fmt.Sprint(ui["status"]))
	auth := toInt64(ui["auth"])
	switch {
	case auth == 0:
		return "error", "authentication failed (wrong credentials or account removed)", exp
	case status != "" && status != "active" && status != "<nil>":
		return "expired", "panel status: " + fmt.Sprint(ui["status"]), exp
	case exp > 0 && now.Unix() > exp:
		return "expired", "expired " + time.Unix(exp, 0).Format("2006-01-02"), exp
	}
	return "ok", "", exp
}

func checkAccount(a accountRef) *AccountStatus {
	st := &AccountStatus{Username: a.Username, Source: a.SourceID, Domains: a.Domains,
		State: "unknown", CheckedAt: time.Now().Unix()}

	var lastErr error
	for _, base := range a.Domains {
		u, err := url.Parse(base)
		if err != nil {
			continue
		}
		q := url.Values{"username": {a.Username}, "password": {a.Password}}
		req, _ := http.NewRequest("GET", base+"/player_api.php?"+q.Encode(), nil)
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/142.0.0.0 Safari/537.36")
		resp, err := guardedDo(&http.Client{Timeout: 20 * time.Second}, req)
		if errors.Is(err, errUpstreamBanned) {
			if until := guard.bannedUntil(u.Host); !until.IsZero() {
				st.BannedUntil = until.Unix()
			}
			lastErr = err
			continue // try the next mirror: the ban is per host
		}
		if err != nil {
			lastErr = err
			continue
		}
		var body struct {
			UserInfo map[string]interface{} `json:"user_info"`
		}
		derr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
		resp.Body.Close()
		if derr != nil || body.UserInfo == nil {
			lastErr = fmt.Errorf("unexpected panel response")
			continue
		}
		st.CheckedHost = u.Host
		st.State, st.Detail, st.ExpDate = classifyUserInfo(body.UserInfo, time.Now())
		st.ActiveCons = int(toInt64(body.UserInfo["active_cons"]))
		st.MaxCons = int(toInt64(body.UserInfo["max_connections"]))
		st.BannedUntil = 0
		return st
	}

	if errors.Is(lastErr, errUpstreamBanned) {
		st.State = "banned"
		st.Detail = "all mirrors are banning this server's IP - state of the account is unknown"
	} else if lastErr != nil {
		st.State = "error"
		st.Detail = lastErr.Error()
	}
	return st
}

// checkAllAccounts verifies every distinct account, spaced out. Previous
// good data (expiry, connections) is kept when a check is inconclusive.
func checkAllAccounts() {
	if !checkSweepMu.TryLock() {
		return
	}
	defer checkSweepMu.Unlock()
	for i, a := range distinctAccounts() {
		if i > 0 {
			time.Sleep(accountCheckGap)
		}
		st := checkAccount(a)
		accountStatusMu.Lock()
		if old := accountStatus[a.Username]; old != nil && (st.State == "banned" || st.State == "error") {
			st.ExpDate, st.ActiveCons, st.MaxCons = old.ExpDate, old.ActiveCons, old.MaxCons
		}
		accountStatus[a.Username] = st
		accountStatusMu.Unlock()
		if st.State != "ok" {
			log.Printf("Account %s (source %s): %s %s", a.Username, a.SourceID, st.State, st.Detail)
		}
	}
}

func monitorAccounts() {
	time.Sleep(time.Duration(30+rand.Intn(60)) * time.Second) // let startup traffic settle
	for {
		checkAllAccounts()
		time.Sleep(accountCheckPeriod + time.Duration(rand.Intn(300))*time.Second)
	}
}

func snapshotAccounts() []AccountStatus {
	accs := distinctAccounts()
	out := make([]AccountStatus, 0, len(accs))
	accountStatusMu.RLock()
	defer accountStatusMu.RUnlock()
	for _, a := range accs {
		if st := accountStatus[a.Username]; st != nil {
			out = append(out, *st)
		} else {
			out = append(out, AccountStatus{Username: a.Username, Source: a.SourceID, Domains: a.Domains, State: "unknown",
				Detail: "not checked yet"})
		}
	}
	return out
}

func setupAccountRoutes(mux *http.ServeMux) {
	// Never exposes passwords.
	mux.HandleFunc("GET /api/accounts", func(w http.ResponseWriter, r *http.Request) {
		hosts := map[string]int64{}
		for _, a := range distinctAccounts() {
			for _, d := range a.Domains {
				if u, err := url.Parse(d); err == nil {
					if until := guard.bannedUntil(u.Host); !until.IsZero() {
						hosts[u.Host] = until.Unix()
					}
				}
			}
		}
		sendJSON(w, map[string]interface{}{"accounts": snapshotAccounts(), "banned_hosts": hosts})
	})
	mux.HandleFunc("POST /api/accounts/check", func(w http.ResponseWriter, r *http.Request) {
		accountStatusMu.Lock()
		wait := manualCheckGap - time.Since(lastManualCheck)
		if wait > 0 {
			accountStatusMu.Unlock()
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			http.Error(w, "checked too recently", http.StatusTooManyRequests)
			return
		}
		lastManualCheck = time.Now()
		accountStatusMu.Unlock()
		go checkAllAccounts()
		sendJSON(w, map[string]string{"status": "started"})
	})
}
