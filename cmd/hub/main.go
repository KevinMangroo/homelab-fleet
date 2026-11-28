// Command hub accepts agent WebSocket connections, keeps recent stats in memory, serves the live dashboard,
// and relays allowlisted actions to agents (plus Wake-on-LAN, which it sends itself).
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/bcrypt"

	"github.com/KevinMangroo/homelab-fleet/internal/logfile"
)

const (
	historyLen = 720 // snapshots kept per machine: at least 6h at one per 30s, ~1h when busy
	uiHistory  = 60  // snapshots sent to a newly opened dashboard (for the sparkline)
)

// agentSilence: agents send at least every 30s, so this much silence means offline (a var so tests can shorten it).
var agentSilence = 75 * time.Second

//go:embed web/index.html
var indexHTML []byte

type config struct {
	Listen    string               `json:"listen"`     // "127.0.0.1:8080", published via `tailscale serve` (HTTPS)
	Devices   map[string]string    `json:"devices"`    // device name → hex SHA-256 of its token
	WOL       map[string]wolTarget `json:"wol"`        // device name → how to wake it
	AuditLog  string               `json:"audit_log"`  // default "audit.log"
	Admin     *adminConfig         `json:"admin"`      // dashboard login (required)
	APITokens map[string]apiToken  `json:"api_tokens"` // name → token for an assistant, iPhone, ...
}

type wolTarget struct {
	MAC       string `json:"mac"`       // the NIC's MAC, "<MAIN_PC_MAC>" (ipconfig /all → Physical Address)
	Broadcast string `json:"broadcast"` // LAN broadcast (a.b.c.255), or the target's own IP for Wi-Fi (needs a static ARP entry)
}

// ponytail: history lives in memory and is lost on restart. Use SQLite in Phase 3 if that matters.
type machine struct {
	Name     string            `json:"name"`
	Online   bool              `json:"online"`
	LastSeen int64             `json:"last_seen"`
	WOL      bool              `json:"wol"` // the hub can wake it
	Hello    json.RawMessage   `json:"hello,omitempty"`
	History  []json.RawMessage `json:"history"` // the agents' stats JSON, stored as received
	conn     *websocket.Conn
}

type hub struct {
	cfg      config
	mu       sync.Mutex
	machines map[string]*machine
	uis      map[chan []byte]struct{}
	pending  map[string]chan result // "machine/cmd id" → waiting HTTP request
	nextID   uint64
	audit    *log.Logger
	recent   []json.RawMessage    // last auditKeep audit entries, for the dashboard
	sessions map[string]time.Time // session id → expiry
	failures []time.Time          // failed logins in the last minute
}

const auditKeep = 50

func newHub(cfg config, audit *log.Logger) *hub {
	h := &hub{cfg: cfg, machines: map[string]*machine{}, uis: map[chan []byte]struct{}{},
		pending: map[string]chan result{}, sessions: map[string]time.Time{}, audit: audit}
	for name := range cfg.Devices {
		_, wol := cfg.WOL[name]
		h.machines[name] = &machine{Name: name, WOL: wol} // known devices appear as "never connected" from the start
	}
	return h
}

func (h *hub) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", h.loginPage)
	mux.HandleFunc("POST /login", h.login)
	mux.HandleFunc("POST /logout", h.logout)
	mux.HandleFunc("GET /{$}", h.index)        // redirects to /login without a session
	mux.HandleFunc("GET /ws/agent", h.agentWS) // device tokens
	mux.HandleFunc("GET /ws/ui", h.uiWS)       // session only
	mux.HandleFunc("GET /api/machines", h.needAuth(h.listMachines))
	mux.HandleFunc("GET /api/machines/{name}", h.needAuth(h.getMachine))
	mux.HandleFunc("POST /api/machines/{name}/actions", h.needAuth(h.action))
	mux.HandleFunc("GET /api/audit", h.needAuth(h.auditList))
	return hostGuard(mux)
}

func main() {
	path := flag.String("config", "hub.json", "config file")
	gen := flag.Bool("gen-token", false, "print a new device/API token and its hash, then exit")
	hashPw := flag.Bool("hash-password", false, "prompt for the dashboard password, print its bcrypt hash, then exit")
	logPath := flag.String("log", "", "log to this file (10 MB cap, one .1 backup) instead of stderr")
	flag.Parse()

	if *logPath != "" {
		lf, err := logfile.Open(*logPath, 10<<20)
		if err != nil {
			log.Fatal(err)
		}
		log.SetOutput(lf)
	}
	if *hashPw {
		hashPassword()
		return
	}
	if *gen {
		b := make([]byte, 32)
		rand.Read(b)
		tok := hex.EncodeToString(b)
		fmt.Printf("token (agent.json): %s\nhash  (hub.json):   %s\n", tok, hashToken(tok))
		return
	}

	cfg, err := loadConfig(*path)
	if err != nil {
		log.Fatal(err)
	}
	f, err := os.OpenFile(cmp.Or(cfg.AuditLog, "audit.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatal(err)
	}

	h := newHub(cfg, log.New(io.MultiWriter(f, log.Writer()), "audit ", 0))
	if host, _, _ := net.SplitHostPort(cfg.Listen); net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		log.Printf("warning: listening on %s. The login cookie needs HTTPS: listen on 127.0.0.1 and use `tailscale serve`", cfg.Listen)
	}
	log.Printf("hub listening on %s (%d devices, %d wakeable, %d API tokens)", cfg.Listen, len(cfg.Devices), len(cfg.WOL), len(cfg.APITokens))
	log.Fatal(http.ListenAndServe(cfg.Listen, h.routes()))
}

func loadConfig(path string) (config, error) {
	var cfg config
	b, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	if cfg.Listen == "" || len(cfg.Devices) == 0 {
		return cfg, fmt.Errorf(`%s: needs "listen" and at least one entry in "devices"`, path)
	}
	if cfg.Admin == nil || cfg.Admin.User == "" {
		return cfg, fmt.Errorf(`%s: needs "admin": {"user": ..., "password_hash": ...} (run hub -hash-password)`, path)
	}
	if _, err := bcrypt.Cost([]byte(cfg.Admin.PasswordHash)); err != nil {
		return cfg, fmt.Errorf("%s: admin.password_hash isn't a bcrypt hash (run hub -hash-password): %v", path, err)
	}
	for name, t := range cfg.APITokens {
		if b, err := hex.DecodeString(t.Hash); err != nil || len(b) != sha256.Size {
			return cfg, fmt.Errorf("%s: api_tokens %q: hash must be the 64-hex hash from hub -gen-token", path, name)
		}
		for _, a := range t.Actions {
			if a != "*" && a != "wake" && !agentActions[a] {
				return cfg, fmt.Errorf("%s: api_tokens %q: unknown action %q", path, name, a)
			}
		}
	}
	for name, t := range cfg.WOL {
		if _, ok := cfg.Devices[name]; !ok {
			return cfg, fmt.Errorf("%s: wol entry %q has no matching device", path, name)
		}
		if mac, err := net.ParseMAC(t.MAC); err != nil || len(mac) != 6 {
			return cfg, fmt.Errorf("%s: wol %q: bad mac %q", path, name, t.MAC)
		}
		if ip := net.ParseIP(t.Broadcast); ip == nil || ip.To4() == nil {
			return cfg, fmt.Errorf("%s: wol %q: broadcast must be an IPv4 address: the LAN broadcast (a.b.c.255) or the machine's own IP", path, name)
		}
	}
	return cfg, nil
}

func hashToken(tok string) string {
	s := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(s[:])
}

// deviceFor maps a bearer token to its device name, or "" if no device matches.
// The device's identity comes from the token, never from anything the agent claims.
func (c config) deviceFor(authorization string) string {
	tok, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || tok == "" {
		return ""
	}
	got := []byte(hashToken(tok))
	found := ""
	for name, want := range c.Devices {
		if subtle.ConstantTimeCompare(got, []byte(strings.ToLower(want))) == 1 {
			found = name
		}
	}
	return found
}

func (h *hub) agentWS(w http.ResponseWriter, r *http.Request) {
	name := h.cfg.deviceFor(r.Header.Get("Authorization"))
	if name == "" {
		log.Printf("rejected agent from %s: bad token", r.RemoteAddr)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()

	h.mu.Lock()
	m := h.machines[name]
	old := m.conn
	m.conn = c // the newest connection wins (the agent reconnected before the hub noticed the old one died)
	h.mu.Unlock()
	if old != nil {
		old.CloseNow()
		log.Printf("%s: new connection replaced the existing one (if this repeats, two agents share a token)", name)
	}
	log.Printf("%s connected from %s", name, r.RemoteAddr)

	for {
		ctx, cancel := context.WithTimeout(r.Context(), agentSilence)
		_, data, err := c.Read(ctx) // a timeout here closes the connection, which marks the machine offline below
		cancel()
		if err != nil {
			break
		}
		var env struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			result
		}
		if json.Unmarshal(data, &env) != nil {
			continue // not valid JSON: drop it, so it can never break the RawMessage we forward to the UI
		}

		h.mu.Lock()
		m.LastSeen = time.Now().Unix()
		switch env.Type {
		case "hello":
			m.Hello, m.Online = data, true
			h.broadcast(map[string]any{"type": "machine", "machine": m.view(0)})
		case "stats":
			m.Online = true
			m.History = append(m.History, data)
			if len(m.History) > historyLen {
				m.History = m.History[len(m.History)-historyLen:]
			}
			h.broadcast(map[string]any{"type": "stats", "name": name, "last_seen": m.LastSeen, "data": json.RawMessage(data)})
		case "result":
			// Keyed by machine as well, so one agent can't answer a command sent to another.
			if ch, ok := h.pending[name+"/"+env.ID]; ok {
				select {
				case ch <- env.result:
				default:
				}
			}
		}
		h.mu.Unlock()
	}

	h.mu.Lock()
	if m.conn == c { // not replaced by a newer connection
		m.conn, m.Online = nil, false
		h.broadcast(map[string]any{"type": "machine", "machine": m.view(0)})
		log.Printf("%s offline", name)
	}
	h.mu.Unlock()
}

// view copies the machine with only the last n history entries. Call with h.mu held.
func (m *machine) view(n int) machine {
	v := *m
	v.History = make([]json.RawMessage, 0, n)
	v.History = append(v.History, m.History[max(0, len(m.History)-n):]...)
	return v
}

// broadcast queues a message for every open dashboard. Call with h.mu held.
func (h *hub) broadcast(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("broadcast: %v", err)
		return
	}
	for ch := range h.uis {
		select {
		case ch <- b:
		default: // ponytail: a stuck browser tab misses updates rather than slowing the agents down
		}
	}
}

func (h *hub) uiWS(w http.ResponseWriter, r *http.Request) {
	if c, ok := h.caller(r); !ok || !c.session {
		http.Error(w, "log in first", http.StatusUnauthorized)
		return
	}
	// The Origin check stops other websites from opening this socket from your browser. The Strict session
	// cookie already does, but this is a second layer. publicHost covers a proxy that rewrites Host.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{publicHost(r)}})
	if err != nil {
		return
	}
	defer c.CloseNow()

	ch := make(chan []byte, 64)
	h.mu.Lock()
	snap := make([]machine, 0, len(h.machines))
	for _, m := range h.machines {
		snap = append(snap, m.view(uiHistory))
	}
	h.uis[ch] = struct{}{}
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.uis, ch); h.mu.Unlock() }()

	slices.SortFunc(snap, func(a, b machine) int { return strings.Compare(a.Name, b.Name) })
	first, err := json.Marshal(map[string]any{"type": "snapshot", "machines": snap})
	if err != nil {
		return
	}

	ctx := c.CloseRead(r.Context()) // the page never sends anything; this just notices when it closes
	for msg := first; ; {
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := c.Write(wctx, websocket.MessageText, msg)
		cancel()
		if err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case msg = <-ch:
		}
	}
}
