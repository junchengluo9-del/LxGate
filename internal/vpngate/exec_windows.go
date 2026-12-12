//go:build windows

package vpngate

import (
	"os/exec"
	"strconv"
	"time"
)

func setSysProcAttr(_ *exec.Cmd) {}

// terminate ends the engine and everything it spawned. Windows has no process
// group we can signal as a unit, so taskkill /T walks the tree and takes the
// OpenVPN process and its tunnel with it; killing the direct child alone would
// leave both behind. wait is the channel carrying this process's cmd.Wait()
// result, so exactly one goroutine reaps the engine.
func terminate(cmd *exec.Cmd, wait <-chan error, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	// Cancellation and exit can be ready at the same time, and a pid that Wait
	// already reaped may belong to another process by now.
	select {
	case <-wait:
		return
	default:
	}
	pid := strconv.Itoa(cmd.Process.Pid)
	if err := exec.Command("taskkill", "/T", "/F", "/PID", pid).Run(); err != nil {
		_ = cmd.Process.Kill()
	}
	select {
	case <-wait:
	case <-time.After(grace):
	}
}
