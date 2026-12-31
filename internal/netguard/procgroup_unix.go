//go:build !windows

package netguard

import (
	"os/exec"
	"syscall"
	"time"
)

// ConfigureSubprocess puts cmd in its own process group so cancelling the context kills the entire
// process tree (preventing orphaned browser/plugin grandchildren) and bounds Wait() via WaitDelay.
func ConfigureSubprocess(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return nil
		}
		return err
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 3 * time.Second
	}
}

// stopTime is how long AskToStop gives a child to end by itself.
var stopTime = 3 * time.Second

// AskToStop ends a cancelled cmd in two steps: its process group gets SIGTERM, and what is left of
// the group after stopTime is killed. A child can keep a process outside its group, as some fetch
// drivers keep their browser. No signal to the group reaches that one, and the child has this time
// to end it. AskToStop is called after ConfigureSubprocess.
func AskToStop(cmd *exec.Cmd) {
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		group := -cmd.Process.Pid
		if syscall.Kill(group, syscall.SIGTERM) != nil {
			return kill()
		}
		for late := time.Now().Add(stopTime); time.Now().Before(late); time.Sleep(10 * time.Millisecond) {
			if syscall.Kill(group, 0) != nil {
				return nil // nobody is left in the group
			}
		}
		return kill()
	}
}
