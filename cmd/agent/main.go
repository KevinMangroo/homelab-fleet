// Command agent samples this machine's stats, pushes them to the hub over a WebSocket, and carries out
// the allowlisted commands the hub sends back.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"runtime"
	"slices"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/KevinMangroo/homelab-fleet/internal/logfile"
)

const (
	version     = "0.2.0"
	sampleEvery = 5 * time.Second
	heartbeat   = 30 * time.Second // max gap between sends; the hub marks offline after 75s of silence
)

type config struct {
	Hub      string            `json:"hub"`     // e.g. ws://server:8080/ws/agent (Tailscale encrypts the link)
	Token    string            `json:"token"`   // from `hub -gen-token`
	Power    bool              `json:"power"`   // allow sleep/restart/shutdown
	Kill     bool              `json:"kill"`    // allow killing a listed process (pid+name+start time must match)
	Scripts  map[string]script `json:"scripts"` // the only programs the hub can make this agent run, picked by name
	GameMode *gameModeConfig   `json:"game_mode"`
	LHMURL   string            `json:"lhm_url"` // Windows CPU temps: "http://127.0.0.1:8085/data.json" (LibreHardwareMonitor)
}

type script struct {
	Cmd      string   `json:"cmd"`
	Args     []string `json:"args"`
	TimeoutS int      `json:"timeout_s"` // default 60, capped at 300
	Detach   bool     `json:"detach"`    // start it and return; for launching apps
}

type gameModeConfig struct {
	Games []string `json:"games"` // exe names that switch game mode on automatically; empty = manual only
	On    []string `json:"on"`    // script names to run when game mode turns on
	Off   []string `json:"off"`   // ...and when it turns off
}

type hello struct {
	Type    string   `json:"type"`
	OS      string   `json:"os"`
	Arch    string   `json:"arch"`
	Host    string   `json:"host"`
	Version string   `json:"version"`
	Caps    []string `json:"caps"`    // what the dashboard may offer: power, kill, gamemode
	Scripts []string `json:"scripts"` // allowlisted script names, for the dashboard's buttons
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
	if cfg.Hub == "" || cfg.Token == "" {
		return cfg, fmt.Errorf(`%s: needs "hub" and "token"`, path)
	}
	for name, s := range cfg.Scripts {
		if s.Cmd == "" {
			return cfg, fmt.Errorf("%s: script %q has no cmd", path, name)
		}
	}
	if g := cfg.GameMode; g != nil {
		for _, n := range slices.Concat(g.On, g.Off) {
			if _, ok := cfg.Scripts[n]; !ok {
				return cfg, fmt.Errorf("%s: game_mode refers to script %q, which isn't in \"scripts\"", path, n)
			}
		}
	}
	return cfg, nil
}

func main() {
	path := flag.String("config", "agent.json", "config file")
	logPath := flag.String("log", "", "log to this file (10 MB cap, one .1 backup) instead of stderr")
	dump := flag.Bool("dump", false, "print hello + one stats snapshot as JSON, then exit (no hub needed)")
	flag.Parse()
	if *logPath != "" {
		lf, err := logfile.Open(*logPath, 10<<20)
		if err != nil {
			log.Fatal(err)
		}
		log.SetOutput(lf)
	}
	cfg, err := loadConfig(*path)
	if err != nil && !*dump {
		log.Fatal(err)
	}
	if *dump {
		dumpOnce(cfg)
		return
	}

	// Stay out of the way of games and builds: one OS thread, below-normal priority.
	runtime.GOMAXPROCS(1)
	lowerPriority()

	a := &agent{cfg: cfg}
	var games []string
	if cfg.GameMode != nil {
		games = cfg.GameMode.Games
	}
	s := newSampler(games, cfg.LHMURL)
	backoff := time.Second
	for {
		start := time.Now()
		err := run(a, s)
		if time.Since(start) > time.Minute {
			backoff = time.Second // it was a healthy connection, so retry fast
		}
		wait := backoff + rand.N(backoff/2+1) // jitter so agents don't reconnect in lockstep after a hub restart
		log.Printf("disconnected: %v; retrying in %s", err, wait.Round(time.Second))
		time.Sleep(wait)
		backoff = min(backoff*2, time.Minute)
	}
}

// dumpOnce prints what the agent would send. It takes two samples 2s apart, so CPU % and net rates are real.
func dumpOnce(cfg config) {
	a := &agent{cfg: cfg}
	s := newSampler(nil, cfg.LHMURL)
	s.sample(false) // baseline: CPU, net and process CPU times
	time.Sleep(2 * time.Second)
	prev := s.slowAt
	st, _ := s.sample(false)
	s.topProcs(prev, time.Now()) // the scan isn't due yet in normal pacing; run it over the real 2s
	st.Procs = s.procs
	out, _ := json.MarshalIndent(map[string]any{"hello": a.hello(), "stats": st}, "", "  ")
	fmt.Println(string(out))
}

func (a *agent) hello() hello {
	host, _ := os.Hostname()
	h := hello{Type: "hello", OS: runtime.GOOS, Arch: runtime.GOARCH, Host: host, Version: version,
		Caps: []string{}, Scripts: slices.Sorted(maps.Keys(a.cfg.Scripts))}
	if a.cfg.Power {
		h.Caps = append(h.Caps, "power")
	}
	if a.cfg.Kill {
		h.Caps = append(h.Caps, "kill")
	}
	if a.cfg.GameMode != nil {
		h.Caps = append(h.Caps, "gamemode")
	}
	return h
}

func run(a *agent, s *sampler) error {
	dialCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	c, _, err := websocket.Dial(dialCtx, a.cfg.Hub, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + a.cfg.Token}},
	})
	cancel()
	if err != nil {
		return err
	}
	defer c.CloseNow()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { // commands from the hub; each runs in its own goroutine so a slow script blocks nothing
		defer stop() // read failed = hub gone: end the send loop too
		for {
			var cmd command
			if err := wsjson.Read(ctx, c, &cmd); err != nil {
				return
			}
			if cmd.Type == "cmd" {
				log.Printf("command %s %s", cmd.Action, cmd.Args)
				go func() { _ = send(ctx, c, a.handle(cmd)) }()
			}
		}
	}()

	if err := send(ctx, c, a.hello()); err != nil {
		return err
	}
	log.Printf("connected to %s", a.cfg.Hub)

	var last *stats // last *sent* snapshot; comparing against it means slow drift still triggers a send
	var lastSent time.Time
	t := time.NewTicker(sampleEvery)
	defer t.Stop()
	for {
		st, scanned := s.sample(a.gaming())
		if scanned && a.cfg.GameMode != nil {
			a.scanned(s.game)
		}
		st.GameMode = a.gameModeStat()
		if last == nil || changed(last, st) || time.Since(lastSent) >= heartbeat-sampleEvery/2 {
			if err := send(ctx, c, st); err != nil {
				return err
			}
			last, lastSent = st, time.Now()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func send(ctx context.Context, c *websocket.Conn, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return wsjson.Write(ctx, c, v) // coder/websocket allows concurrent writers
}
