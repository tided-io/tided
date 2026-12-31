//go:build windows

package fetch

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// handPipes gives Chrome its ends of the two pipes. Windows hands a process no descriptors by
// number, so Chrome inherits two handles and is told which they are.
func handPipes(cmd *exec.Cmd, reads, writes *os.File) error {
	in, out := syscall.Handle(reads.Fd()), syscall.Handle(writes.Fd())
	for _, h := range []syscall.Handle{in, out} {
		if err := syscall.SetHandleInformation(h, syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
			return err
		}
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.AdditionalInheritedHandles = append(cmd.SysProcAttr.AdditionalInheritedHandles, in, out)
	cmd.Args = append(cmd.Args, fmt.Sprintf("--remote-debugging-io-pipes=%d,%d", in, out))
	return nil
}
