package main

// The admin UI is not served at "/". "/" shows the honeypot website
// (honeypot.go) and the real UI lives at a secret path (file "ui_path" next to the binary, or
// TVH_UI_PATH). This only hides the UI from scanners and passers-by; it is
// NOT access control. The API stays behind the bearer token.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
)

var (
	uiPath   string // without slashes
	uiPathRe = regexp.MustCompile(`^[A-Za-z0-9_-]{4,64}$`)
)

func loadOrCreateUIPath(path string) (string, error) {
	valid := func(s string) (string, error) {
		s = strings.Trim(strings.TrimSpace(s), "/")
		if !uiPathRe.MatchString(s) {
			return "", fmt.Errorf("UI path must be 4-64 characters of letters, digits, - or _")
		}
		return s, nil
	}
	if v := os.Getenv("TVH_UI_PATH"); v != "" {
		return valid(v)
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = os.Chmod(path, 0600)
		return valid(string(data))
	} else if !os.IsNotExist(err) {
		return "", err
	}
	b := make([]byte, 9)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	p := hex.EncodeToString(b)
	if err := os.WriteFile(path, []byte(p+"\n"), 0600); err != nil {
		return "", err
	}
	log.Printf("Created secret admin UI path in %s", path)
	return p, nil
}

func isUIRequestPath(p string) bool {
	return uiPath != "" && (p == "/"+uiPath || p == "/"+uiPath+"/")
}
