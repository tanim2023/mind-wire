package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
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

type loginGuard struct {
	mu    sync.Mutex
	fails int
	until time.Time // no attempts are accepted before this time
}

// allowed says whether a password may be tried now; wait is how long to wait otherwise.
func (g *loginGuard) allowed() (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if d := time.Until(g.until); d > 0 {
		return false, d
	}
	return true, 0
}

// result records one attempt. Every wrong password after the fifth in a row locks sign-in for a minute.
func (g *loginGuard) result(ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ok {
		g.fails = 0
		return
	}
	if g.fails++; g.fails >= 5 {
		g.until = time.Now().Add(time.Minute)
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

func (a *App) hasPassword() bool { return a.setting("web_pass", "") != "" || a.cfg.WebPassword != "" }

func (a *App) checkPassword(pw string) bool {
	if pw == "" {
		return false
	}
	if salt, hash, ok := strings.Cut(a.setting("web_pass", ""), ":"); ok {
		return subtle.ConstantTimeCompare([]byte(hashPass(pw, salt)), []byte(hash)) == 1
	}
	return a.cfg.WebPassword != "" && subtle.ConstantTimeCompare([]byte(pw), []byte(a.cfg.WebPassword)) == 1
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
	if ok, _ := a.login.allowed(); !ok {
		return false
	}
	ok := a.checkPassword(p)
	a.login.result(ok)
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
			"from_config": a.setting("web_pass", "") == "" && a.cfg.WebPassword != ""})
	})
	mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		if ok, wait := a.login.allowed(); !ok {
			http.Error(w, "Too many wrong attempts. Try again in "+strconv.Itoa(int(wait.Seconds())+1)+" seconds.", http.StatusTooManyRequests)
			return
		}
		pw, _ := readJSON(r)["password"].(string)
		ok := a.checkPassword(pw)
		a.login.result(ok)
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
			if ok, _ := a.login.allowed(); !ok {
				http.Error(w, "Too many wrong attempts. Try again in a minute.", http.StatusTooManyRequests)
				return
			}
			ok := a.checkPassword(cur)
			a.login.result(ok)
			if !ok {
				http.Error(w, "The current password is wrong.", http.StatusForbidden)
				return
			}
		}
		if next == "" {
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
