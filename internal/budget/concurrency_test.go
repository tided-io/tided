package budget

import (
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"
)

var chargeDay = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

const chargeHelperEnv = "TIDED_TEST_CHARGE_HELPER"

// TestChargeHelperProcess is not a test on its own: TestChargeConcurrentProcesses runs the test
// binary again with chargeHelperEnv set, and each such process charges that many times.
func TestChargeHelperProcess(t *testing.T) {
	n, err := strconv.Atoi(os.Getenv(chargeHelperEnv))
	if err != nil {
		t.Skip("helper process only")
	}
	for i := 0; i < n; i++ {
		if err := Charge("h", chargeDay, 3); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChargeConcurrentGoroutines(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	const workers, each = 16, 50
	var wg sync.WaitGroup
	errs := make(chan error, workers*each)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := Charge("h", chargeDay, 7); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got, want := Used("h", chargeDay), workers*each*7; got != want {
		t.Fatalf("Used = %d after concurrent charges, want %d (lost updates)", got, want)
	}
}

// TestChargeConcurrentProcesses charges from several processes and from goroutines in this one at
// the same time, as the daemon, MCP servers and the CLI do; the day's total must be exact.
func TestChargeConcurrentProcesses(t *testing.T) {
	if os.Getenv(chargeHelperEnv) != "" {
		t.Skip("inside a helper process")
	}
	home := t.TempDir()
	t.Setenv("TIDED_HOME", home)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const procs, perProc, goroutines, perGoroutine = 4, 40, 4, 40
	var cmds []*exec.Cmd
	for i := 0; i < procs; i++ {
		cmd := exec.Command(exe, "-test.run=^TestChargeHelperProcess$", "-test.count=1")
		cmd.Env = append(os.Environ(), "TIDED_HOME="+home, chargeHelperEnv+"="+strconv.Itoa(perProc))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if err := Charge("h", chargeDay, 3); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("helper process: %v", err)
		}
	}
	if got, want := Used("h", chargeDay), (procs*perProc+goroutines*perGoroutine)*3; got != want {
		t.Fatalf("Used = %d after charges from %d processes, want %d (lost updates)", got, procs+1, want)
	}
}
