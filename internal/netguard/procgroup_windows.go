//go:build windows

package netguard

import (
	"os/exec"
	"time"
)

// ConfigureSubprocess bounds Wait() via WaitDelay on Windows so grandchildren holding pipes open
// cannot hang cmd.Wait() indefinitely.
func ConfigureSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 3 * time.Second
	}
}

// AskToStop changes nothing on Windows, which has no such request: a cancelled child is killed.
func AskToStop(*exec.Cmd) {}
