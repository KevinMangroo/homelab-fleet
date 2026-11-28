package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
)

// Who can do what:
//   - The dashboard (one admin user, bcrypt password) gets a session cookie and can do everything.
//   - API tokens (an assistant, the iPhone) are bearer tokens scoped by an action list. An empty list = read-only.
//   - Device tokens only work on /ws/agent (see deviceFor). API tokens never work there, and device tokens never work here.

const (
	sessionCookie = "__Host-homelab" // __Host-: Secure, Path=/, no Domain, so no other site or subdomain can set it
	sessionTTL    = 14 * 24 * time.Hour
	maxFailures   = 5 // failed logins allowed per minute before 429
)

//go:embed web/login.html
var loginHTML []byte

type adminConfig struct {
	User         string `json:"user"`
	PasswordHash string `json:"password_hash"` // from `hub -hash-password`
}

type apiToken struct {
	Hash    string   `json:"hash"`    // hex SHA-256, from `hub -gen-token`
	Actions []string `json:"actions"` // ["*"] = everything, ["wake","sleep"], or [] = read-only
}

type caller struct {
	name    string // for the audit log
	actions []string
	session bool // logged-in dashboard (as opposed to a bearer token)
}

func (c caller) may(action string) bool {
	return slices.Contains(c.actions, "*") || slices.Contains(c.actions, action)
}

// caller identifies the request by bearer token or session cookie.
func (h *hub) caller(r *http.Request) (caller, bool) {
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		got := []byte(hashToken(tok))
		for name, t := range h.cfg.APITokens {
			if tok != "" && subtle.ConstantTimeCompare(got, []byte(strings.ToLower(t.Hash))) == 1 {
				return caller{name: "token " + name, actions: t.Actions}, true
			}
		}
		return caller{}, false // a wrong token never falls back to the cookie
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		h.mu.Lock()
		exp, ok := h.sessions[c.Value]
		if ok && time.Now().After(exp) {
			delete(h.sessions, c.Value)
			ok = false
		}
		h.mu.Unlock()
		if ok {
			return caller{name: "dashboard (" + h.cfg.Admin.User + ")", actions: []string{"*"}, session: true}, true
		}
	}
	return caller{}, false
}

// needAuth wraps API handlers: 401 without a valid session or token.
func (h *hub) needAuth(next func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, ok := h.caller(r)
		if !ok {
			reply(w, http.StatusUnauthorized, result{Output: "log in, or send Authorization: Bearer <api token>"})
			return
		}
		next(w, r, c)
	}
}

func (h *hub) index(w http.ResponseWriter, r *http.Request) {
	if c, ok := h.caller(r); !ok || !c.session {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(indexHTML)
}

func (h *hub) loginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(loginHTML)
}

func (h *hub) login(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-origin login refused", http.StatusForbidden)
		return
	}
	now := time.Now()
	h.mu.Lock()
	h.failures = slices.DeleteFunc(h.failures, func(t time.Time) bool { return now.Sub(t) > time.Minute })
	limited := len(h.failures) >= maxFailures
	h.mu.Unlock()
	if limited {
		http.Error(w, "too many failed logins; wait a minute", http.StatusTooManyRequests)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	user, pass := r.PostFormValue("user"), r.PostFormValue("password")
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(h.cfg.Admin.User)) == 1
	// Always run bcrypt, so a wrong username takes as long as a wrong password.
	passOK := bcrypt.CompareHashAndPassword([]byte(h.cfg.Admin.PasswordHash), []byte(pass)) == nil
	if !userOK || !passOK {
		h.mu.Lock()
		h.failures = append(h.failures, now)
		h.mu.Unlock()
		log.Printf("failed login for %q from %s", user, clientAddr(r))
		http.Redirect(w, r, "/login?failed=1", http.StatusSeeOther)
		return
	}

	sid := randomHex(32)
	h.mu.Lock()
	for id, exp := range h.sessions { // tidy up while we're here
		if now.After(exp) {
			delete(h.sessions, id)
		}
	}
	// ponytail: sessions live in memory, so a hub restart logs you out. Persist them if that gets annoying.
	h.sessions[sid] = now.Add(sessionTTL)
	h.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: sid, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	log.Printf("login: %s from %s", user, clientAddr(r))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (h *hub) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		h.mu.Lock()
		delete(h.sessions, c.Value)
		h.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// publicHost is the host the browser actually used. Behind `tailscale serve` (hub on loopback), the
// proxy may rewrite Host and pass the original in X-Forwarded-Host. That header is only trusted from loopback.
func publicHost(r *http.Request) string {
	if xf := r.Header.Get("X-Forwarded-Host"); xf != "" && isLoopback(r.RemoteAddr) {
		return xf
	}
	return r.Host
}

// sameOrigin is true when there's no Origin header (curl, Shortcuts, an assistant) or it matches our host.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && strings.EqualFold(u.Host, publicHost(r))
}

// clientAddr is for logs only, never for auth: behind tailscale serve, RemoteAddr is always 127.0.0.1.
func clientAddr(r *http.Request) string {
	addr := r.RemoteAddr
	if isLoopback(addr) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			addr = strings.TrimSpace(strings.Split(xff, ",")[0])
		}
	}
	if u := r.Header.Get("Tailscale-User-Login"); u != "" && isLoopback(r.RemoteAddr) {
		addr += " (" + u + ")"
	}
	return addr
}

func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	ip := net.ParseIP(host)
	return err == nil && ip != nil && ip.IsLoopback()
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

var stdin = bufio.NewReader(os.Stdin)

// readPassword reads without echo on a terminal, or reads a plain line when stdin is piped.
func readPassword(prompt string) []byte {
	fmt.Fprint(os.Stderr, prompt)
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			log.Fatal(err)
		}
		return b
	}
	line, _ := stdin.ReadString('\n')
	return []byte(strings.TrimPrefix(strings.TrimRight(line, "\r\n"), string([]byte{0xef, 0xbb, 0xbf}))) // PowerShell may pipe a UTF-8 BOM
}

func hashPassword() {
	pw := readPassword("new dashboard password: ")
	if len(pw) < 10 {
		log.Fatal("use at least 10 characters")
	}
	if string(readPassword("again: ")) != string(pw) {
		log.Fatal("passwords don't match")
	}
	hash, err := bcrypt.GenerateFromPassword(pw, 12)
	if err != nil {
		log.Fatal(err) // e.g. longer than bcrypt's 72-byte limit
	}
	fmt.Printf("password_hash (hub.json → \"admin\"): %s\n", hash)
}
