package main

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sharedLog is a log the daemon's loop and a running pass both write to.
type sharedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *sharedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *sharedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// finish waits until no pass runs.
func finish(t *testing.T, u *upkeepRunner) {
	t.Helper()
	select {
	case u.turn <- struct{}{}:
		<-u.turn
	case <-time.After(10 * time.Second):
		t.Fatal("the upkeep pass did not end")
	}
}

func TestUpkeepRunsBesideTheFetchesOnePassAtATime(t *testing.T) {
	var begun atomic.Int32
	opened := make(chan struct{})
	u := newUpkeepRunner(func() error {
		begun.Add(1)
		<-opened // a file that waits for a permission
		return nil
	}, &sharedLog{})

	returned := make(chan struct{})
	go func() {
		u.start()
		u.start()
		u.start()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon's loop waited for a file the upkeep pass was opening")
	}
	close(opened)
	finish(t, u)
	if n := begun.Load(); n != 1 {
		t.Fatalf("%d passes began while the first one ran, want 1", n)
	}
	u.start()
	finish(t, u)
	if n := begun.Load(); n != 2 {
		t.Fatalf("passes = %d after the first one ended, want 2", n)
	}
}

func TestUpkeepWritesTheSameFaultInFollowingPassesOnce(t *testing.T) {
	log := &sharedLog{}
	outcomes := []error{
		errors.New("notes: not here yet"), errors.New("notes: not here yet"), errors.New("notes: not here yet"),
		errors.New("notes: status 503"),
		nil,
		errors.New("notes: status 503"),
	}
	at := 0
	u := newUpkeepRunner(func() error { at++; return outcomes[at-1] }, log)
	for range outcomes {
		u.start()
		finish(t, u)
	}
	want := "upkeep: notes: not here yet\nupkeep: notes: status 503\nupkeep: notes: status 503\n"
	if log.String() != want {
		t.Fatalf("log =\n%s\nwant\n%s", log.String(), want)
	}
}

func TestUpkeepSaysOnceThatAPassIsStillRunning(t *testing.T) {
	log := &sharedLog{}
	opened := make(chan struct{})
	u := newUpkeepRunner(func() error { <-opened; return nil }, log)
	u.start()
	u.start()
	if log.String() != "" {
		t.Fatalf("a pass that has only begun was reported: %s", log.String())
	}
	u.slow = 0
	time.Sleep(time.Millisecond)
	u.start()
	u.start()
	if n := strings.Count(log.String(), "still running"); n != 1 {
		t.Fatalf("a slow pass was reported %d times, want once:\n%s", n, log.String())
	}
	close(opened)
	finish(t, u)

	// Another pass that is slow is another report.
	opened = make(chan struct{})
	u.start()
	time.Sleep(time.Millisecond)
	u.start()
	u.start()
	if n := strings.Count(log.String(), "still running"); n != 2 {
		t.Fatalf("two slow passes were reported %d times, want once each:\n%s", n, log.String())
	}
	close(opened)
	finish(t, u)
}

func TestUpkeepStopWaitsForARunningPassOnlySoLong(t *testing.T) {
	var begun atomic.Int32
	var written atomic.Bool
	release := make(chan struct{})
	u := newUpkeepRunner(func() error {
		begun.Add(1)
		<-release
		written.Store(true)
		return nil
	}, &sharedLog{})
	u.start()
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	u.stop(10 * time.Second)
	if !written.Load() {
		t.Fatal("the daemon stopped while the upkeep pass was writing")
	}
	u.start()
	time.Sleep(20 * time.Millisecond)
	if n := begun.Load(); n != 1 {
		t.Fatalf("passes = %d, want none to begin after the daemon has stopped", n)
	}

	stuck := make(chan struct{})
	defer close(stuck)
	u = newUpkeepRunner(func() error { <-stuck; return nil }, &sharedLog{})
	u.start()
	began := time.Now()
	u.stop(50 * time.Millisecond)
	if took := time.Since(began); took < 50*time.Millisecond || took > 5*time.Second {
		t.Fatalf("stopping beside a stuck pass took %s, want the limit", took)
	}
}
