//go:build !windows

package main

import (
	"fmt"
	"os/exec"
	"runtime"
	"syscall"
)

func lowerPriority() { _ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, 10) }

func noWindow(c *exec.Cmd) *exec.Cmd { return c } // only Windows has console windows to hide

// power returns a function that performs the action. The caller runs it after replying to the hub.
// Linux needs root, or a polkit rule, for systemctl unless the agent runs in the active desktop session.
func power(action string) (func() error, error) {
	var argv []string
	switch runtime.GOOS + "/" + action {
	case "darwin/sleep":
		argv = []string{"pmset", "sleepnow"}
	case "darwin/restart": // runs as the logged-in user; no sudo needed
		argv = []string{"osascript", "-e", `tell application "System Events" to restart`}
	case "darwin/shutdown":
		argv = []string{"osascript", "-e", `tell application "System Events" to shut down`}
	case "linux/sleep":
		argv = []string{"systemctl", "suspend"}
	case "linux/restart":
		argv = []string{"systemctl", "reboot"}
	case "linux/shutdown":
		argv = []string{"systemctl", "poweroff"}
	default:
		return nil, fmt.Errorf("%s is not supported on %s", action, runtime.GOOS)
	}
	return exec.Command(argv[0], argv[1:]...).Run, nil
}
