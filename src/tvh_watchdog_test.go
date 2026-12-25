package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWatchdogRevivesOnlyDeadInputs(t *testing.T) {
	configLock.Lock()
	old := Config.Sources
	Config.Sources = map[string][]string{"main": {"http://x/{channel_id}.ts"}}
	configLock.Unlock()
	defer func() { configLock.Lock(); Config.Sources = old; configLock.Unlock() }()

	total := int64(1000)
	var saves []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status/subscriptions":
			json.NewEncoder(w).Encode(map[string]interface{}{"entries": []map[string]interface{}{
				{"id": 7, "state": "Running", "title": "DVR: X", "service": "IPTV #1/PL/bulk - A/B HD/Service01", "total_in": total},
				{"id": 8, "state": "Running", "title": "DVR: other", "service": "IPTV #1/Web/foreign/S", "total_in": 5},
			}})
		case "/api/mpegts/mux/grid":
			json.NewEncoder(w).Encode(map[string]interface{}{"entries": []map[string]string{
				{"uuid": "m1", "name": "bulk - A/B HD", "network": "PL", "iptv_url": "http://127.0.0.1:9000/main/42.ts"},
				{"uuid": "m2", "name": "foreign", "network": "Web", "iptv_url": "https://elsewhere/x.m3u8"},
			}})
		case "/api/idnode/save":
			saves = append(saves, r.FormValue("node"))
		}
	}))
	defer srv.Close()

	now := time.Unix(1000, 0)
	d := newTVHWatchdog()
	d.now = func() time.Time { return now }
	cfg := TVHConfig{URL: srv.URL}
	step := func(dt time.Duration) {
		now = now.Add(dt)
		if err := d.check(cfg); err != nil {
			t.Fatal(err)
		}
	}
	step(0)
	total += 500
	step(watchdogDeadAfter) // data is flowing
	if len(saves) != 0 {
		t.Fatal("healthy input was restarted")
	}

	// silent, but TVHeadend is connected to the proxy: hands off
	s := &Stream{Clients: map[chan []byte]context.Context{make(chan []byte): context.Background()}}
	streamsLock.Lock()
	streams["main:42"] = s
	streamsLock.Unlock()
	step(watchdogDeadAfter)
	if len(saves) != 0 {
		t.Fatal("input with a live proxy connection was restarted")
	}

	streamsLock.Lock()
	delete(streams, "main:42")
	streamsLock.Unlock()
	step(5 * time.Second)
	if len(saves) != 0 {
		t.Fatal("restarted too early after the connection was lost")
	}
	step(watchdogDeadAfter)
	if len(saves) != 1 || saves[0] != `[{"enabled":0,"uuid":"m1"},{"enabled":1,"uuid":"m1"}]` {
		t.Fatalf("dead input: %v", saves)
	}
	step(5 * time.Second)
	if len(saves) != 1 {
		t.Fatal("restart attempts are not spaced")
	}
}
