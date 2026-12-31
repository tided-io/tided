//go:build !windows

package netguard

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAskToStop(t *testing.T) {
	was := stopTime
	stopTime = 400 * time.Millisecond
	defer func() { stopTime = was }()

	// Each script says that it is ready, and is cancelled then. It has a file to write to in $0.
	for name, c := range map[string]struct {
		script string
		waits  bool   // it is still there when the time is over
		wrote  string // what it wrote after it was asked to stop
	}{
		"a child that cleans up is given the time":     {`trap 'echo clean > "$0"; exit 0' TERM; echo ready; while :; do sleep 0.02; done`, false, "clean"},
		"a child that does not listen is killed":       {`trap '' TERM; echo ready; while :; do sleep 0.02; done`, true, ""},
		"so is a process the child left in its group":  {`(trap '' TERM; echo ready; while :; do sleep 0.02; done) & wait`, true, ""},
		"a child without a word on it ends right away": {`echo ready; while :; do sleep 0.02; done`, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			file := filepath.Join(t.TempDir(), "file")
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", c.script, file)
			ConfigureSubprocess(cmd)
			AskToStop(cmd)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
				t.Fatalf("the child said %q, %v", line, err)
			}
			asked := time.Now()
			cancel()
			if err := cmd.Wait(); err == nil {
				t.Error("a cancelled child reports success")
			}
			took := time.Since(asked)
			if waited := took >= stopTime; waited != c.waits || took > stopTime+2*time.Second {
				t.Errorf("it took %v to end", took)
			}
			// The system may need a moment to take a killed process off its list.
			for late := time.Now().Add(2 * time.Second); syscall.Kill(-cmd.Process.Pid, 0) == nil; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(late) {
					t.Fatal("a process of its group is still there")
				}
			}
			wrote, _ := os.ReadFile(file)
			if got := strings.TrimSpace(string(wrote)); got != c.wrote {
				t.Errorf("it wrote %q, want %q", got, c.wrote)
			}
		})
	}
}
