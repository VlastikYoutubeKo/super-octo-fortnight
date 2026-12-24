package main

import (
	"crypto/md5"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// A playlist cached by a loopback caller must not leak 127.0.0.1 to TVHeadend.
func TestCachedPlaylistUsesCallersHost(t *testing.T) {
	wd, _ := os.Getwd()
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	query := "provider=p&countries=PL"
	body := "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",A\nhttp://127.0.0.1:9000/main/1.ts\n#EXTINF:-1,B\nhttp://127.0.0.1:9000/main/2.ts"
	os.WriteFile(fmt.Sprintf("m3u_cache_%x.m3u", md5.Sum([]byte(query))), []byte(body), 0644)
	mux := http.NewServeMux()
	setupM3URoutes(mux)
	for _, host := range []string{"192.0.2.10:9005", "127.0.0.1:9005", "192.0.2.10:9005"} {
		req := httptest.NewRequest("GET", "/api/playlist/bulk.m3u?"+query, nil)
		req.Host = host
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		name := strings.Split(host, ":")[0]
		if want := strings.ReplaceAll(body, "127.0.0.1", name); rec.Code != 200 || rec.Body.String() != want {
			t.Fatalf("%s: %d\n%s", host, rec.Code, rec.Body.String())
		}
	}
}
