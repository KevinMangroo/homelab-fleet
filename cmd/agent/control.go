package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// Everything the hub can make this agent do is in this file. The hub sends an action name plus small
// arguments: a script *name*, a pid to kill, on/off. It never sends a command line.

type command struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Action string          `json:"action"`
	Args   json.RawMessage `json:"args"`
}

type result struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Output string `json:"output,omitempty"`
}

type agent struct {
	cfg  config
	mu   sync.Mutex
	gm   gameState
	game string // game exe seen by the last process scan, "" if none
}

func (a *agent) handle(cmd command) result {
	out, err := a.exec(cmd)
	if err != nil {
		out = strings.TrimSpace(out + "\n" + err.Error())
	}
	return result{Type: "result", ID: cmd.ID, OK: err == nil, Output: truncate(out, 4000)}
}

func (a *agent) exec(cmd command) (string, error) {
	switch cmd.Action {
	case "sleep", "restart", "shutdown":
		if !a.cfg.Power {
			return "", errors.New(`power actions are disabled in agent.json ("power": true)`)
		}
		run, err := power(cmd.Action)
		if err != nil {
			return "", err
		}
		// ponytail: run after replying, so the result reaches the hub before the machine goes down.
		// The catch: a failure after that point only shows up in the agent's log.
		go func() {
			time.Sleep(time.Second)
			if err := run(); err != nil {
				log.Printf("%s failed: %v", cmd.Action, err)
			}
		}()
		return cmd.Action + " in 1s", nil

	case "script":
		var args struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(cmd.Args, &args)
		s, ok := a.cfg.Scripts[args.Name]
		if !ok {
			return "", fmt.Errorf("script %q is not in this agent's allowlist", args.Name)
		}
		return runScript(s)

	case "kill":
		if !a.cfg.Kill {
			return "", errors.New(`kill is disabled in agent.json ("kill": true)`)
		}
		var args killArgs
		if err := json.Unmarshal(cmd.Args, &args); err != nil {
			return "", fmt.Errorf("bad kill args: %w", err)
		}
		return kill(args)

	case "gamemode":
		if a.cfg.GameMode == nil {
			return "", errors.New(`game mode is not configured in agent.json ("game_mode")`)
		}
		var args struct {
			On bool `json:"on"`
		}
		_ = json.Unmarshal(cmd.Args, &args)
		if changed, on := a.flipGame(func(g *gameState, game string) { g.setManual(args.On, game) }); changed {
			return a.runGameScripts(on)
		}
		return "game mode already " + onOff(args.On), nil
	}
	return "", fmt.Errorf("unknown action %q", cmd.Action)
}

func runScript(s script) (string, error) {
	if s.Detach { // e.g. starting an app back up: don't wait for it, and don't kill it at the timeout
		c := noWindow(exec.Command(s.Cmd, s.Args...))
		if err := c.Start(); err != nil {
			return "", err
		}
		go c.Wait() // reap it when it exits
		return "started (detached)", nil
	}
	timeout := min(time.Duration(cmp.Or(s.TimeoutS, 60))*time.Second, 5*time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := noWindow(exec.CommandContext(ctx, s.Cmd, s.Args...))
	c.WaitDelay = 5 * time.Second // grandchildren holding the output pipe can't hang us past the timeout
	out, err := c.CombinedOutput()
	if ctx.Err() != nil {
		err = fmt.Errorf("timed out after %s", timeout)
	}
	return string(out), err
}

// --- kill ---

type killArgs struct {
	PID   int32  `json:"pid"`
	Name  string `json:"name"`
	Start int64  `json:"start"` // process create time (ms since epoch), as it appeared in the stats
}

// Killing any of these would crash the machine, log you out, or cut off the agent/Tailscale.
var protectedProcs = map[string]bool{
	"system": true, "registry": true, "smss.exe": true, "csrss.exe": true, "wininit.exe": true,
	"winlogon.exe": true, "services.exe": true, "lsass.exe": true, "svchost.exe": true, "dwm.exe": true,
	"launchd": true, "kernel_task": true, "windowserver": true, "loginwindow": true,
	"systemd": true, "init": true, "sshd": true,
	"tailscaled": true, "tailscaled.exe": true, "tailscale-ipn.exe": true,
}

// checkKill decides whether the process the dashboard listed is still the one now running at that pid.
func checkKill(req killArgs, name string, start int64) error {
	switch {
	case req.PID <= 4 || int(req.PID) == os.Getpid():
		return errors.New("refusing to kill a system process or the agent itself")
	case !strings.EqualFold(name, req.Name):
		return fmt.Errorf("pid %d is now %q, not %q (the process exited and its pid was reused)", req.PID, name, req.Name)
	case start != req.Start:
		return fmt.Errorf("pid %d was restarted since it was listed; wait for the next refresh and try again", req.PID)
	case protectedProcs[strings.ToLower(name)]:
		return fmt.Errorf("%s is protected", name)
	}
	return nil
}

func kill(req killArgs) (string, error) {
	p, err := process.NewProcess(req.PID)
	if err != nil {
		return "", fmt.Errorf("pid %d is not running", req.PID)
	}
	name, err := p.Name()
	if err != nil {
		return "", err
	}
	start, err := p.CreateTime()
	if err != nil {
		return "", err
	}
	if err := checkKill(req, name, start); err != nil {
		return "", err
	}
	if err := p.Kill(); err != nil {
		return "", err
	}
	return fmt.Sprintf("killed %s (pid %d)", name, req.PID), nil
}

// --- game mode ---

type gameState struct {
	On     bool   `json:"on"`
	By     string `json:"by,omitempty"` // "manual", or the game exe that switched it on
	snooze bool   // turned off by hand while a game was running: don't turn it back on until that game exits
}

func (g *gameState) setManual(on bool, runningGame string) {
	g.On, g.By = on, "manual"
	if !on {
		g.By, g.snooze = "", runningGame != ""
	}
}

// scan updates the state from a process scan. game is the running game exe, or "".
// Auto turns on only when the agent has a games list. Auto-off only undoes auto-on, never a manual on.
func (g *gameState) scan(game string, auto bool) {
	switch {
	case game == "":
		g.snooze = false
		if g.On && g.By != "manual" {
			g.On, g.By = false, ""
		}
	case auto && !g.On && !g.snooze:
		g.On, g.By = true, game
	}
}

// flipGame applies f under the lock and reports whether game mode changed.
func (a *agent) flipGame(f func(g *gameState, game string)) (changed, on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	was := a.gm.On
	f(&a.gm, a.game)
	switch {
	case a.gm.On && !was:
		log.Printf("game mode on (%s)", a.gm.By)
	case !a.gm.On && was:
		log.Print("game mode off")
	}
	return a.gm.On != was, a.gm.On
}

// scanned gets the result of each process scan from the sampling loop.
func (a *agent) scanned(game string) {
	a.mu.Lock()
	a.game = game
	a.mu.Unlock()
	if changed, on := a.flipGame(func(g *gameState, game string) { g.scan(game, len(a.cfg.GameMode.Games) > 0) }); changed {
		go func() { // scripts can be slow; never block the sampling loop (heartbeats) on them
			if out, err := a.runGameScripts(on); err != nil {
				log.Printf("game mode scripts: %v\n%s", err, out)
			}
		}()
	}
}

func (a *agent) runGameScripts(on bool) (string, error) {
	names := a.cfg.GameMode.Off
	if on {
		names = a.cfg.GameMode.On
	}
	lines := []string{"game mode " + onOff(on)}
	var firstErr error
	for _, n := range names {
		out, err := runScript(a.cfg.Scripts[n]) // names were checked against the allowlist at startup
		line := n + ": " + strings.TrimSpace(out)
		if err != nil {
			line += " (" + err.Error() + ")"
			firstErr = cmp.Or(firstErr, err)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), firstErr
}

func (a *agent) gameModeStat() *gameState {
	if a.cfg.GameMode == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	g := a.gm
	return &g
}

func (a *agent) gaming() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gm.On
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:] // keep the end: that's where errors usually are
}
