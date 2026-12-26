package budget

import (
	"sync"
	"testing"
	"time"
)

func TestTakeFetchStopsAtTheLimitAndResetsWithTheDay(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	now := time.Date(2026, 12, 25, 23, 59, 0, 0, time.UTC)

	for i := 1; i <= 3; i++ {
		used, ok, err := TakeFetch("agent", now, 3)
		if err != nil || !ok || used != i {
			t.Fatalf("take %d: used=%d ok=%v err=%v", i, used, ok, err)
		}
	}
	if used, ok, err := TakeFetch("agent", now, 3); err != nil || ok || used != 3 {
		t.Fatalf("a take at the limit: used=%d ok=%v err=%v, want 3 false", used, ok, err)
	}
	if got := Fetches("agent", now); got != 3 {
		t.Fatalf("Fetches = %d, want 3", got)
	}
	// Another harness has its own count, and the read budget's counters are untouched.
	if used, ok, _ := TakeFetch("other", now, 3); !ok || used != 1 {
		t.Fatalf("another harness: used=%d ok=%v", used, ok)
	}
	if got := Used("agent", now); got != 0 {
		t.Fatalf("taking fetches charged %d tokens", got)
	}
	if err := Charge("agent", now, 40); err != nil {
		t.Fatal(err)
	}
	if Fetches("agent", now) != 3 || Used("agent", now) != 40 {
		t.Fatalf("a token charge changed the fetch count: fetches=%d tokens=%d", Fetches("agent", now), Used("agent", now))
	}

	// A fetch that was counted and then not made is given back.
	if err := GiveBackFetch("agent", now); err != nil {
		t.Fatal(err)
	}
	if used, ok, _ := TakeFetch("agent", now, 3); !ok || used != 3 {
		t.Fatalf("after giving one back: used=%d ok=%v", used, ok)
	}
	if err := GiveBackFetch("never-took", now); err != nil || Fetches("never-took", now) != 0 {
		t.Fatalf("giving back below zero: %v, count %d", err, Fetches("never-took", now))
	}

	// The count belongs to the UTC day.
	tomorrow := now.Add(2 * time.Minute)
	if used, ok, _ := TakeFetch("agent", tomorrow, 3); !ok || used != 1 {
		t.Fatalf("the next day: used=%d ok=%v", used, ok)
	}

	// No limit, no fetch.
	for _, limit := range []int{0, -1} {
		if _, ok, _ := TakeFetch("unlimited", now, limit); ok {
			t.Fatalf("a limit of %d let a fetch through", limit)
		}
	}
}

func TestTakeFetchUnderConcurrentCallers(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	const callers, limit = 40, 7
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, err := TakeFetch("agent", now, limit); err != nil {
				t.Errorf("take: %v", err)
			} else if ok {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if taken != limit || Fetches("agent", now) != limit {
		t.Fatalf("%d callers took %d fetches and the counter reads %d, want %d", callers, taken, Fetches("agent", now), limit)
	}
}
