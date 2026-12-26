// Package budget enforces the manifest's ceilings on every read (docs/DESIGN.md §6.4): bytes and
// tokens per read cut the slice; tokens per day per harness refuse it. Counters live in the store
// under budget/<harness>/<utc-day>.json and reset by the day rolling over.
package budget

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/store"
)

// Ceilings are the §6.1 keys, parsed. Zero means the default.
type Ceilings struct {
	BytesPerFetch int
	BytesPerRead  int
	TokensPerRead int
	TokensPerDay  int
}

// Defaults are §6.1's.
var Defaults = Ceilings{BytesPerFetch: 8 << 20, BytesPerRead: 256 << 10, TokensPerRead: 8000, TokensPerDay: 400000}

// ParseSize reads "8MB", "256KB", "1024" (bytes). Binary units.
func ParseSize(s string) (int, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	mult := 1
	switch {
	case strings.HasSuffix(s, "GB"):
		mult, s = 1<<30, strings.TrimSuffix(s, "GB")
	case strings.HasSuffix(s, "MB"):
		mult, s = 1<<20, strings.TrimSuffix(s, "MB")
	case strings.HasSuffix(s, "KB"):
		mult, s = 1<<10, strings.TrimSuffix(s, "KB")
	case strings.HasSuffix(s, "B"):
		s = strings.TrimSuffix(s, "B")
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 {
		return 0, fmt.Errorf("size %q", s)
	}
	return n * mult, nil
}

// Parse builds ceilings from the manifest's strings and ints, defaults where empty.
func Parse(bytesPerFetch, bytesPerRead string, tokensPerRead, tokensPerDay int) (Ceilings, error) {
	c := Defaults
	var err error
	if bytesPerFetch != "" {
		if c.BytesPerFetch, err = ParseSize(bytesPerFetch); err != nil {
			return c, fmt.Errorf("bytes_per_fetch: %w", err)
		}
	}
	if bytesPerRead != "" {
		if c.BytesPerRead, err = ParseSize(bytesPerRead); err != nil {
			return c, fmt.Errorf("bytes_per_read: %w", err)
		}
	}
	if tokensPerRead > 0 {
		c.TokensPerRead = tokensPerRead
	}
	if tokensPerDay > 0 {
		c.TokensPerDay = tokensPerDay
	}
	return c, nil
}

type day struct {
	Tokens  int `json:"tokens"`
	Reads   int `json:"reads"`
	Fetches int `json:"fetches,omitempty"`
}

func counterPath(harness string, t time.Time) string {
	// Never allow '.' or path separators into the harness segment so clientInfo.Name=".."
	// cannot traverse outside <TIDED_HOME>/budget/.
	h := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, harness)
	h = strings.Trim(h, "_")
	if h == "" {
		h = "unknown"
	}
	if len(h) > 64 {
		h = h[:64]
	}
	return filepath.Join(store.Root(), "budget", h, t.UTC().Format("2006-01-02")+".json")
}

// Used returns the harness's token count so far today (UTC).
func Used(harness string, now time.Time) int {
	var d day
	b, err := os.ReadFile(counterPath(harness, now))
	if err == nil {
		_ = json.Unmarshal(b, &d)
	}
	return d.Tokens
}

// Charge atomically adds tokens to the harness's counter for today under a cross-process lock.
func Charge(harness string, now time.Time, tokens int) error {
	p := counterPath(harness, now)
	unlock, err := store.LockPath(p + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	var d day
	if b, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(b, &d)
	}
	d.Tokens += tokens
	d.Reads++
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return store.WriteFileAtomic(p, b, 0o644)
}

// Fetches returns how many fetches the harness has been counted for today (UTC).
func Fetches(harness string, now time.Time) int {
	var d day
	if b, err := os.ReadFile(counterPath(harness, now)); err == nil {
		_ = json.Unmarshal(b, &d)
	}
	return d.Fetches
}

// TakeFetch counts one fetch for the harness today when its count is below limit, under the same
// cross-process lock as Charge. It reports the count after the call and whether the fetch was
// taken. A limit of zero or less takes nothing.
func TakeFetch(harness string, now time.Time, limit int) (used int, ok bool, err error) {
	return addFetches(harness, now, 1, limit)
}

// GiveBackFetch returns a fetch that TakeFetch counted and that was then not made.
func GiveBackFetch(harness string, now time.Time) error {
	_, _, err := addFetches(harness, now, -1, 0)
	return err
}

func addFetches(harness string, now time.Time, delta, limit int) (int, bool, error) {
	p := counterPath(harness, now)
	unlock, err := store.LockPath(p + ".lock")
	if err != nil {
		return 0, false, err
	}
	defer unlock()

	// A count that cannot be read is no count of zero: a ceiling on outbound requests that
	// started again whenever its file was damaged would not be one. Only a file that is not
	// there yet is the start of a day.
	var d day
	b, rerr := os.ReadFile(p)
	switch {
	case rerr == nil:
		if jerr := json.Unmarshal(b, &d); jerr != nil {
			return 0, false, fmt.Errorf("day count %s: %w", filepath.Base(p), jerr)
		}
	case !errors.Is(rerr, fs.ErrNotExist):
		return 0, false, fmt.Errorf("day count %s: %w", filepath.Base(p), rerr)
	}
	if delta > 0 && d.Fetches >= limit {
		return d.Fetches, false, nil
	}
	d.Fetches += delta
	if d.Fetches < 0 {
		d.Fetches = 0
	}
	b, err = json.Marshal(d)
	if err != nil {
		return d.Fetches, false, err
	}
	if err := store.WriteFileAtomic(p, b, 0o644); err != nil {
		return d.Fetches, false, err
	}
	return d.Fetches, true, nil
}

// Decision is what a read may return under the ceilings.
type Decision struct {
	MaxBytes int    // the slice may be at most this long (bytes_per_read and tokens_per_read, whichever is smaller)
	Refused  string // "" or the ceiling that refuses the read outright
}

// Decide applies the ceilings before a read: tokens_per_day refuses when the day's counter has
// passed it; the per-read ceilings bound the slice. estimate is the token estimator for a byte count.
func Decide(c Ceilings, harness string, now time.Time, requested int, estimate func(int) int) Decision {
	if c.TokensPerDay > 0 && Used(harness, now) >= c.TokensPerDay {
		return Decision{Refused: "tokens_per_day"}
	}
	max := c.BytesPerRead
	if requested > 0 && requested < max {
		max = requested
	}
	// shrink until the estimate fits tokens_per_read
	for max > 0 && c.TokensPerRead > 0 && estimate(max) > c.TokensPerRead {
		max = max * 9 / 10
	}
	return Decision{MaxBytes: max}
}
