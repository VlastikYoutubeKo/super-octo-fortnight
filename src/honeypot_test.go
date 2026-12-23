package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func hpServer() http.Handler {
	uiPath = "s3cretpath12"
	mux := http.NewServeMux()
	setupAPIRoutes(mux)
	return apiAuthMiddleware(mux, strings.Repeat("t", 32))
}

func hpGet(h http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	req.RemoteAddr = "203.0.113.9:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHoneypotHomeAndRouting(t *testing.T) {
	h := hpServer()
	home := hpGet(h, "/")
	if home.Code != 200 || !strings.Contains(home.Body.String(), "Televize po síti") {
		t.Fatalf("home: %d", home.Code)
	}
	for _, leak := range []string{"Stream Proxy", "/api", "s3cretpath12", "tvh_api_token", "9005"} {
		if strings.Contains(home.Body.String(), leak) {
			t.Fatalf("honeypot leaks %q", leak)
		}
	}
	if c := hpGet(h, "/admin").Code; c != 404 {
		t.Fatalf("/admin: %d", c)
	}
	if c := hpGet(h, "/navody/BAD_slug").Code; c != 404 {
		t.Fatalf("bad slug: %d", c)
	}
	if c := hpGet(h, "/navody/spatny-slug-abc123").Code; c != 404 {
		t.Fatalf("slug that does not match its id must be 404: %d", c)
	}
	if c := hpGet(h, "/navody/strana/1").Code; c != 404 {
		t.Fatalf("strana/1 should not exist: %d", c)
	}
	if c := hpGet(h, "/api/status").Code; c != 401 {
		t.Fatalf("api: %d", c)
	}
	if r := hpGet(h, "/robots.txt"); r.Code != 200 || !strings.Contains(r.Body.String(), "Disallow: /navody/") {
		t.Fatal("robots.txt")
	}
	for _, p := range []string{"/rss.xml", "/hledat?q=m3u", "/archiv/2024/03", "/archiv/2024/03/strana/9", "/stitek/m3u-playlist", "/stitek/m3u-playlist/strana/4", "/slovnik/", "/poznamky/strana/40"} {
		if c := hpGet(h, p).Code; c != 200 {
			t.Fatalf("%s: %d", p, c)
		}
	}
	if c := hpGet(h, "/stitek/neexistuje").Code; c != 404 {
		t.Fatalf("unknown tag: %d", c)
	}
	if c := hpGet(h, "/archiv/1999/01").Code; c != 404 {
		t.Fatalf("archive outside range: %d", c)
	}
	if body := hpGet(h, "/hledat?q=%3Cscript%3Ealert(1)%3C/script%3E").Body.String(); strings.Contains(body, "<script>alert") {
		t.Fatal("search query must be escaped")
	}
}

func TestHoneypotIsDeterministicAndEndless(t *testing.T) {
	h := hpServer()
	href := regexp.MustCompile(`href="(/(?:navody|reseni-problemu|technologie|slovnik|poznamky)/[a-z0-9-]+-[0-9a-z]{6})"`)
	cur := "/navody/"
	seen := map[string]bool{}
	articles := 0
	for depth := 0; depth < 40; depth++ {
		a, b := hpGet(h, cur), hpGet(h, cur)
		if a.Code != 200 {
			t.Fatalf("%s -> %d", cur, a.Code)
		}
		if a.Body.String() != b.Body.String() {
			t.Fatalf("%s is not deterministic", cur)
		}
		body := a.Body.String()
		if len(body) < 4000 {
			t.Fatalf("%s is too thin (%d bytes)", cur, len(body))
		}
		if strings.Count(body, "<a href=") < 30 {
			t.Fatalf("%s has too few links", cur)
		}
		if strings.HasSuffix(cur, "/") == false {
			articles++
			if !strings.Contains(body, "Časté otázky") || !strings.Contains(body, "<table>") || !strings.Contains(body, "Související články") {
				t.Fatalf("%s is missing article parts", cur)
			}
		}
		seen[cur] = true
		next := ""
		for _, m := range href.FindAllStringSubmatch(body, -1) {
			if !seen[m[1]] {
				next = m[1]
				break
			}
		}
		if next == "" {
			t.Fatalf("dead end at %s", cur)
		}
		cur = next
	}
	if articles < 30 {
		t.Fatalf("only %d articles crawled", articles)
	}
}

func TestSecretUIStillServed(t *testing.T) {
	h := hpServer()
	if hpGet(h, "/s3cretpath12").Code != 200 {
		t.Fatal("admin UI path must still work")
	}
}

func TestLoadOrCreateUIPath(t *testing.T) {
	t.Setenv("TVH_UI_PATH", "")
	f := t.TempDir() + "/ui_path"
	a, err := loadOrCreateUIPath(f)
	if err != nil || !uiPathRe.MatchString(a) {
		t.Fatalf("create: %q %v", a, err)
	}
	if b, _ := loadOrCreateUIPath(f); a != b {
		t.Fatal("path must be stable across restarts")
	}
	t.Setenv("TVH_UI_PATH", "../etc")
	if _, err := loadOrCreateUIPath(f); err == nil {
		t.Fatal("invalid env path must be rejected")
	}
}
