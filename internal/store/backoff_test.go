package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixJitter makes backoff delays deterministic for the duration of a test.
func fixJitter(t *testing.T, r float64) {
	t.Helper()
	prev := jitterFn
	jitterFn = func() float64 { return r }
	t.Cleanup(func() { jitterFn = prev })
}

func TestBackoffDelay(t *testing.T) {
	cases := []struct {
		name     string
		schedule time.Duration
		failures int
		r        float64
		want     time.Duration
	}{
		{"first failure uses 30s base for long schedule", 24 * time.Hour, 1, 0.5, 30 * time.Second},
		{"first failure uses schedule when shorter than 30s", 10 * time.Second, 1, 0.5, 10 * time.Second},
		{"unparsed schedule falls back to 30s base", 0, 1, 0.5, 30 * time.Second},
		{"second failure doubles", time.Hour, 2, 0.5, time.Minute},
		{"fifth failure is base times 16", time.Hour, 5, 0.5, 8 * time.Minute},
		{"short schedule caps at one hour", 10 * time.Minute, 20, 0.5, time.Hour},
		{"long schedule caps at the schedule", 24 * time.Hour, 50, 0.5, 24 * time.Hour},
		{"huge failure count does not overflow", time.Hour, 1 << 30, 0.5, time.Hour},
		{"low jitter shortens by 20%", time.Hour, 1, 0, 24 * time.Second},
		{"high jitter lengthens by up to 20%", time.Hour, 1, 0.999999, 36 * time.Second},
		{"jitter never exceeds the cap", time.Hour, 20, 0.999999, time.Hour},
		{"jitter still spreads below the cap", time.Hour, 20, 0, 48 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := backoffDelay(tc.schedule, tc.failures, tc.r)
			if diff := got - tc.want; diff < -time.Millisecond || diff > time.Millisecond {
				t.Fatalf("backoffDelay(%s, %d, %v) = %s, want %s", tc.schedule, tc.failures, tc.r, got, tc.want)
			}
		})
	}
}

func TestRecordAttemptBackoff(t *testing.T) {
	cases := []struct {
		name     string
		schedule string
		errors   int
		want     []time.Duration // expected NextAttempt - LastAttempt after each error
	}{
		{"hourly module grows then caps", "1h", 9, []time.Duration{
			30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
			16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour,
		}},
		{"folder-like 10s module starts at schedule", "10s", 3, []time.Duration{
			10 * time.Second, 20 * time.Second, 40 * time.Second,
		}},
		{"daily module caps at schedule", "24h", 14, []time.Duration{
			30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute,
			16 * time.Minute, 32 * time.Minute, 64 * time.Minute, 128 * time.Minute, 256 * time.Minute,
			512 * time.Minute, 1024 * time.Minute, 24 * time.Hour, 24 * time.Hour,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TIDED_HOME", t.TempDir())
			fixJitter(t, 0.5)
			m := Module{Project: "p", Name: "m", Source: "https://example.invalid/", Schedule: tc.schedule, Shape: "page"}
			if err := Add(m); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < tc.errors; i++ {
				RecordAttempt(m.Project, m.Name, errors.New("status 503"))
				s := GetState(m.Project, m.Name)
				if s.Failures != i+1 {
					t.Fatalf("after error %d: failures = %d", i+1, s.Failures)
				}
				if !s.NextAttempt.After(s.LastAttempt) {
					t.Fatalf("after error %d: next_attempt %s not after last_attempt %s", i+1, s.NextAttempt, s.LastAttempt)
				}
				if got := s.NextAttempt.Sub(s.LastAttempt); got != tc.want[i] {
					t.Fatalf("after error %d: delay = %s, want %s", i+1, got, tc.want[i])
				}
				if Due(m, s, time.Now()) {
					t.Fatalf("after error %d: module is due during backoff", i+1)
				}
				if !Stale(m, s) {
					t.Fatalf("after error %d: module in backoff must still read as stale", i+1)
				}
				if !Due(m, s, s.NextAttempt.Add(time.Millisecond)) {
					t.Fatalf("after error %d: module not due once backoff elapsed", i+1)
				}
			}
		})
	}
}

func TestBackoffResetOnSuccess(t *testing.T) {
	cases := []struct {
		name    string
		success func(project, name string) error
	}{
		{"new version", func(p, n string) error {
			_, err := PutFiles(p, n, []File{{Path: Path, Content: []byte("v2"), MIMEType: "text/plain"}})
			return err
		}},
		{"unchanged version", func(p, n string) error {
			_, err := PutFiles(p, n, []File{{Path: Path, Content: []byte("v1"), MIMEType: "text/plain"}})
			return err
		}},
		{"304 not modified", func(p, n string) error {
			return TouchNotModified(p, n, `"e"`, "")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TIDED_HOME", t.TempDir())
			fixJitter(t, 0.5)
			m := Module{Project: "p", Name: "m", Source: "https://example.invalid/", Schedule: "1h", Shape: "page"}
			if err := Add(m); err != nil {
				t.Fatal(err)
			}
			if _, err := PutFiles(m.Project, m.Name, []File{{Path: Path, Content: []byte("v1"), MIMEType: "text/plain"}}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 4; i++ {
				RecordAttempt(m.Project, m.Name, errors.New("timeout"))
			}
			if s := GetState(m.Project, m.Name); s.Failures != 4 || s.NextAttempt.IsZero() {
				t.Fatalf("expected backoff before success: %+v", s)
			}
			if err := tc.success(m.Project, m.Name); err != nil {
				t.Fatal(err)
			}
			s := GetState(m.Project, m.Name)
			if s.Failures != 0 || !s.NextAttempt.IsZero() || len(s.Errors) != 0 {
				t.Fatalf("expected backoff cleared after success: %+v", s)
			}
			if Due(m, s, time.Now()) {
				t.Fatalf("freshly succeeded module must not be due")
			}
			RecordAttempt(m.Project, m.Name, errors.New("timeout"))
			s = GetState(m.Project, m.Name)
			if s.Failures != 1 || s.NextAttempt.Sub(s.LastAttempt) != 30*time.Second {
				t.Fatalf("expected backoff to restart at base after reset: failures=%d delay=%s", s.Failures, s.NextAttempt.Sub(s.LastAttempt))
			}
		})
	}
}

func TestRecordAttemptLeavesNewsTiming(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	fixJitter(t, 0.5)
	m := Module{Project: "p", Name: "news", Source: "https://example.invalid/feed.xml", Schedule: "1h", Shape: "news"}
	if err := Add(m); err != nil {
		t.Fatal(err)
	}
	next := time.Now().Add(5 * time.Minute).UTC()
	if err := RecordDeferredAttempt(m.Project, m.Name, errors.New("status 429"), next); err != nil {
		t.Fatal(err)
	}
	RecordAttempt(m.Project, m.Name, errors.New("status 503"))
	s := GetState(m.Project, m.Name)
	if !s.NextAttempt.Equal(next) || s.Failures != 0 {
		t.Fatalf("news retry timing changed by RecordAttempt: next=%s want %s failures=%d", s.NextAttempt, next, s.Failures)
	}
}

func TestLegacyStateWithoutBackoffFields(t *testing.T) {
	m := Module{Project: "p", Name: "m", Source: "https://example.invalid/", Schedule: "1h", Shape: "page"}
	cases := []struct {
		name    string
		json    string
		wantDue bool
	}{
		{"fresh legacy state", `{"last_attempt":"%NOW%","last_success":"%NOW%","fresh_as_of":"%NOW%","changed_since":"0001-01-01T00:00:00Z","versions":1}`, false},
		{"failing legacy state retries once", `{"last_attempt":"%NOW%","last_success":"%NOW%","fresh_as_of":"%NOW%","changed_since":"0001-01-01T00:00:00Z","versions":1,"errors":["x status 503"]}`, true},
		{"never fetched legacy state", `{"last_attempt":"0001-01-01T00:00:00Z","last_success":"0001-01-01T00:00:00Z","fresh_as_of":"0001-01-01T00:00:00Z","changed_since":"0001-01-01T00:00:00Z","versions":0}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TIDED_HOME", t.TempDir())
			fixJitter(t, 0.5)
			if err := Add(m); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Format(time.RFC3339Nano)
			raw := []byte(strings.ReplaceAll(tc.json, "%NOW%", now))
			if err := os.WriteFile(filepath.Join(moduleDir(m.Project, m.Name), "state.json"), raw, 0o644); err != nil {
				t.Fatal(err)
			}
			s := GetState(m.Project, m.Name)
			if s.Failures != 0 || !s.NextAttempt.IsZero() {
				t.Fatalf("legacy state decoded with backoff fields set: %+v", s)
			}
			if got := Due(m, s, time.Now()); got != tc.wantDue {
				t.Fatalf("Due = %v, want %v", got, tc.wantDue)
			}
			RecordAttempt(m.Project, m.Name, errors.New("status 503"))
			s = GetState(m.Project, m.Name)
			if s.Failures != 1 || Due(m, s, time.Now()) {
				t.Fatalf("legacy state did not enter backoff on error: %+v", s)
			}
		})
	}
}

func TestStateOmitsZeroBackoffFields(t *testing.T) {
	b, err := json.Marshal(State{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["failures"]; ok {
		t.Fatalf("zero failures must be omitted from state.json: %s", b)
	}
}
