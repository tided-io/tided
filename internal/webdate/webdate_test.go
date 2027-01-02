package webdate

import (
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	// A zone name must mean the same on every machine, and time.Parse asks the local zone first.
	local := time.Local
	time.Local = time.FixedZone("EST", -3*3600)
	defer func() { time.Local = local }()

	for raw, want := range map[string]string{
		"2026-12-19T14:30:05Z":              "2026-12-19T14:30:05Z",
		"2026-12-19T14:30:05.250+02:00":     "2026-12-19T12:30:05.25Z",
		"2026-12-19T14:30+02:00":            "2026-12-19T12:30:00Z",
		"2026-12-19T14:30:05+0200":          "2026-12-19T12:30:05Z",
		"2026-12-19":                        "2026-12-19T00:00:00Z",
		"Sat, 19 Dec 2026 14:30:05 +0200":   "2026-12-19T12:30:05Z",
		"Sat, 19 Dec 2026 14:30:05 GMT":     "2026-12-19T14:30:05Z",
		"Sat, 19 Dec 2026 14:30:05 EST":     "2026-12-19T19:30:05Z",
		"Sat, 19 Dec 2026 14:30:05 pdt":     "2026-12-19T21:30:05Z",
		"Sat, 19 Dec 2026 14:30:05 CET":     "2026-12-19T13:30:05Z",
		"Sat, 19 Dec 2026 14:30:05 JST":     "2026-12-19T05:30:05Z",
		"Sat, 19 Dec 2026 14:30:05 IST":     "2026-12-19T14:30:05Z", // as RFC 5322 reads a name nobody knows
		"Sat,  5 Dec 2026 14:30 UT":         "2026-12-05T14:30:00Z",
		"5 Dec 26 14:30 Z":                  "2026-12-05T14:30:00Z",
		"\n Sat, 05 Dec 26 14:30:05 -0800 ": "2026-12-05T22:30:05Z",
	} {
		got, ok := Parse(raw)
		if !ok || got.Format(time.RFC3339Nano) != want || got.Location() != time.UTC {
			t.Errorf("Parse(%q) = %v, %v, want %s", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "yesterday", "Sat, 19 Dec 2026", "Sat, 19 Dec 2026 14:30:05", "2026-12-19T14:30:05", "19/12/2026", "Sat, 32 Dec 2026 14:30:05 GMT", "Sat, 19 Dec 2026 14:30:05 GMT+2"} {
		if got, ok := Parse(raw); ok {
			t.Errorf("Parse(%q) = %v, want no date", raw, got)
		}
	}
}

func TestPlausible(t *testing.T) {
	answered := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		t    time.Time
		want bool
	}{
		{"a minute before", answered.Add(-time.Minute), true},
		{"years before", answered.AddDate(-20, 0, 0), true},
		{"ten seconds before", answered.Add(-10 * time.Second), true},
		{"while the page was built", answered.Add(-9 * time.Second), false},
		{"the same moment", answered, false},
		{"ahead", answered.Add(time.Hour), false},
		{"a clock that was never set", time.Unix(0, 0), false},
		{"no date", time.Time{}, false},
	} {
		if got := Plausible(tc.t, answered); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
