package store

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestRecordAttemptConcurrent races RecordAttempt calls on one module. The error list keeps the
// last five, so five concurrent failures must all survive; a lost update drops one.
func TestRecordAttemptConcurrent(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	const rounds, workers = 40, 5
	statePath := filepath.Join(moduleDir("p", "m"), "state.json")
	for r := 0; r < rounds; r++ {
		_ = os.Remove(statePath)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				RecordAttempt("p", "m", fmt.Errorf("round %d worker %d", r, w))
			}()
		}
		wg.Wait()
		s := GetState("p", "m")
		if len(s.Errors) != workers {
			t.Fatalf("round %d: %d errors recorded, want %d (lost updates): %q", r, len(s.Errors), workers, s.Errors)
		}
		for w := 0; w < workers; w++ {
			want := fmt.Sprintf("round %d worker %d", r, w)
			found := false
			for _, e := range s.Errors {
				found = found || strings.HasSuffix(e, " "+want)
			}
			if !found {
				t.Fatalf("round %d: %q lost: %q", r, want, s.Errors)
			}
		}
	}
}

// TestWriteFileAtomicKeepsOldFileWhenRenameNeverHappens stops a write after the temp file is
// written and before the rename: the original must be intact and the temp file cleaned up.
func TestWriteFileAtomicKeepsOldFileWhenRenameNeverHappens(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	if err := putState("p", "m", State{Versions: 7}); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stopped before rename")
	var tmp string
	beforeRename = func(p string) error {
		tmp = p
		if b, err := os.ReadFile(p); err != nil || len(b) == 0 {
			t.Errorf("temp file not written before rename: %v", err)
		}
		return stop
	}
	defer func() { beforeRename = nil }()
	if err := putState("p", "m", State{Versions: 8}); !errors.Is(err, stop) {
		t.Fatalf("putState error = %v, want %v", err, stop)
	}
	var s State
	if err := readJSON(filepath.Join(moduleDir("p", "m"), "state.json"), &s); err != nil || s.Versions != 7 {
		t.Fatalf("original state.json = %+v, %v; want versions 7, readable", s, err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp file %s left behind: %v", tmp, err)
	}
}

const crashHelperEnv = "TIDED_TEST_CRASH_HELPER"

// TestCrashHelperProcess is not a test on its own: TestCrashMidWriteKeepsOldState runs the test
// binary again with crashHelperEnv set, and this process exits between the temp write and the
// rename while holding state.lock.
func TestCrashHelperProcess(t *testing.T) {
	if os.Getenv(crashHelperEnv) == "" {
		t.Skip("helper process only")
	}
	beforeRename = func(string) error { os.Exit(3); return nil }
	RecordAttempt("p", "m", errors.New("never lands"))
	t.Fatal("RecordAttempt returned; the helper should have exited before the rename")
}

func TestCrashMidWriteKeepsOldState(t *testing.T) {
	if os.Getenv(crashHelperEnv) != "" {
		t.Skip("inside a helper process")
	}
	home := t.TempDir()
	t.Setenv("TIDED_HOME", home)
	if err := putState("p", "m", State{Versions: 7}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestCrashHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), "TIDED_HOME="+home, crashHelperEnv+"=1")
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("helper process: %v, want exit status 3", err)
	}
	s := GetState("p", "m")
	if s.Versions != 7 || len(s.Errors) != 0 {
		t.Fatalf("state after crash = %+v, want the old state (versions 7, no errors)", s)
	}
	pending, _ := filepath.Glob(filepath.Join(moduleDir("p", "m"), ".pending-*"))
	if len(pending) == 0 {
		t.Fatal("no temp file left by the crashed writer; the crash did not happen mid-write")
	}
	// The crashed process held state.lock; the OS must have released it.
	RecordAttempt("p", "m", errors.New("after crash"))
	if s := GetState("p", "m"); s.Versions != 7 || len(s.Errors) != 1 {
		t.Fatalf("state after recovery = %+v, want versions 7 and one error", s)
	}
}
