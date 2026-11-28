package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// A sleeping PC doesn't close its socket. It just goes quiet, and the hub must still mark it offline,
// so the dashboard shows Wake.
func TestSilentAgentGoesOfflineAndIsWakeable(t *testing.T) {
	agentSilence = 300 * time.Millisecond
	defer func() { agentSilence = 75 * time.Second }()

	cfg := config{Devices: map[string]string{"main-pc": hashToken("tok")},
		WOL: map[string]wolTarget{"main-pc": {MAC: "02:00:00:00:00:01", Broadcast: "192.0.2.255"}}}
	h := &hub{cfg: cfg, machines: map[string]*machine{"main-pc": {Name: "main-pc", WOL: true}},
		uis: map[chan []byte]struct{}{}, pending: map[string]chan result{}}
	srv := httptest.NewServer(http.HandlerFunc(h.agentWS))
	defer srv.Close()

	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"),
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"hello","os":"windows"}`)); err != nil {
		t.Fatal(err)
	}

	online := func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.machines["main-pc"].Online }
	waitFor := func(want bool, within time.Duration) {
		t.Helper()
		for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if online() == want {
				return
			}
		}
		t.Fatalf("online never became %v within %s", want, within)
	}
	waitFor(true, time.Second)
	// Now silent like a sleeping PC: no data, no FIN, and it never answers the hub's close frame.
	waitFor(false, 8*time.Second)

	h.mu.Lock()
	v, _ := json.Marshal(h.machines["main-pc"].view(0))
	h.mu.Unlock()
	if !strings.Contains(string(v), `"online":false`) || !strings.Contains(string(v), `"wol":true`) {
		t.Fatalf("dashboard view lacks online:false + wol:true: %s", v)
	}
}

// After the agent accepts "sleep", the hub must show it offline within seconds, not after the 75s timeout.
func TestSleepMarksOfflineQuickly(t *testing.T) {
	h := newHub(config{Devices: map[string]string{"main-pc": hashToken("tok")},
		APITokens: map[string]apiToken{"assistant": {Hash: hashToken("api"), Actions: []string{"*"}}}},
		log.New(io.Discard, "", 0))
	srv := httptest.NewServer(h.routes())
	defer srv.Close()

	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/agent",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	c.Write(ctx, websocket.MessageText, []byte(`{"type":"hello"}`))
	go func() { // fake agent: answer the one command, then fall asleep (silent, socket left open)
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var cmd struct{ ID string }
		json.Unmarshal(data, &cmd)
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"result","id":"`+cmd.ID+`","ok":true,"output":"sleep in 1s"}`))
	}()

	start := time.Now()
	req, _ := http.NewRequest("POST", srv.URL+"/api/machines/main-pc/actions", strings.NewReader(`{"action":"sleep"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer api")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for time.Since(start) < 6*time.Second {
		h.mu.Lock()
		on := h.machines["main-pc"].Online
		h.mu.Unlock()
		if !on {
			t.Logf("offline %.1fs after sleep", time.Since(start).Seconds())
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("still online 6s after a successful sleep")
}

func TestMagicPacket(t *testing.T) {
	mac, _ := net.ParseMAC("02:00:00:00:00:01")
	p := magicPacket(mac)
	if len(p) != 102 || !bytes.Equal(p[:6], bytes.Repeat([]byte{0xff}, 6)) ||
		!bytes.Equal(p[6:12], mac) || !bytes.Equal(p[96:], mac) {
		t.Fatalf("bad packet % x", p)
	}
}

func TestAllowedHost(t *testing.T) {
	for host, want := range map[string]bool{
		"server:8080":                true, // MagicDNS short name
		"hub.example-tailnet.ts.net": true,
		"192.0.2.10:8080":            true,
		"[2001:db8::1]:8080":         true,
		"localhost:8080":             true,
		"evil.example.com:8080":      false, // DNS rebinding
		"192.0.2.10.nip.io":          false,
		"":                           false,
	} {
		if got := allowedHost(host); got != want {
			t.Errorf("allowedHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestDeviceFor(t *testing.T) {
	cfg := config{Devices: map[string]string{
		"main-pc": hashToken("secret1"),
		"mac":     strings.ToUpper(hashToken("secret2")), // uppercase hex in the config still matches
	}}
	cases := map[string]string{
		"Bearer secret1": "main-pc",
		"Bearer secret2": "mac",
		"Bearer nope":    "",
		"secret1":        "", // missing "Bearer " prefix
		"Bearer ":        "",
		"":               "",
	}
	for hdr, want := range cases {
		if got := cfg.deviceFor(hdr); got != want {
			t.Errorf("deviceFor(%q) = %q, want %q", hdr, got, want)
		}
	}
}
