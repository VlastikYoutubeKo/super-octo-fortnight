package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestClassifyUserInfo(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cases := []struct {
		name  string
		ui    map[string]interface{}
		state string
	}{
		{"active", map[string]interface{}{"auth": float64(1), "status": "Active", "exp_date": "1900000000"}, "ok"},
		{"expired status", map[string]interface{}{"auth": float64(1), "status": "Expired", "exp_date": "1900000000"}, "expired"},
		{"past exp_date", map[string]interface{}{"auth": float64(1), "status": "Active", "exp_date": "1700000000"}, "expired"},
		{"auth failed", map[string]interface{}{"auth": float64(0)}, "error"},
		{"lifetime (no exp)", map[string]interface{}{"auth": float64(1), "status": "Active"}, "ok"},
	}
	for _, c := range cases {
		if got, _, _ := classifyUserInfo(c.ui, now); got != c.state {
			t.Errorf("%s: got %s want %s", c.name, got, c.state)
		}
	}
}

func TestGuardedDoBackoffAfterBan(t *testing.T) {
	upstreamMinGap = 0
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(403)
		w.Write([]byte("[Bot-Protection]: You are banned for repeated abuse"))
	}))
	defer srv.Close()

	do := func() error {
		req, _ := http.NewRequest("GET", srv.URL+"/player_api.php", nil)
		_, err := guardedDo(http.DefaultClient, req)
		return err
	}
	if err := do(); !errors.Is(err, errUpstreamBanned) {
		t.Fatalf("first call: want errUpstreamBanned, got %v", err)
	}
	if err := do(); !errors.Is(err, errUpstreamBanned) {
		t.Fatalf("second call: want errUpstreamBanned, got %v", err)
	}
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Fatalf("host was hit %d times; back-off should have blocked the 2nd request", n)
	}
}

func TestGuardedDoPlain403IsNotABan(t *testing.T) {
	upstreamMinGap = 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL, nil)
	if _, err := guardedDo(http.DefaultClient, req); err == nil || errors.Is(err, errUpstreamBanned) {
		t.Fatalf("plain 403 should be an ordinary error, got %v", err)
	}
	if !guard.bannedUntil(req.URL.Host).IsZero() {
		t.Fatal("plain 403 must not start a back-off")
	}
}

func TestCheckAccountFallsOverToNextMirror(t *testing.T) {
	upstreamMinGap = 0
	banned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte("[Bot-Protection]: banned"))
	}))
	defer banned.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"user_info":{"auth":1,"status":"Active","exp_date":"4000000000","active_cons":"1","max_connections":"3"}}`))
	}))
	defer good.Close()

	st := checkAccount(accountRef{
		Provider: Provider{Username: "u", Password: "p", SourceID: "1"},
		Domains:  []string{banned.URL, good.URL},
	})
	if st.State != "ok" || st.MaxCons != 3 || st.ActiveCons != 1 {
		t.Fatalf("unexpected status: %+v", st)
	}

	st = checkAccount(accountRef{Provider: Provider{Username: "u", Password: "p"}, Domains: []string{banned.URL}})
	if st.State != "banned" || st.BannedUntil == 0 {
		t.Fatalf("want banned with BannedUntil, got %+v", st)
	}
}
