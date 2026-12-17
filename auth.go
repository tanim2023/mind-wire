package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sign-in for the web page. There is one user and one password. The password is set on the Settings page and
// stored only as a salted hash; web_password in config.json still works when no password was set on the page.
// A signed cookie keeps the browser signed in, so nothing about sessions has to be stored.

const (
	sessionCookie = "mw_session"
	sessionDays   = 30
	passIter      = 210000
)

// loginGuard slows down password guessing, separately for each address the attempts come from, so that
// someone guessing on the network cannot lock the owner out.
type loginGuard struct {
	mu  sync.Mutex
	ips map[string]*loginTries
}

type loginTries struct {
	fails int
	until time.Time // no attempts are accepted from this address before this time
}

// clientIP is the address a request comes from. A reverse proxy on this machine is believed about the address
// it forwards for; nobody else is.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if f := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); f != "" {
			return f
		}
	}
	return host
}

// allowed says whether a password may be tried from this address now; wait is how long to wait otherwise.
func (g *loginGuard) allowed(ip string) (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t := g.ips[ip]; t != nil {
		if d := time.Until(t.until); d > 0 {
			return false, d
		}
	}
	return true, 0
}

// result records one attempt. Every wrong password after the fifth in a row locks sign-in from that address for a minute.
func (g *loginGuard) result(ip string, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ok {
		delete(g.ips, ip)
		return
	}
	if g.ips == nil {
		g.ips = map[string]*loginTries{}
	}
	if len(g.ips) > 5000 { // forget addresses whose lock has run out, so the list cannot grow without end
		for k, t := range g.ips {
			if time.Now().After(t.until) {
				delete(g.ips, k)
			}
		}
	}
	t := g.ips[ip]
	if t == nil {
		t = &loginTries{}
		g.ips[ip] = t
	}
	if t.fails++; t.fails >= 5 {
		t.until = time.Now().Add(time.Minute)
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func hashPass(pw, saltHex string) string {
	salt, _ := hex.DecodeString(saltHex)
	k, _ := pbkdf2.Key(sha256.New, pw, salt, passIter, 32)
	return hex.EncodeToString(k)
}

func (a *App) hasPassword() bool {
	return a.setting("web_pass", "") != "" || a.conf().WebPassword != ""
}

func (a *App) checkPassword(pw string) bool {
	if pw == "" {
		return false
	}
	if salt, hash, ok := strings.Cut(a.setting("web_pass", ""), ":"); ok {
		return subtle.ConstantTimeCompare([]byte(hashPass(pw, salt)), []byte(hash)) == 1
	}
	return a.conf().WebPassword != "" && subtle.ConstantTimeCompare([]byte(pw), []byte(a.conf().WebPassword)) == 1
}

func (a *App) sessionSecret() []byte {
	s := a.setting("session_secret", "")
	if s == "" {
		s = randHex(32)
		a.setSetting("session_secret", s)
	}
	return []byte(s)
}

func (a *App) sign(payload string) string {
	m := hmac.New(sha256.New, a.sessionSecret())
	m.Write([]byte(payload))
	return hex.EncodeToString(m.Sum(nil))
}

func (a *App) validSession(v string) bool {
	exp, mac, ok := strings.Cut(v, ".")
	if !ok || !hmac.Equal([]byte(mac), []byte(a.sign(exp))) {
		return false
	}
	t, err := strconv.ParseInt(exp, 10, 64)
	return err == nil && time.Now().Unix() < t
}

func (a *App) setSession(w http.ResponseWriter, r *http.Request, on bool) {
	c := &http.Cookie{Name: sessionCookie, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"}
	if on {
		exp := strconv.FormatInt(time.Now().Add(sessionDays*24*time.Hour).Unix(), 10)
		c.Value, c.MaxAge = exp+"."+a.sign(exp), sessionDays*24*3600
	}
	http.SetCookie(w, c)
}

// signedIn accepts the browser's cookie, or a password sent by a script (basic auth or bearer), or the key the
// agent's own shell commands use to reach this server.
func (a *App) signedIn(r *http.Request) bool {
	if c, err := r.Cookie(sessionCookie); err == nil && a.validSession(c.Value) {
		return true
	}
	_, p, _ := r.BasicAuth()
	if p == "" {
		p = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if p == "" {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(p), []byte(a.localKey)) == 1 {
		return true
	}
	ip := clientIP(r)
	if ok, _ := a.login.allowed(ip); !ok {
		return false
	}
	ok := a.checkPassword(p)
	a.login.result(ip, ok)
	return ok
}

func (a *App) auth(next http.Handler) http.Handler {
	open := map[string]bool{"/login.html": true, "/style.css": true, "/api/login": true, "/api/auth": true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if open[p] || !a.hasPassword() || a.signedIn(r) {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/") {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "/login.html", http.StatusFound)
	})
}

func (a *App) authRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth", func(w http.ResponseWriter, r *http.Request) {
		set := a.hasPassword()
		writeJSON(w, map[string]any{"password_set": set, "signed_in": !set || a.signedIn(r),
			"from_config": a.setting("web_pass", "") == "" && a.conf().WebPassword != ""})
	})
	mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		if ok, wait := a.login.allowed(ip); !ok {
			http.Error(w, "Too many wrong attempts. Try again in "+strconv.Itoa(int(wait.Seconds())+1)+" seconds.", http.StatusTooManyRequests)
			return
		}
		pw, _ := readJSON(r)["password"].(string)
		ok := a.checkPassword(pw)
		a.login.result(ip, ok)
		if !ok {
			time.Sleep(600 * time.Millisecond)
			http.Error(w, "Wrong password.", http.StatusUnauthorized)
			return
		}
		a.setSession(w, r, true)
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/logout", func(w http.ResponseWriter, r *http.Request) {
		a.setSession(w, r, false)
		writeJSON(w, map[string]any{"ok": true})
	})
	// set, change or remove the password. Changing it signs out every other browser.
	mux.HandleFunc("POST /api/password", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		cur, _ := m["current"].(string)
		next, _ := m["new"].(string)
		if a.hasPassword() {
			if ok, _ := a.login.allowed(clientIP(r)); !ok {
				http.Error(w, "Too many wrong attempts. Try again in a minute.", http.StatusTooManyRequests)
				return
			}
			ok := a.checkPassword(cur)
			a.login.result(clientIP(r), ok)
			if !ok {
				http.Error(w, "The current password is wrong.", http.StatusForbidden)
				return
			}
		}
		if next == "" {
			if !a.localOnly() && a.conf().WebPassword == "" {
				http.Error(w, "The page is open to other machines, so it must keep a password. Change it instead of removing it.", 400)
				return
			}
			a.setSetting("web_pass", "")
		} else if len(next) < 8 {
			http.Error(w, "Use at least 8 characters.", 400)
			return
		} else {
			salt := randHex(16)
			a.setSetting("web_pass", salt+":"+hashPass(next, salt))
		}
		a.setSetting("session_secret", randHex(32))
		a.setSession(w, r, a.hasPassword())
		writeJSON(w, map[string]any{"ok": true, "password_set": a.hasPassword()})
	})
}

// localOnly says whether the page listens on this machine only.
func (a *App) localOnly() bool {
	lh, _, _ := net.SplitHostPort(a.conf().Listen)
	return isLoopback(lh)
}
