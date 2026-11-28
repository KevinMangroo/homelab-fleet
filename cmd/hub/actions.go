package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// cmdTimeout is how long an HTTP request waits for the agent. Agents cap scripts at 5 minutes.
const cmdTimeout = 5*time.Minute + 15*time.Second

// Actions the hub forwards to the agent. The agent checks them again against its own allowlist.
var agentActions = map[string]bool{"sleep": true, "restart": true, "shutdown": true, "script": true, "kill": true, "gamemode": true}

type result struct {
	OK     bool   `json:"ok"`
	Output string `json:"output"`
}

type actionReq struct {
	Action string          `json:"action"`
	Args   json.RawMessage `json:"args,omitempty"`
}

// action handles POST /api/machines/{name}/actions {"action": "...", "args": {...}}.
// It returns once the agent has replied (or the wake packet is sent).
func (h *hub) action(w http.ResponseWriter, r *http.Request, c caller) {
	// CSRF defence in depth, on top of the SameSite=Strict session cookie: a JSON content type forces a
	// CORS preflight, which this hub never approves, and a foreign Origin is refused.
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		reply(w, http.StatusUnsupportedMediaType, result{Output: "Content-Type must be application/json"})
		return
	}
	if !sameOrigin(r) {
		reply(w, http.StatusForbidden, result{Output: "cross-origin request refused"})
		return
	}

	name := r.PathValue("name")
	var req actionReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		reply(w, http.StatusBadRequest, result{Output: "bad JSON: " + err.Error()})
		return
	}
	if !c.may(req.Action) {
		log.Printf("%s tried %q on %s: not allowed", c.name, req.Action, name)
		reply(w, http.StatusForbidden, result{Output: fmt.Sprintf("%s may not %q", c.name, req.Action)})
		return
	}
	h.mu.Lock()
	_, known := h.machines[name]
	h.mu.Unlock()
	if !known {
		reply(w, http.StatusNotFound, result{Output: "unknown machine " + name})
		return
	}

	var res result
	switch {
	case req.Action == "wake":
		res = h.wake(name)
	case agentActions[req.Action]:
		res = h.command(r.Context(), name, req)
		if res.OK && (req.Action == "sleep" || req.Action == "shutdown" || req.Action == "restart") {
			h.expectDown(name)
		}
	default:
		reply(w, http.StatusBadRequest, result{Output: fmt.Sprintf("unknown action %q", req.Action)})
		return
	}

	line, _ := json.Marshal(map[string]any{"ts": time.Now().Format(time.RFC3339), "by": c.name, "from": clientAddr(r),
		"machine": name, "action": req.Action, "args": req.Args, "ok": res.OK, "output": truncate(res.Output, 500)})
	h.audit.Print(string(line)) // log.Logger is safe for concurrent use
	h.mu.Lock()
	// ponytail: the in-memory list starts empty after a restart; audit.log on disk keeps everything.
	h.recent = append(h.recent, line)
	if len(h.recent) > auditKeep {
		h.recent = h.recent[len(h.recent)-auditKeep:]
	}
	h.mu.Unlock()
	reply(w, http.StatusOK, res)
}

// apiMachine is what the assistant and the iPhone get: status plus the latest stats exactly as the agent sent them.
type apiMachine struct {
	Name     string          `json:"name"`
	Online   bool            `json:"online"`
	LastSeen int64           `json:"last_seen"`
	WOL      bool            `json:"wol"`
	Hello    json.RawMessage `json:"hello,omitempty"`
	Stats    json.RawMessage `json:"stats,omitempty"`
}

func (m *machine) api() apiMachine { // call with h.mu held
	a := apiMachine{Name: m.Name, Online: m.Online, LastSeen: m.LastSeen, WOL: m.WOL, Hello: m.Hello}
	if n := len(m.History); n > 0 {
		a.Stats = m.History[n-1]
	}
	return a
}

// GET /api/machines: every token, even read-only ones.
func (h *hub) listMachines(w http.ResponseWriter, r *http.Request, c caller) {
	h.mu.Lock()
	out := make([]apiMachine, 0, len(h.machines))
	for _, m := range h.machines {
		out = append(out, m.api())
	}
	h.mu.Unlock()
	slices.SortFunc(out, func(a, b apiMachine) int { return strings.Compare(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, out)
}

// GET /api/machines/{name}
func (h *hub) getMachine(w http.ResponseWriter, r *http.Request, c caller) {
	h.mu.Lock()
	m, ok := h.machines[r.PathValue("name")]
	var a apiMachine
	if ok {
		a = m.api()
	}
	h.mu.Unlock()
	if !ok {
		reply(w, http.StatusNotFound, result{Output: "unknown machine " + r.PathValue("name")})
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// GET /api/audit: newest first. Only for callers with full control (the dashboard, the assistant), because
// entries include script output.
func (h *hub) auditList(w http.ResponseWriter, r *http.Request, c caller) {
	if !c.may("*") {
		reply(w, http.StatusForbidden, result{Output: c.name + " may not read the audit log"})
		return
	}
	h.mu.Lock()
	out := slices.Clone(h.recent)
	h.mu.Unlock()
	slices.Reverse(out)
	if out == nil {
		out = []json.RawMessage{}
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// expectDown drops the agent's connection shortly after it accepted a power action.
// A sleeping PC never closes its socket, so otherwise it would still look online until the 75s silence
// timeout, and the dashboard would show no Wake button. 3s gives the agent time to act (sleep starts after 1s).
// For restart/shutdown the agent may reconnect before Windows actually stops; the OS then closes that
// socket when it goes down, so it still shows offline right away.
func (h *hub) expectDown(name string) {
	h.mu.Lock()
	c := h.machines[name].conn
	h.mu.Unlock()
	time.AfterFunc(3*time.Second, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if m := h.machines[name]; c != nil && m.conn == c { // not if the agent already reconnected
			c.CloseNow()
		}
	})
}

func reply(w http.ResponseWriter, code int, res result) { writeJSON(w, code, res) }

// command sends an action to a connected agent and waits for its result.
func (h *hub) command(ctx context.Context, name string, req actionReq) result {
	h.mu.Lock()
	c := h.machines[name].conn
	h.nextID++
	id := strconv.FormatUint(h.nextID, 10)
	key := name + "/" + id
	ch := make(chan result, 1)
	if c != nil {
		h.pending[key] = ch
	}
	h.mu.Unlock()
	if c == nil {
		return result{Output: name + " is offline"}
	}
	defer func() { h.mu.Lock(); delete(h.pending, key); h.mu.Unlock() }()

	msg, err := json.Marshal(map[string]any{"type": "cmd", "id": id, "action": req.Action, "args": req.Args})
	if err != nil {
		return result{Output: err.Error()}
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = c.Write(wctx, websocket.MessageText, msg)
	cancel()
	if err != nil {
		return result{Output: "could not reach the agent: " + err.Error()}
	}
	select {
	case res := <-ch:
		return res
	case <-time.After(cmdTimeout):
		return result{Output: "no reply from the agent"}
	case <-ctx.Done():
		return result{Output: "request cancelled before the agent replied"}
	}
}

func magicPacket(mac net.HardwareAddr) []byte {
	p := bytes.Repeat([]byte{0xff}, 6)
	for range 16 {
		p = append(p, mac...)
	}
	return p
}

// wake sends the magic packet from the hub itself: a sleeping machine has no agent to ask.
// The target is a directed broadcast (a.b.c.255, never 255.255.255.255, which can leave through a
// Tailscale/Hyper-V adapter), or for Wi-Fi the machine's own IP. Routers often don't pass broadcasts
// to sleeping Wi-Fi clients. Unicast needs a static ARP entry on the hub, because the sleeping card
// won't answer ARP.
func (h *hub) wake(name string) result {
	t, ok := h.cfg.WOL[name]
	if !ok {
		return result{Output: fmt.Sprintf(`no "wol" entry for %s in hub.json`, name)}
	}
	mac, _ := net.ParseMAC(t.MAC) // validated at startup
	conn, err := net.Dial("udp4", net.JoinHostPort(t.Broadcast, "9"))
	if err != nil {
		return result{Output: err.Error()}
	}
	defer conn.Close()
	pkt := magicPacket(mac)
	for range 3 { // UDP can drop packets; sending duplicates does no harm
		if _, err := conn.Write(pkt); err != nil {
			return result{Output: err.Error()}
		}
	}
	return result{OK: true, Output: fmt.Sprintf("magic packet sent to %s via %s; give it ~30s to boot", t.MAC, t.Broadcast)}
}

// hostGuard blocks DNS rebinding. A malicious site can point its own domain at the hub's IP, but the
// browser then sends that domain in the Host header. Only IPs, localhost, single-label names (MagicDNS
// short names like "server") and *.ts.net names are let through.
func hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowedHost(r.Host) {
			log.Printf("refused request with Host %q from %s", r.Host, r.RemoteAddr)
			http.Error(w, "unexpected Host header", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func allowedHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	return host != "" && (net.ParseIP(host) != nil || host == "localhost" ||
		!strings.Contains(host, ".") || strings.HasSuffix(host, ".ts.net"))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
