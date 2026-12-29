//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/store"
)

// waitingDaemon is a daemon with a page to fetch and a connected folder whose file is a pipe that
// nobody writes to. The pipe stands for a file that waits for a permission: opening it does not
// return.
type waitingDaemon struct {
	process *os.Process
	log     *sharedLog
	pipe    string
	ended   chan struct{}
}

func startWaitingDaemon(t *testing.T, args ...string) *waitingDaemon {
	t.Helper()
	root := t.TempDir()
	d := &waitingDaemon{log: &sharedLog{}, pipe: filepath.Join(t.TempDir(), "connection.json"), ended: make(chan struct{})}
	t.Setenv("TIDED_HOME", root)
	if err := syscall.Mkfifo(d.pipe, 0o600); err != nil {
		t.Skipf("no pipe with a name here: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "upkeep"), 0o700); err != nil {
		t.Fatal(err)
	}
	binding := fmt.Sprintf(`{"schema":"tided.upkeep-registration/v1","manifest":%q,"connectionId":"notes"}`, d.pipe)
	if err := os.WriteFile(filepath.Join(root, "upkeep", "notes.json"), []byte(binding), 0o600); err != nil {
		t.Fatal(err)
	}
	// The keeper refuses this address without a request, and the pass that came to it says so.
	if err := store.Add(store.Module{Project: "demo", Name: "refused", Source: "https://127.0.0.1/x", Schedule: "1s", Shape: "page"}); err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command(os.Args[0], append([]string{"daemon", "-tick", "1s"}, args...)...)
	daemon.Stdout, daemon.Stderr = d.log, d.log
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	d.process = daemon.Process
	go func() {
		_ = daemon.Wait()
		close(d.ended)
	}()
	t.Cleanup(func() {
		_ = d.process.Kill()
		<-d.ended
	})
	return d
}

// waitForTwoFetches returns when the daemon has come to its fetches in two passes.
func (d *waitingDaemon) waitForTwoFetches(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); strings.Count(d.log.String(), "demo/refused: ") < 2; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the daemon did not come to its fetches twice:\n%s", d.log.String())
		}
	}
}

// writer opens the other end of the pipe. That works at once only while a pass has the file open
// or is opening it.
func (d *waitingDaemon) writer() (*os.File, error) {
	fd, err := syscall.Open(d.pipe, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), d.pipe), nil
}

// The daemon goes on to its fetches while a file does not open, at the next pass too. When it is
// told to stop it lets the pass that runs finish first, and what the pass failed with is in its
// log.
func TestDaemonRunsUpkeepBesideItsFetches(t *testing.T) {
	d := startWaitingDaemon(t)
	d.waitForTwoFetches(t)
	w, err := d.writer()
	if err != nil {
		t.Fatalf("no upkeep pass is opening its file: %v\n%s", err, d.log.String())
	}
	defer w.Close()
	if err := d.process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.ended:
		t.Fatal("the daemon ended while an upkeep pass was running")
	case <-time.After(time.Second):
	}
	if _, err := w.WriteString("no manifest"); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	select {
	case <-d.ended:
	case <-time.After(upkeepStopWait):
		t.Fatalf("the daemon did not end after the pass had:\n%s", d.log.String())
	}
	if !strings.Contains(d.log.String(), "\nupkeep: ") {
		t.Fatalf("nothing says what the pass failed with:\n%s", d.log.String())
	}
}

// A daemon for one project leaves the connected folders to the one that serves them all.
func TestDaemonForOneProjectRunsNoUpkeep(t *testing.T) {
	d := startWaitingDaemon(t, "-project", "demo")
	d.waitForTwoFetches(t)
	if w, err := d.writer(); err == nil {
		_ = w.Close()
		t.Fatal("a daemon for one project is opening the file of a connected folder")
	}
}
