package main

import (
	"fmt"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// noWindow stops console programs we start (nvidia-smi every 10s, scripts, shutdown) from flashing a
// console window. The agent is built as a GUI-subsystem exe so it has no console of its own, and without
// this flag each child would get a new visible one, mid-game. GUI apps (detached scripts) are unaffected.
func noWindow(c *exec.Cmd) *exec.Cmd {
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return c
}

// BELOW_NORMAL rather than IDLE: a game that pegs every core would starve an IDLE agent,
// its heartbeats would stop, and the dashboard would wrongly show the PC as offline.
func lowerPriority() {
	_ = windows.SetPriorityClass(windows.CurrentProcess(), windows.BELOW_NORMAL_PRIORITY_CLASS)
}

// power returns a function that performs the action. The caller runs it after replying to the hub.
func power(action string) (func() error, error) {
	switch action {
	case "restart":
		return noWindow(exec.Command("shutdown", "/r", "/t", "5")).Run, nil
	case "shutdown":
		return noWindow(exec.Command("shutdown", "/s", "/t", "5")).Run, nil
	case "sleep":
		return func() error {
			if err := enableShutdownPrivilege(); err != nil {
				return err
			}
			// SetSuspendState(hibernate=false, force=false, disableWakeEvents=false): sleep (not hibernate),
			// and leave wake events on so Wake-on-LAN still works.
			if r, _, err := windows.NewLazySystemDLL("powrprof.dll").NewProc("SetSuspendState").Call(0, 0, 0); r == 0 {
				return err
			}
			return nil
		}, nil
	}
	return nil, fmt.Errorf("unknown power action %q", action)
}

// enableShutdownPrivilege turns on SeShutdownPrivilege, which SetSuspendState requires.
// Users hold it, but it starts out disabled.
func enableShutdownPrivilege() error {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer tok.Close()
	name, _ := windows.UTF16PtrFromString("SeShutdownPrivilege")
	var luid windows.LUID
	if err := windows.LookupPrivilegeValue(nil, name, &luid); err != nil {
		return err
	}
	tp := windows.Tokenprivileges{PrivilegeCount: 1}
	tp.Privileges[0] = windows.LUIDAndAttributes{Luid: luid, Attributes: windows.SE_PRIVILEGE_ENABLED}
	return windows.AdjustTokenPrivileges(tok, false, &tp, 0, nil, nil)
}
