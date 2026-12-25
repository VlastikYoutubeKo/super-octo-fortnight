package main

// Revives dead IPTV inputs in TVHeadend.
//
// TVHeadend does not reconnect an IPTV input after its HTTP connection to this
// proxy is lost (for example because the proxy was restarted). The input stays
// "Running" with no data, and every recording that is on it - or joins it later -
// gets nothing until its scheduled end. Disabling and enabling the mux makes
// TVHeadend open a new connection; a running recording continues in a new file.
//
// An input is only touched when it has delivered nothing for a while AND the
// proxy has no connection for that channel. While a connection exists, finding
// another source is the stream producer's job.

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	watchdogInterval  = 5 * time.Second
	watchdogDeadAfter = 20 * time.Second
	watchdogRetry     = time.Minute // between attempts on one mux
	watchdogRetryMax  = 15 * time.Minute
)

type tvhSubscription struct {
	ID      int    `json:"id"`
	State   string `json:"state"`
	Title   string `json:"title"`
	Service string `json:"service"` // "input/network/mux/service"
	TotalIn int64  `json:"total_in"`
}

type tvhMux struct {
	UUID    string `json:"uuid"`
	Name    string `json:"name"`
	Network string `json:"network"`
	URL     string `json:"iptv_url"`
}

type subWatch struct {
	totalIn int64
	since   time.Time // no new data and no proxy connection since
}

type reviveState struct {
	next time.Time
	wait time.Duration
}

type tvhWatchdog struct {
	subs   map[int]*subWatch
	muxes  map[string]*reviveState
	now    func() time.Time
	client *http.Client
}

func newTVHWatchdog() *tvhWatchdog {
	return &tvhWatchdog{subs: map[int]*subWatch{}, muxes: map[string]*reviveState{}, now: time.Now,
		client: &http.Client{Timeout: 20 * time.Second}}
}

func (d *tvhWatchdog) call(cfg TVHConfig, method, path string, form url.Values, out interface{}) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, strings.TrimRight(cfg.URL, "/")+path, body)
	if err != nil {
		return err
	}
	if cfg.Username != "" {
		req.SetBasicAuth(cfg.Username, cfg.Password)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out)
}

// proxyKeyFromURL returns the stream key ("source:channel") when u is one of our
// own stream URLs.
func proxyKeyFromURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || !strings.HasSuffix(parts[1], ".ts") {
		return "", false
	}
	configLock.RLock()
	_, known := Config.Sources[parts[0]]
	configLock.RUnlock()
	return parts[0] + ":" + strings.TrimSuffix(parts[1], ".ts"), known
}

func proxyHasClients(key string) bool {
	streamsLock.RLock()
	s := streams[key]
	streamsLock.RUnlock()
	if s == nil {
		return false
	}
	s.Mu.RLock()
	defer s.Mu.RUnlock()
	return len(s.Clients) > 0
}

func (d *tvhWatchdog) check(cfg TVHConfig) error {
	var subs struct {
		Entries []tvhSubscription `json:"entries"`
	}
	if err := d.call(cfg, "GET", "/api/status/subscriptions", nil, &subs); err != nil {
		return err
	}
	now := d.now()
	seen := map[int]bool{}
	var silent []tvhSubscription
	for _, s := range subs.Entries {
		if s.Service == "" || s.State != "Running" || strings.Contains(strings.ToLower(s.Title), "scan") {
			continue // scans have their own timeout
		}
		seen[s.ID] = true
		w := d.subs[s.ID]
		if w == nil || w.totalIn != s.TotalIn {
			d.subs[s.ID] = &subWatch{totalIn: s.TotalIn, since: now}
			continue
		}
		if now.Sub(w.since) >= watchdogDeadAfter {
			silent = append(silent, s)
		}
	}
	for id := range d.subs {
		if !seen[id] {
			delete(d.subs, id)
		}
	}
	if len(silent) == 0 {
		return nil
	}

	var grid struct {
		Entries []tvhMux `json:"entries"`
	}
	if err := d.call(cfg, "GET", "/api/mpegts/mux/grid?limit=100000", nil, &grid); err != nil {
		return err
	}
	done := map[string]bool{}
	for _, s := range silent {
		for _, m := range grid.Entries {
			// mux names may contain "/", so compare the whole "network/mux/" part
			if !strings.Contains(s.Service, "/"+m.Network+"/"+m.Name+"/") {
				continue
			}
			key, ours := proxyKeyFromURL(m.URL)
			if !ours || done[m.UUID] {
				continue
			}
			if proxyHasClients(key) {
				d.subs[s.ID].since = now // connected: the producer is looking for a source
				continue
			}
			done[m.UUID] = true
			d.revive(cfg, m, s, key, now)
		}
	}
	return nil
}

func (d *tvhWatchdog) revive(cfg TVHConfig, m tvhMux, s tvhSubscription, key string, now time.Time) {
	st := d.muxes[m.UUID]
	if st == nil || now.Sub(st.next) > watchdogRetryMax {
		st = &reviveState{wait: watchdogRetry}
		d.muxes[m.UUID] = st
	}
	if now.Before(st.next) {
		return
	}
	st.next = now.Add(st.wait)
	if st.wait *= 2; st.wait > watchdogRetryMax {
		st.wait = watchdogRetryMax
	}
	log.Printf("TVH watchdog: '%s' gets no data and TVHeadend is not connected to %s; restarting mux '%s'", s.Title, key, m.Name)
	// Both changes go in one request, so the mux cannot be left disabled.
	nodes, _ := json.Marshal([]map[string]interface{}{{"uuid": m.UUID, "enabled": 0}, {"uuid": m.UUID, "enabled": 1}})
	if err := d.call(cfg, "POST", "/api/idnode/save", url.Values{"node": {string(nodes)}}, nil); err != nil {
		log.Printf("TVH watchdog: restarting mux '%s' failed: %v", m.Name, err)
	}
}

func runTVHWatchdog() {
	d := newTVHWatchdog()
	for {
		time.Sleep(watchdogInterval)
		configLock.RLock()
		cfg := Config.TVHeadend
		configLock.RUnlock()
		if cfg.URL != "" {
			_ = d.check(cfg) // monitorTVH already logs an unreachable TVHeadend
		}
	}
}
