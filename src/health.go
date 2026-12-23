package main

// Passive stability measurement of the upstream accounts.
//
// Every real stream attempt reports here: did the source connect, what did it
// answer (HTTP 403, timeout...), how long did a working session last before it
// broke. Nothing is probed actively, so measuring costs no connection slots.

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

type healthEvent struct {
	T    int64   `json:"t"`
	Acct string  `json:"acct"`
	Host string  `json:"host"`
	Key  string  `json:"key"`
	Kind string  `json:"kind"` // ok | http_403 | connect_error | frozen | session_end
	Dur  float64 `json:"dur,omitempty"`
}

const (
	healthMaxEvents = 5000
	healthWindow    = 24 * time.Hour
	shortSession    = 2 * time.Minute
)

var (
	healthMu     sync.Mutex
	healthEvents []healthEvent
	healthDirty  bool
	liveURLRe    = regexp.MustCompile(`^https?://([^/]+)/(?:live|movie|series)/([^/]+)/`)
)

func healthFile() string { return filepath.Join(scriptDir, "health_events.json") }

func loadHealth() {
	data, err := os.ReadFile(healthFile())
	if err != nil {
		return
	}
	var ev []healthEvent
	if json.Unmarshal(data, &ev) == nil {
		healthMu.Lock()
		healthEvents = ev
		healthMu.Unlock()
	}
}

func saveHealthLoop() {
	for {
		time.Sleep(5 * time.Minute)
		saveHealthNow()
	}
}

func saveHealthNow() {
	healthMu.Lock()
	if !healthDirty {
		healthMu.Unlock()
		return
	}
	data, _ := json.Marshal(healthEvents)
	healthDirty = false
	healthMu.Unlock()
	_ = os.WriteFile(healthFile(), data, 0600)
}

// recordUpstream is called from the stream producer. srcURL is the upstream
// URL that was tried (it contains the account name, never logged in full).
func recordUpstream(key, srcURL, kind string, dur time.Duration) {
	m := liveURLRe.FindStringSubmatch(srcURL)
	if m == nil {
		return // fallback video or a non-Xtream URL
	}
	ev := healthEvent{T: time.Now().Unix(), Host: m[1], Acct: m[2], Key: key, Kind: kind, Dur: dur.Seconds()}
	healthMu.Lock()
	healthEvents = append(healthEvents, ev)
	if len(healthEvents) > healthMaxEvents {
		healthEvents = append([]healthEvent(nil), healthEvents[len(healthEvents)-healthMaxEvents:]...)
	}
	healthDirty = true
	healthMu.Unlock()
}

type AcctHealth struct {
	Account       string         `json:"account"`
	Attempts      int            `json:"attempts"`
	OK            int            `json:"ok"`
	Failures      map[string]int `json:"failures"`
	Sessions      int            `json:"sessions"`
	ShortSessions int            `json:"short_sessions"`
	MedianSession float64        `json:"median_session_s"`
	LongestS      float64        `json:"longest_session_s"`
	Verdict       string         `json:"verdict"` // good | shaky | bad | not_enough_data
}

func summarizeHealth(now time.Time) ([]AcctHealth, []healthEvent) {
	cutoff := now.Add(-healthWindow).Unix()
	byAcct := map[string]*AcctHealth{}
	durs := map[string][]float64{}
	var recentBad []healthEvent
	healthMu.Lock()
	for _, e := range healthEvents {
		if e.T < cutoff {
			continue
		}
		a := byAcct[e.Acct]
		if a == nil {
			a = &AcctHealth{Account: e.Acct, Failures: map[string]int{}}
			byAcct[e.Acct] = a
		}
		switch e.Kind {
		case "ok":
			a.Attempts++
			a.OK++
		case "session_end":
			a.Sessions++
			durs[e.Acct] = append(durs[e.Acct], e.Dur)
			if time.Duration(e.Dur*float64(time.Second)) < shortSession {
				a.ShortSessions++
			}
			if e.Dur > a.LongestS {
				a.LongestS = e.Dur
			}
		case "session_stop":
			if e.Dur > a.LongestS {
				a.LongestS = e.Dur
			}
		default:
			a.Attempts++
			a.Failures[e.Kind]++
			recentBad = append(recentBad, e)
		}
	}
	healthMu.Unlock()

	out := make([]AcctHealth, 0, len(byAcct))
	for name, a := range byAcct {
		if d := durs[name]; len(d) > 0 {
			sort.Float64s(d)
			a.MedianSession = d[len(d)/2]
		}
		a.Verdict = healthVerdict(*a)
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Account < out[j].Account })
	if len(recentBad) > 15 {
		recentBad = recentBad[len(recentBad)-15:]
	}
	return out, recentBad
}

func healthVerdict(a AcctHealth) string {
	if a.Attempts < 10 {
		return "not_enough_data"
	}
	fails := a.Attempts - a.OK
	failRate := float64(fails) / float64(a.Attempts)
	shortRate := 0.0
	if a.Sessions > 0 {
		shortRate = float64(a.ShortSessions) / float64(a.Sessions)
	}
	switch {
	case failRate > 0.30 || shortRate > 0.60:
		return "bad"
	case failRate > 0.10 || shortRate > 0.30:
		return "shaky"
	}
	return "good"
}

func setupHealthRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		accts, bad := summarizeHealth(time.Now())
		recent := make([]map[string]interface{}, 0, len(bad))
		for i := len(bad) - 1; i >= 0; i-- {
			e := bad[i]
			recent = append(recent, map[string]interface{}{"t": e.T, "host": e.Host, "channel": e.Key, "kind": e.Kind})
		}
		sendJSON(w, map[string]interface{}{"window_hours": int(healthWindow.Hours()), "accounts": accts, "recent_failures": recent})
	})
}
