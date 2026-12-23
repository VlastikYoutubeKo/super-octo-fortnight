package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestSourceRecoveryRequiresMedia(t *testing.T) {
	previous := Config
	Config = AppConfig{Proxies: []string{"http://127.0.0.1:1"}}
	t.Cleanup(func() { Config = previous })
	packets := make([]byte, 3*188)
	for offset := 0; offset < len(packets); offset += 188 {
		packets[offset] = 0x47
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("recovery must fetch media, got %s", r.Method)
		}
		switch r.URL.Path {
		case "/ts":
			w.Write(packets)
		case "/hls":
			w.Write([]byte("#EXTM3U\n#EXTINF:10,\nsegment.ts\n"))
		case "/redirect-media":
			http.Redirect(w, r, "/ts", http.StatusFound)
		case "/redirect-error":
			http.Redirect(w, r, "/missing", http.StatusFound)
		case "/html":
			w.Write([]byte("<html>Server unavailable</html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	for _, test := range []struct {
		path string
		want bool
	}{
		{"/ts", true}, {"/hls", true}, {"/redirect-media", true},
		{"/redirect-error", false}, {"/missing", false}, {"/html", false},
	} {
		t.Run(test.path, func(t *testing.T) {
			if got := checkSourceHealth(server.URL + test.path); got != test.want {
				t.Fatalf("checkSourceHealth = %t, want %t", got, test.want)
			}
		})
	}
}

func TestSourceRecoveryKeepsAlternateSources(t *testing.T) {
	previous := streams
	t.Cleanup(func() { streams = previous })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Stream{
		Urls:       []string{"source-a", "source-b", "source-c", FallbackURL},
		Clients:    map[chan []byte]context.Context{make(chan []byte): context.Background()},
		OnFallback: true, CancelFunc: cancel,
	}
	streams = map[string]*Stream{"test": s}
	if !restartStreamWithSource("test", 1) {
		t.Fatal("recovery rejected a working alternate")
	}
	want := []string{"source-b", "source-a", "source-c", FallbackURL}
	if !reflect.DeepEqual(s.Urls, want) {
		t.Fatalf("recovery discarded source alternatives: %v", s.Urls)
	}
	if s.OnFallback || s.LastRetry.IsZero() || ctx.Err() == nil {
		t.Fatal("recovery did not cancel fallback and update its state")
	}
}
