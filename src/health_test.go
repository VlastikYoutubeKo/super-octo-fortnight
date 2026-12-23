package main

import (
	"testing"
	"time"
)

func TestHealthSummaryAndVerdict(t *testing.T) {
	healthMu.Lock()
	healthEvents = nil
	healthMu.Unlock()
	u := "http://h.example/live/acc1/pw/1.ts"
	for i := 0; i < 20; i++ {
		recordUpstream("main:1", u, "ok", 0)
	}
	recordUpstream("main:1", u, "http_403", 0)
	recordUpstream("main:1", u, "session_end", 30*time.Minute)
	recordUpstream("main:1", u, "session_stop", 2*time.Hour)
	recordUpstream("main:1", "/local/fallback.mp4", "ok", 0) // ignored: not an Xtream URL

	accts, bad := summarizeHealth(time.Now())
	if len(accts) != 1 || accts[0].Account != "acc1" {
		t.Fatalf("accounts: %+v", accts)
	}
	a := accts[0]
	if a.OK != 20 || a.Failures["http_403"] != 1 || a.Sessions != 1 || a.ShortSessions != 0 || a.LongestS < 7000 {
		t.Fatalf("summary: %+v", a)
	}
	if a.Verdict != "good" {
		t.Fatalf("verdict: %s", a.Verdict)
	}
	if len(bad) != 1 || bad[0].Kind != "http_403" {
		t.Fatalf("recent failures: %+v", bad)
	}
	if healthVerdict(AcctHealth{Attempts: 5}) != "not_enough_data" {
		t.Fatal("tiny sample must not get a verdict")
	}
	if healthVerdict(AcctHealth{Attempts: 100, OK: 60}) != "bad" {
		t.Fatal("40% failures must be bad")
	}
	if healthVerdict(AcctHealth{Attempts: 100, OK: 100, Sessions: 10, ShortSessions: 5}) != "shaky" {
		t.Fatal("many short sessions must be shaky")
	}
}
