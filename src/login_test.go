package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

var testPasswords = []string{"First-Example-1", "druhé testovací heslo", "third example phrase"}

func loginServer(t *testing.T) http.Handler {
	t.Helper()
	uiPath = "testpanel"
	tok := strings.Repeat("t", 32)
	apiToken = tok
	initLogin(t.TempDir()+"/none.json", tok) // sets the session key
	loginCfg = &loginConfig{Iterations: 10000}
	for _, p := range testPasswords {
		loginCfg.Entries = append(loginCfg.Entries, newLoginEntry(p, loginCfg.Iterations))
	}
	failMu.Lock()
	fails = map[string]*failState{}
	failMu.Unlock()
	mux := http.NewServeMux()
	setupAPIRoutes(mux)
	return apiAuthMiddleware(mux, tok)
}

func doReq(h http.Handler, method, path, ip string, form url.Values, cookie *http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, body)
	req.RemoteAddr = ip + ":4444"
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sessionFrom(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	return nil
}

func TestLoginGateAndAllPasswords(t *testing.T) {
	h := loginServer(t)

	r := doReq(h, "GET", "/testpanel", "203.0.113.1", nil, nil, nil)
	if r.Code != 200 || !strings.Contains(r.Body.String(), "<title>Přístup</title>") || strings.Contains(r.Body.String(), "panel-session") {
		t.Fatalf("unauthenticated /testpanel must be the login form only: %d", r.Code)
	}
	if c := doReq(h, "GET", "/api/status", "203.0.113.1", nil, nil, nil).Code; c != 401 {
		t.Fatalf("api without credentials: %d", c)
	}

	for i, pw := range testPasswords {
		ip := "203.0.113." + string(rune('2'+i))
		rec := doReq(h, "POST", "/testpanel/login", ip, url.Values{"password": {pw}}, nil, nil)
		if rec.Code != 303 {
			t.Fatalf("password %d rejected: %d", i, rec.Code)
		}
		ck := sessionFrom(rec)
		if ck == nil || !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode {
			t.Fatalf("cookie flags: %+v", ck)
		}
		ui := doReq(h, "GET", "/testpanel", ip, nil, ck, nil)
		if ui.Code != 200 || !strings.Contains(ui.Body.String(), `name="panel-session"`) || strings.Contains(ui.Body.String(), "<title>Přístup</title>") {
			t.Fatalf("logged in /testpanel must serve the panel: %d", ui.Code)
		}
		if c := doReq(h, "GET", "/api/status", ip, nil, ck, nil).Code; c != 200 {
			t.Fatalf("api with session: %d", c)
		}
	}
}

func TestLoginRejectsWrongTamperedAndCrossSite(t *testing.T) {
	h := loginServer(t)
	rec := doReq(h, "POST", "/testpanel/login", "198.51.100.1", url.Values{"password": {"First-Example"}}, nil, nil)
	if rec.Code != 401 || sessionFrom(rec) != nil {
		t.Fatalf("wrong password: %d", rec.Code)
	}
	ok := doReq(h, "POST", "/testpanel/login", "198.51.100.2", url.Values{"password": {testPasswords[0]}}, nil, nil)
	ck := sessionFrom(ok)

	bad := *ck
	bad.Value = ck.Value[:len(ck.Value)-2] + "00"
	if c := doReq(h, "GET", "/api/status", "198.51.100.2", nil, &bad, nil).Code; c != 401 {
		t.Fatalf("tampered cookie accepted: %d", c)
	}
	expired := &http.Cookie{Name: sessionCookie, Value: signSession(time.Now().Add(-time.Hour).Unix())}
	if c := doReq(h, "GET", "/api/status", "198.51.100.2", nil, expired, nil).Code; c != 401 {
		t.Fatalf("expired cookie accepted: %d", c)
	}
	// cross-site write with a valid cookie
	if c := doReq(h, "POST", "/api/fallback", "198.51.100.2", nil, ck, map[string]string{"Origin": "https://evil.example"}).Code; c != 401 {
		t.Fatalf("cross-origin write accepted: %d", c)
	}
	// the bearer token still works
	if c := doReq(h, "GET", "/api/status", "198.51.100.3", nil, nil, map[string]string{"Authorization": "Bearer " + strings.Repeat("t", 32)}).Code; c != 200 {
		t.Fatalf("bearer token broken: %d", c)
	}
}

func TestLoginLockout(t *testing.T) {
	h := loginServer(t)
	ip := "192.0.2.77"
	var last int
	for i := 0; i < loginMaxFails+1; i++ {
		last = doReq(h, "POST", "/testpanel/login", ip, url.Values{"password": {"nope"}}, nil, nil).Code
	}
	if last != 429 {
		t.Fatalf("after %d failures the IP must be locked out, got %d", loginMaxFails, last)
	}
	// even the right password is refused while locked
	if c := doReq(h, "POST", "/testpanel/login", ip, url.Values{"password": {testPasswords[0]}}, nil, nil).Code; c != 429 {
		t.Fatalf("locked IP got %d", c)
	}
	// another client is unaffected
	if c := doReq(h, "POST", "/testpanel/login", "192.0.2.78", url.Values{"password": {testPasswords[1]}}, nil, nil).Code; c != 303 {
		t.Fatalf("other IP: %d", c)
	}
}

func TestClientIPTrustsHeadersOnlyFromOwnProxy(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.18.0.5:1234"
	r.Header.Set("CF-Connecting-IP", "198.51.100.9")
	if got := clientIP(r); got != "198.51.100.9" {
		t.Fatalf("behind our proxy: %s", got)
	}
	r.RemoteAddr = "203.0.113.50:1234" // public peer must not be able to spoof
	if got := clientIP(r); got != "203.0.113.50" {
		t.Fatalf("spoofed header trusted: %s", got)
	}
}
