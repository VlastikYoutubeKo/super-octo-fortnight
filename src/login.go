package main

// Password login for the admin panel.
//
// The panel lives at "/<ui_path>". With a ui_login.json
// next to the binary, that path shows only a password form until a valid
// password is entered; then a signed session cookie lets the browser call the
// API without pasting the bearer token. Several passwords can be valid at the
// same time. Passwords are stored only as salted PBKDF2 hashes. The bearer
// token keeps working for TVHeadend and scripts.

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie  = "tvp_session"
	sessionTTL     = 14 * 24 * time.Hour
	loginMaxFails  = 5
	loginLockBase  = time.Minute
	loginLockMax   = 6 * time.Hour
	loginFailDelay = 800 * time.Millisecond
)

type loginEntry struct {
	Salt string `json:"salt"`
	Hash string `json:"hash"`
}

type loginConfig struct {
	Iterations int          `json:"iterations"`
	Entries    []loginEntry `json:"entries"`
}

var (
	loginCfg   *loginConfig
	sessionKey []byte
	failMu     sync.Mutex
	fails      = map[string]*failState{}
)

type failState struct {
	count   int
	strikes int
	until   time.Time
}

func hashPassword(pw string, salt []byte, iter int) string {
	k, err := pbkdf2.Key(sha256.New, pw, salt, iter, 32)
	if err != nil {
		return ""
	}
	return hex.EncodeToString(k)
}

func newLoginEntry(pw string, iter int) loginEntry {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	return loginEntry{Salt: hex.EncodeToString(salt), Hash: hashPassword(pw, salt, iter)}
}

// initLogin loads ui_login.json; when it is missing the panel keeps working
// the old way (bearer token only).
func initLogin(path, apiToken string) {
	sum := sha256.Sum256([]byte("tvp-session:" + apiToken))
	sessionKey = sum[:]
	data, err := os.ReadFile(path)
	if err != nil {
		loginCfg = nil
		return
	}
	_ = os.Chmod(path, 0600)
	var c loginConfig
	if json.Unmarshal(data, &c) != nil || c.Iterations < 10000 || len(c.Entries) == 0 {
		log.Printf("ui_login.json is invalid; password login is disabled")
		loginCfg = nil
		return
	}
	loginCfg = &c
	log.Printf("Password login enabled (%d password(s))", len(c.Entries))
}

func loginEnabled() bool { return loginCfg != nil }

// checkPassword always walks every entry so the time does not reveal which
// entry matched.
func checkPassword(pw string) bool {
	if loginCfg == nil {
		return false
	}
	ok := 0
	for _, e := range loginCfg.Entries {
		salt, err := hex.DecodeString(e.Salt)
		if err != nil {
			continue
		}
		got := hashPassword(pw, salt, loginCfg.Iterations)
		if subtle.ConstantTimeCompare([]byte(got), []byte(e.Hash)) == 1 {
			ok = 1
		}
	}
	return ok == 1
}

func signSession(exp int64) string {
	p := strconv.FormatInt(exp, 10)
	m := hmac.New(sha256.New, sessionKey)
	m.Write([]byte(p))
	return p + "." + hex.EncodeToString(m.Sum(nil))
}

func validSessionValue(v string, now time.Time) bool {
	i := strings.Index(v, ".")
	if i < 1 {
		return false
	}
	exp, err := strconv.ParseInt(v[:i], 10, 64)
	if err != nil || now.Unix() > exp {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(v), []byte(signSession(exp))) == 1
}

func hasValidSession(r *http.Request) bool {
	if !loginEnabled() {
		return false
	}
	c, err := r.Cookie(sessionCookie)
	return err == nil && validSessionValue(c.Value, time.Now())
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || strings.Contains(r.Header.Get("CF-Visitor"), `"https"`)
}

func isTrustedProxyPeer(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || isOwnAddress(ip)
}

// isOwnAddress reports whether ip belongs to this machine: a reverse proxy on
// the same host may reach us through the public address.
func isOwnAddress(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// clientIP trusts forwarding headers only from our own reverse proxy.
func clientIP(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if host == "" {
		host = r.RemoteAddr
	}
	if isTrustedProxyPeer(r.RemoteAddr) {
		for _, h := range []string{"CF-Connecting-IP", "X-Real-IP"} {
			if v := strings.TrimSpace(r.Header.Get(h)); v != "" && net.ParseIP(v) != nil {
				return v
			}
		}
		if xf := r.Header.Get("X-Forwarded-For"); xf != "" {
			if v := strings.TrimSpace(strings.Split(xf, ",")[0]); net.ParseIP(v) != nil {
				return v
			}
		}
	}
	return host
}

func loginLocked(ip string, now time.Time) (bool, time.Duration) {
	failMu.Lock()
	defer failMu.Unlock()
	if f := fails[ip]; f != nil && now.Before(f.until) {
		return true, f.until.Sub(now)
	}
	return false, 0
}

func loginFailed(ip string, now time.Time) {
	failMu.Lock()
	defer failMu.Unlock()
	if len(fails) > 5000 {
		fails = map[string]*failState{}
	}
	f := fails[ip]
	if f == nil {
		f = &failState{}
		fails[ip] = f
	}
	f.count++
	if f.count >= loginMaxFails {
		f.strikes++
		d := loginLockBase << (f.strikes - 1)
		if d > loginLockMax || d <= 0 {
			d = loginLockMax
		}
		f.until = now.Add(d)
		f.count = 0
		log.Printf("Login: %s locked out for %s after repeated wrong passwords", ip, d)
	}
}

func loginSucceeded(ip string) {
	failMu.Lock()
	delete(fails, ip)
	failMu.Unlock()
}

// sameOrigin protects cookie-authenticated writes against cross-site requests.
func sameOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

const loginFormHTML = `<!DOCTYPE html><html lang="cs"><head><meta charset="UTF-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow"><title>Přístup</title><style>
:root{color-scheme:light dark}body{margin:0;min-height:100vh;display:grid;place-items:center;font:16px/1.5 system-ui,sans-serif;background:#e8ecf0;color:#121c26}
form{width:min(22rem,90vw);background:#f7f8fa;border:1px solid #d3d9e0;border-radius:10px;padding:22px}
h1{font-size:1.1rem;margin:0 0 12px}input{width:100%;padding:9px 10px;border:1px solid #d3d9e0;border-radius:7px;font:inherit;background:#fff;color:inherit;box-sizing:border-box}
button{margin-top:12px;width:100%;padding:9px;border:0;border-radius:7px;background:#2450d9;color:#fff;font:600 1rem system-ui,sans-serif;cursor:pointer}
.err{color:#cb3b3b;margin:0 0 10px;font-size:.95rem}
@media(prefers-color-scheme:dark){body{background:#0e141b;color:#e7edf3}form{background:#161e27;border-color:#2a3644}input{background:#0e141b;border-color:#2a3644}button{background:#6f94ff;color:#0e141b}}
</style></head><body><form method="post" action="LOGIN_ACTION" autocomplete="off"><h1>Přístup</h1>ERR_BLOCK<input type="password" name="password" placeholder="Heslo" aria-label="Heslo" autofocus><button type="submit">Vstoupit</button></form></body></html>`

func renderLogin(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	errBlock := ""
	if msg != "" {
		errBlock = `<p class="err" role="alert">` + html.EscapeString(msg) + `</p>`
	}
	page := strings.Replace(loginFormHTML, "LOGIN_ACTION", "/"+uiPath+"/login", 1)
	fmt.Fprint(w, strings.Replace(page, "ERR_BLOCK", errBlock, 1))
}

func setupLoginRoutes(mux *http.ServeMux) {
	if uiPath == "" {
		return
	}
	mux.HandleFunc("POST /"+uiPath+"/login", func(w http.ResponseWriter, r *http.Request) {
		if !loginEnabled() {
			http.NotFound(w, r)
			return
		}
		ip := clientIP(r)
		if locked, wait := loginLocked(ip, time.Now()); locked {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			renderLogin(w, http.StatusTooManyRequests, "Příliš mnoho pokusů. Zkuste to později.")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil {
			renderLogin(w, http.StatusBadRequest, "Neplatný požadavek.")
			return
		}
		if !checkPassword(strings.TrimSpace(r.PostForm.Get("password"))) {
			loginFailed(ip, time.Now())
			time.Sleep(loginFailDelay)
			renderLogin(w, http.StatusUnauthorized, "Špatné heslo.")
			return
		}
		loginSucceeded(ip)
		exp := time.Now().Add(sessionTTL)
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: signSession(exp.Unix()), Path: "/", Expires: exp,
			HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r)})
		log.Printf("Login: %s signed in", ip)
		http.Redirect(w, r, "/"+uiPath, http.StatusSeeOther)
	})
	mux.HandleFunc("POST /"+uiPath+"/logout", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
			HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r)})
		http.Redirect(w, r, "/"+uiPath, http.StatusSeeOther)
	})
}

func isUIPostPath(p string) bool {
	return uiPath != "" && (p == "/"+uiPath+"/login" || p == "/"+uiPath+"/logout")
}
