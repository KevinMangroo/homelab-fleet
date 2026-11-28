package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"golang.org/x/crypto/bcrypt"
)

func TestAuth(t *testing.T) {
	pwHash, _ := bcrypt.GenerateFromPassword([]byte("correct horse battery"), bcrypt.MinCost)
	cfg := config{
		Devices: map[string]string{"main-pc": hashToken("device-tok")},
		WOL:     map[string]wolTarget{"main-pc": {MAC: "02:00:00:00:00:01", Broadcast: "127.0.0.1"}},
		Admin:   &adminConfig{User: "admin", PasswordHash: string(pwHash)},
		APITokens: map[string]apiToken{
			"assistant": {Hash: hashToken("assistant-tok"), Actions: []string{"*"}},
			"widget":    {Hash: hashToken("widget-tok"), Actions: []string{}},
			"shortcuts": {Hash: hashToken("shortcuts-tok"), Actions: []string{"wake", "sleep"}},
		},
	}
	h := newHub(cfg, log.New(io.Discard, "", 0))
	srv := httptest.NewServer(h.routes())
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	do := func(method, path, body string, hdr ...string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp
	}
	expect := func(desc string, resp *http.Response, code int) {
		t.Helper()
		if resp.StatusCode != code {
			t.Errorf("%s: got %d, want %d", desc, resp.StatusCode, code)
		}
	}
	bearer := func(tok string) []string {
		return []string{"Authorization", "Bearer " + tok, "Content-Type", "application/json"}
	}
	wake := `{"action":"wake"}`
	act := "/api/machines/main-pc/actions"

	// Nothing works anonymously.
	if r := do("GET", "/", ""); r.StatusCode != 303 || r.Header.Get("Location") != "/login" {
		t.Errorf("GET / anonymous: %d → %q, want 303 → /login", r.StatusCode, r.Header.Get("Location"))
	}
	expect("GET /api/machines anonymous", do("GET", "/api/machines", ""), 401)
	expect("POST action anonymous", do("POST", act, wake, "Content-Type", "application/json"), 401)
	expect("GET /ws/ui anonymous", do("GET", "/ws/ui", ""), 401)
	expect("device token on /api", do("GET", "/api/machines", "", bearer("device-tok")...), 401)
	expect("wrong token", do("GET", "/api/machines", "", bearer("nope")...), 401)

	// Token scopes.
	expect("widget reads", do("GET", "/api/machines", "", bearer("widget-tok")...), 200)
	expect("widget reads one", do("GET", "/api/machines/main-pc", "", bearer("widget-tok")...), 200)
	expect("widget wakes", do("POST", act, wake, bearer("widget-tok")...), 403)
	expect("shortcuts wakes", do("POST", act, wake, bearer("shortcuts-tok")...), 200)
	expect("shortcuts kills", do("POST", act, `{"action":"kill","args":{}}`, bearer("shortcuts-tok")...), 403)
	expect("shortcuts reads audit", do("GET", "/api/audit", "", bearer("shortcuts-tok")...), 403)
	expect("assistant reads audit", do("GET", "/api/audit", "", bearer("assistant-tok")...), 200)
	expect("unknown machine", do("GET", "/api/machines/nope", "", bearer("assistant-tok")...), 404)
	if len(h.recent) != 1 || !strings.Contains(string(h.recent[0]), `"by":"token shortcuts"`) {
		t.Errorf("audit should record the shortcuts wake: %s", h.recent)
	}

	// Login.
	form := func(user, pw string) string { return url.Values{"user": {user}, "password": {pw}}.Encode() }
	fh := []string{"Content-Type", "application/x-www-form-urlencoded"}
	if r := do("POST", "/login", form("admin", "wrong"), fh...); r.Header.Get("Location") != "/login?failed=1" || len(r.Cookies()) != 0 {
		t.Errorf("bad password should bounce with no cookie: %d %q", r.StatusCode, r.Header.Get("Location"))
	}
	expect("cross-site login", do("POST", "/login", form("admin", "correct horse battery"), append(fh, "Origin", "https://evil.example")...), 403)
	r := do("POST", "/login", form("admin", "correct horse battery"), fh...)
	var sess *http.Cookie
	for _, c := range r.Cookies() {
		if c.Name == sessionCookie {
			sess = c
		}
	}
	if r.Header.Get("Location") != "/" || sess == nil || !sess.Secure || !sess.HttpOnly || sess.SameSite != http.SameSiteStrictMode {
		t.Fatalf("good login: %d %q cookie=%+v", r.StatusCode, r.Header.Get("Location"), sess)
	}
	cookie := []string{"Cookie", sessionCookie + "=" + sess.Value}
	expect("dashboard with session", do("GET", "/", "", cookie...), 200)
	json := append([]string{"Content-Type", "application/json"}, cookie...)
	expect("session action", do("POST", act, wake, json...), 200)
	expect("session action, foreign Origin", do("POST", act, wake, append(json, "Origin", "https://evil.example")...), 403)
	expect("session action, text/plain (CSRF form)", do("POST", act, wake, append(cookie, "Content-Type", "text/plain")...), 415)
	// Behind `tailscale serve`: Host may be rewritten to 127.0.0.1, with the public name in X-Forwarded-Host.
	ts := "hub.example-tailnet.ts.net"
	expect("session action via tailscale serve", do("POST", act, wake, append(json, "Origin", "https://"+ts, "X-Forwarded-Host", ts)...), 200)

	// The live dashboard socket: works with the session (also behind serve), refuses a foreign Origin.
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/ui"
	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Cookie": {sessionCookie + "=" + sess.Value}, "Origin": {"https://" + ts}, "X-Forwarded-Host": {ts}}})
	if err != nil {
		t.Fatalf("ws/ui with session via serve: %v", err)
	}
	if _, msg, err := c.Read(ctx); err != nil || !strings.Contains(string(msg), `"type":"snapshot"`) {
		t.Errorf("ws/ui first message: %v %.80s", err, msg)
	}
	c.CloseNow()
	if _, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Cookie": {sessionCookie + "=" + sess.Value}, "Origin": {"https://evil.example"}}}); err == nil {
		t.Error("ws/ui from a foreign Origin should be refused")
	}

	// Logout kills the session server-side, not just the cookie.
	do("POST", "/logout", "", cookie...)
	expect("old session after logout", do("GET", "/api/machines", "", cookie...), 401)

	// Brute force: after 5 failures a minute (one above), further tries get 429, even the right password.
	for range maxFailures - 1 {
		do("POST", "/login", form("admin", "guess"), fh...)
	}
	expect("6th try", do("POST", "/login", form("admin", "correct horse battery"), fh...), 429)
}
