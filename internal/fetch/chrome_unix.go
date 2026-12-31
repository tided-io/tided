//go:build !windows

package fetch

import (
	"os"
	"os/exec"
)

// handPipes gives Chrome its ends of the two pipes where --remote-debugging-pipe looks for them:
// it reads descriptor 3 and writes descriptor 4.
func handPipes(cmd *exec.Cmd, reads, writes *os.File) error {
	cmd.ExtraFiles = []*os.File{reads, writes}
	return nil
}
