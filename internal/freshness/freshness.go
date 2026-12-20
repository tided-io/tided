// Package freshness implements TIDED's time-based and event-based freshness model:
//
//   - Compact non-negative 63-bit packed active-window bitmask (uint64, bit 63 always 0):
//     bits 0..7   : 8 option flags (enabled, 2-bit slot resolution, opt-in hold_on_transient_error,
//     opt-in allow_fallback_mirror, reserved bits 5..7)
//     bits 8..14  : 7 weekday bits (Sun=0 .. Sat=6)
//     bits 15..62 : 48 half-hour time-of-day slots (00:00-00:30 .. 23:30-24:00)
//     bit 63      : reserved 0 (fits signed int64 across JSON, SQL, and Graphula)
//   - Any positive polling cadence (`schedule`, including 1s schedules) when active.
//   - Zero off-hours polling by default; optional `background_refresh` cadence when closed.
//   - Event-based invalidation invariant: `stale_by_event` iff `invalidated_at > fresh_as_of`.
//   - Deterministic integer + null-honest feature output for optional `graphula` / `graphula-lookup`.
package freshness

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Packed 63-bit WindowMask bit positions.
const (
	FlagEnabled       uint64 = 1 << 0
	FlagResShift             = 1
	FlagResMask       uint64 = 0b11 << FlagResShift
	FlagHoldTransient uint64 = 1 << 3
	FlagAllowFallback uint64 = 1 << 4
	FlagReservedMask  uint64 = 0b111 << 5

	ResHalfHour    uint64 = 0 // 48 half-hour slots in bits 15..62 (default)
	ResHour        uint64 = 1 // reserved for future hourly expansion
	ResQuarterHour uint64 = 2 // reserved for future 15-min companion ranges
	ResExactRange  uint64 = 3 // exact second-level [StartSec, EndSec) ranges (accompanied by ExactRanges)

	WeekdayShift      = 8
	WeekdayBitsMask   = uint64(0x7F) << WeekdayShift // 7 bits (Sun..Sat)
	SlotShift         = 15
	SlotBitsMask      = ((uint64(1) << 48) - 1) << SlotShift // 48 half-hour slots
	SignBitReserved   = uint64(1) << 63
	AllWeekdaysMask   = uint64(0x7F)
	MonFriMask        = uint64(0b0111110) // Mon(1)..Fri(5)
	AllHalfHoursMask  = (uint64(1) << 48) - 1
	DefaultSilenceFac = 2.0
)

// Tier values emitted for built-in freshness evaluation.
const (
	TierFresh     = "fresh"
	TierStaleHeld = "stale_held"
	TierMissing   = "missing"
)

// Trigger modes exported for Graphula / graphula-lookup policy evaluation.
const (
	TriggerFirstCatchup      = "first_catchup"
	TriggerTimeBased         = "time_based"
	TriggerEventBased        = "event_based"
	TriggerBackgroundRefresh = "background_refresh"
	TriggerForced            = "forced"
	TriggerClosed            = "closed"
)

// Config is the per-module [module.freshness] manifest configuration.
type Config struct {
	Preset               string   `json:"preset,omitempty" toml:"preset"`
	Timezone             string   `json:"timezone,omitempty" toml:"timezone"`
	Days                 []string `json:"days,omitempty" toml:"days"`
	Hours                []string `json:"hours,omitempty" toml:"hours"`
	Closed               []string `json:"closed,omitempty" toml:"closed"`
	FreshFor             string   `json:"fresh_for,omitempty" toml:"fresh_for"`
	HoldFor              string   `json:"hold_for,omitempty" toml:"hold_for"`
	BackgroundRefresh    string   `json:"background_refresh,omitempty" toml:"background_refresh"`
	ExpectedCadence      string   `json:"expected_cadence,omitempty" toml:"expected_cadence"`
	SilenceFactor        float64  `json:"silence_factor,omitempty" toml:"silence_factor"`
	HoldOnTransientError bool     `json:"hold_on_transient_error,omitempty" toml:"hold_on_transient_error"`
	AllowFallbackMirror  bool     `json:"allow_fallback_mirror,omitempty" toml:"allow_fallback_mirror"`
	PackedMask           uint64   `json:"packed_mask,omitempty" toml:"packed_mask"`
	PolicyGraph          string   `json:"policy_graph,omitempty" toml:"policy_graph"`
}

// SecondRange is an exact half-open [StartSec, EndSec) interval within a local day (0..86400).
type SecondRange struct {
	StartSec int
	EndSec   int
}

// Compiled is the validated, bit-packed runtime form of Config.
type Compiled struct {
	Mask              uint64
	Loc               *time.Location
	ExactRanges       []SecondRange
	Closed            map[string]bool
	FreshFor          time.Duration
	HoldFor           time.Duration
	BackgroundRefresh time.Duration
	ExpectedCadence   time.Duration
	SilenceFactor     float64
	PolicyGraph       string
}

var dayIndex = map[string]uint{
	"sun": 0, "sunday": 0,
	"mon": 1, "monday": 1,
	"tue": 2, "tuesday": 2,
	"wed": 3, "wednesday": 3,
	"thu": 4, "thursday": 4,
	"fri": 5, "friday": 5,
	"sat": 6, "saturday": 6,
}

// Compile validates cfg and packs active days, time slots, and flags into a non-negative 63-bit mask.
func Compile(cfg *Config, fallbackSchedule time.Duration) (*Compiled, error) {
	if fallbackSchedule <= 0 {
		fallbackSchedule = time.Hour
	}
	c := &Compiled{
		Loc:           time.UTC,
		FreshFor:      fallbackSchedule,
		HoldFor:       fallbackSchedule,
		SilenceFactor: DefaultSilenceFac,
	}
	if cfg == nil {
		return c, nil
	}

	eff := *cfg
	// Apply named presets before explicit overrides.
	switch strings.ToLower(strings.TrimSpace(eff.Preset)) {
	case "", "always":
	case "us-business":
		if eff.Timezone == "" {
			eff.Timezone = "America/New_York"
		}
		if len(eff.Days) == 0 && eff.PackedMask == 0 {
			eff.Days = []string{"Mon", "Tue", "Wed", "Thu", "Fri"}
		}
		if len(eff.Hours) == 0 && eff.PackedMask == 0 {
			eff.Hours = []string{"09:00-17:00"}
		}
	case "us-market":
		if eff.Timezone == "" {
			eff.Timezone = "America/New_York"
		}
		if len(eff.Days) == 0 && eff.PackedMask == 0 {
			eff.Days = []string{"Mon", "Tue", "Wed", "Thu", "Fri"}
		}
		if len(eff.Hours) == 0 && eff.PackedMask == 0 {
			eff.Hours = []string{"09:30-16:00"}
		}
	default:
		return nil, fmt.Errorf("freshness preset %q: want always, us-business, or us-market", cfg.Preset)
	}

	if tz := strings.TrimSpace(eff.Timezone); tz != "" {
		loc, err := time.LoadLocation(tz)
		if err != nil {
			return nil, fmt.Errorf("freshness timezone %q: %w", tz, err)
		}
		c.Loc = loc
	}

	if eff.FreshFor != "" {
		d, err := time.ParseDuration(eff.FreshFor)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("freshness fresh_for %q: want positive Go duration", eff.FreshFor)
		}
		c.FreshFor = d
		if eff.HoldFor == "" {
			c.HoldFor = d
		}
	}
	if eff.HoldFor != "" {
		d, err := time.ParseDuration(eff.HoldFor)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("freshness hold_for %q: want positive Go duration", eff.HoldFor)
		}
		if d < c.FreshFor {
			return nil, fmt.Errorf("freshness hold_for %s must be >= fresh_for %s", d, c.FreshFor)
		}
		c.HoldFor = d
	}
	if eff.BackgroundRefresh != "" {
		d, err := time.ParseDuration(eff.BackgroundRefresh)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("freshness background_refresh %q: want positive Go duration", eff.BackgroundRefresh)
		}
		c.BackgroundRefresh = d
	}
	if eff.ExpectedCadence != "" {
		d, err := time.ParseDuration(eff.ExpectedCadence)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("freshness expected_cadence %q: want positive Go duration", eff.ExpectedCadence)
		}
		c.ExpectedCadence = d
	}
	if math.IsNaN(eff.SilenceFactor) || math.IsInf(eff.SilenceFactor, 0) {
		return nil, fmt.Errorf("freshness silence_factor %v: must be finite and >= 1.0", eff.SilenceFactor)
	}
	if eff.SilenceFactor != 0 {
		if eff.SilenceFactor < 1.0 {
			return nil, fmt.Errorf("freshness silence_factor %v: must be >= 1.0", eff.SilenceFactor)
		}
		c.SilenceFactor = eff.SilenceFactor
	}
	c.PolicyGraph = strings.TrimSpace(eff.PolicyGraph)

	if len(eff.Closed) > 0 {
		c.Closed = make(map[string]bool, len(eff.Closed))
		for _, raw := range eff.Closed {
			s := strings.TrimSpace(raw)
			if _, err := time.Parse("2006-01-02", s); err != nil {
				return nil, fmt.Errorf("freshness closed date %q: want YYYY-MM-DD", raw)
			}
			c.Closed[s] = true
		}
	}

	if eff.PackedMask != 0 {
		if len(cfg.Days) > 0 || len(cfg.Hours) > 0 {
			return nil, errors.New("freshness packed_mask cannot be combined with days or hours")
		}
		if p := strings.ToLower(strings.TrimSpace(cfg.Preset)); p != "" && p != "always" {
			return nil, fmt.Errorf("freshness packed_mask cannot be combined with preset %q", cfg.Preset)
		}
		if eff.PackedMask&SignBitReserved != 0 {
			return nil, errors.New("freshness packed_mask bit 63 is reserved and must be 0")
		}
		if eff.PackedMask&FlagReservedMask != 0 {
			return nil, errors.New("freshness packed_mask reserved flag bits 5..7 must be 0")
		}
		resMode := (eff.PackedMask & FlagResMask) >> FlagResShift
		if resMode != ResHalfHour {
			return nil, fmt.Errorf("freshness packed_mask resolution mode %d is unsupported in raw packed_mask (want 0 = half-hour)", resMode)
		}
		if eff.PackedMask&FlagEnabled == 0 && (eff.PackedMask&(WeekdayBitsMask|SlotBitsMask) != 0 || len(c.Closed) > 0) {
			return nil, errors.New("freshness packed_mask has weekday/slot bits or closed dates without FlagEnabled (bit 0)")
		}
		c.Mask = eff.PackedMask
	} else if len(eff.Days) > 0 || len(eff.Hours) > 0 || len(c.Closed) > 0 {
		var wMask uint64
		if len(eff.Days) == 0 {
			wMask = AllWeekdaysMask
		} else {
			for _, d := range eff.Days {
				idx, ok := dayIndex[strings.ToLower(strings.TrimSpace(d))]
				if !ok {
					return nil, fmt.Errorf("freshness day %q: want Sun..Sat", d)
				}
				wMask |= 1 << idx
			}
		}

		var slotMask uint64
		resMode := ResHalfHour
		if len(eff.Hours) == 0 {
			slotMask = AllHalfHoursMask
		} else {
			var parsed []SecondRange
			for _, h := range eff.Hours {
				sr, err := parseHourRange(h)
				if err != nil {
					return nil, err
				}
				parsed = append(parsed, sr)
			}
			merged := coalesceRanges(parsed)
			allHalfHourAligned := true
			for _, sr := range merged {
				if sr.StartSec%1800 != 0 || sr.EndSec%1800 != 0 {
					allHalfHourAligned = false
				}
				// Populate covering half-hour bits in the 48-bit slot field regardless so
				// coarse bitwise checks stay valid even alongside exact second ranges.
				firstSlot := sr.StartSec / 1800
				lastSlot := (sr.EndSec - 1) / 1800
				for s := firstSlot; s <= lastSlot && s < 48; s++ {
					slotMask |= 1 << uint(s)
				}
			}
			if !allHalfHourAligned {
				resMode = ResExactRange
				c.ExactRanges = merged
			}
		}
		c.Mask = FlagEnabled | (resMode << FlagResShift) | (wMask << WeekdayShift) | (slotMask << SlotShift)
	}

	if eff.HoldOnTransientError {
		c.Mask |= FlagHoldTransient
	}
	if eff.AllowFallbackMirror {
		c.Mask |= FlagAllowFallback
	}
	return c, nil
}

func coalesceRanges(in []SecondRange) []SecondRange {
	if len(in) <= 1 {
		return in
	}
	sorted := make([]SecondRange, len(in))
	copy(sorted, in)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].StartSec != sorted[j].StartSec {
			return sorted[i].StartSec < sorted[j].StartSec
		}
		return sorted[i].EndSec < sorted[j].EndSec
	})
	out := []SecondRange{sorted[0]}
	for _, r := range sorted[1:] {
		last := &out[len(out)-1]
		if r.StartSec <= last.EndSec {
			if r.EndSec > last.EndSec {
				last.EndSec = r.EndSec
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func parseHourRange(raw string) (SecondRange, error) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) != 2 {
		return SecondRange{}, fmt.Errorf("freshness hours %q: want HH:MM-HH:MM or HH:MM:SS-HH:MM:SS", raw)
	}
	start, err := parseClockSec(parts[0], false)
	if err != nil {
		return SecondRange{}, fmt.Errorf("freshness hours %q: %w", raw, err)
	}
	end, err := parseClockSec(parts[1], true)
	if err != nil {
		return SecondRange{}, fmt.Errorf("freshness hours %q: %w", raw, err)
	}
	if end <= start {
		return SecondRange{}, fmt.Errorf("freshness hours %q: end must be after start", raw)
	}
	return SecondRange{StartSec: start, EndSec: end}, nil
}

func parseClockSec(raw string, allow24 bool) (int, error) {
	p := strings.Split(strings.TrimSpace(raw), ":")
	if len(p) != 2 && len(p) != 3 {
		return 0, fmt.Errorf("invalid time %q", raw)
	}
	h, err := strconv.Atoi(p[0])
	if err != nil {
		return 0, fmt.Errorf("invalid hour in %q", raw)
	}
	m, err := strconv.Atoi(p[1])
	if err != nil || m < 0 || m > 59 {
		return 0, fmt.Errorf("invalid minute in %q", raw)
	}
	sec := 0
	if len(p) == 3 {
		sec, err = strconv.Atoi(p[2])
		if err != nil || sec < 0 || sec > 59 {
			return 0, fmt.Errorf("invalid second in %q", raw)
		}
	}
	if allow24 && h == 24 && m == 0 && sec == 0 {
		return 86400, nil
	}
	if h < 0 || h > 23 {
		return 0, fmt.Errorf("hour out of range in %q", raw)
	}
	return h*3600 + m*60 + sec, nil
}

// WindowEnabled reports whether an active-window mask restricts open days/hours.
func (c *Compiled) WindowEnabled() bool {
	return c != nil && c.Mask&FlagEnabled != 0
}

// HoldOnTransientError reports whether opt-in FlagHoldTransient (bit 3) is set.
func (c *Compiled) HoldOnTransientError() bool {
	return c != nil && c.Mask&FlagHoldTransient != 0
}

// AllowFallbackMirror reports whether opt-in FlagAllowFallback (bit 4) is set.
func (c *Compiled) AllowFallbackMirror() bool {
	return c != nil && c.Mask&FlagAllowFallback != 0
}

func (c *Compiled) loc() *time.Location {
	if c == nil || c.Loc == nil {
		return time.UTC
	}
	return c.Loc
}

// IsActive reports whether timestamp t falls inside the module's active window
// (O(1) bitwise check on the 48-slot bitmask path; O(k) over merged ranges in ResExactRange mode).
func (c *Compiled) IsActive(t time.Time) bool {
	if c == nil || !c.WindowEnabled() {
		return true
	}
	lt := t.In(c.loc())
	if len(c.Closed) > 0 && c.Closed[lt.Format("2006-01-02")] {
		return false
	}
	wd := uint(lt.Weekday())
	if (c.Mask>>(WeekdayShift+wd))&1 == 0 {
		return false
	}
	secOfDay := lt.Hour()*3600 + lt.Minute()*60 + lt.Second()
	if (c.Mask&FlagResMask)>>FlagResShift == ResExactRange && len(c.ExactRanges) > 0 {
		for _, r := range c.ExactRanges {
			if secOfDay >= r.StartSec && secOfDay < r.EndSec {
				return true
			}
		}
		return false
	}
	slot := uint(secOfDay / 1800)
	if slot >= 48 {
		return false
	}
	return (c.Mask>>(SlotShift+slot))&1 != 0
}

// ActiveDayDuration returns the total active duration in one open 24h day
// (O(1) bits.OnesCount64 popcount on the 48-slot bitmask path; O(k) sum in ResExactRange mode).
func (c *Compiled) ActiveDayDuration() time.Duration {
	if c == nil || !c.WindowEnabled() {
		return 24 * time.Hour
	}
	if (c.Mask&FlagResMask)>>FlagResShift == ResExactRange && len(c.ExactRanges) > 0 {
		totalSec := 0
		for _, r := range c.ExactRanges {
			totalSec += r.EndSec - r.StartSec
		}
		return time.Duration(totalSec) * time.Second
	}
	slots := (c.Mask & SlotBitsMask) >> SlotShift
	return time.Duration(bits.OnesCount64(slots)) * 30 * time.Minute
}

// ActiveElapsed returns the exact amount of active source time between from and to,
// splitting across DST transitions via time.Time.ZoneBounds and preserving sub-second precision.
// Always satisfies 0 <= ActiveElapsed(from, to) <= max(0, to.Sub(from)).
func (c *Compiled) ActiveElapsed(from, to time.Time) time.Duration {
	if !to.After(from) {
		return 0
	}
	if c == nil || !c.WindowEnabled() {
		return to.Sub(from)
	}
	loc := c.loc()
	var total time.Duration
	cur := from
	for cur.Before(to) {
		inLoc := cur.In(loc)
		_, offset := inLoc.Zone()
		_, boundEnd := inLoc.ZoneBounds()
		segEnd := to
		if !boundEnd.IsZero() && boundEnd.Before(segEnd) && boundEnd.After(cur) {
			segEnd = boundEnd
		}
		fixed := time.FixedZone("", offset)
		total += c.activeElapsedFixed(cur.In(fixed), segEnd.In(fixed), fixed)
		if !segEnd.After(cur) {
			break
		}
		cur = segEnd
	}
	return total
}

// activeElapsedFixed computes exact active duration inside a constant-offset zone where every
// calendar day is strictly 24h and local midnight always exists.
func (c *Compiled) activeElapsedFixed(lf, lt time.Time, fixed *time.Location) time.Duration {
	startDay := time.Date(lf.Year(), lf.Month(), lf.Day(), 0, 0, 0, 0, fixed)
	endDay := time.Date(lt.Year(), lt.Month(), lt.Day(), 0, 0, 0, 0, fixed)

	var total time.Duration
	fullDayActive := c.ActiveDayDuration()

	for d := startDay; !d.After(endDay); d = d.Add(24 * time.Hour) {
		if len(c.Closed) > 0 && c.Closed[d.Format("2006-01-02")] {
			continue
		}
		wd := uint(d.Weekday())
		if (c.Mask>>(WeekdayShift+wd))&1 == 0 {
			continue
		}
		if d.After(startDay) && d.Before(endDay) {
			total += fullDayActive
			continue
		}
		dayStart := time.Duration(0)
		if d.Equal(startDay) {
			dayStart = lf.Sub(startDay)
		}
		dayEnd := 24 * time.Hour
		if d.Equal(endDay) {
			dayEnd = lt.Sub(endDay)
		}
		if dayEnd <= dayStart {
			continue
		}
		total += c.activeDurationInDaySpan(dayStart, dayEnd)
	}
	return total
}

func (c *Compiled) activeDurationInDaySpan(startOff, endOff time.Duration) time.Duration {
	if (c.Mask&FlagResMask)>>FlagResShift == ResExactRange && len(c.ExactRanges) > 0 {
		var total time.Duration
		for _, r := range c.ExactRanges {
			rStart := time.Duration(r.StartSec) * time.Second
			rEnd := time.Duration(r.EndSec) * time.Second
			lo := max(startOff, rStart)
			hi := min(endOff, rEnd)
			if hi > lo {
				total += hi - lo
			}
		}
		return total
	}
	var total time.Duration
	slots := (c.Mask & SlotBitsMask) >> SlotShift
	firstSlot := int(startOff / (30 * time.Minute))
	lastSlot := int((endOff - 1) / (30 * time.Minute))
	if firstSlot < 0 {
		firstSlot = 0
	}
	if lastSlot >= 48 {
		lastSlot = 47
	}
	for s := firstSlot; s <= lastSlot; s++ {
		if (slots>>uint(s))&1 == 0 {
			continue
		}
		slotStart := time.Duration(s) * 30 * time.Minute
		slotEnd := time.Duration(s+1) * 30 * time.Minute
		lo := max(startOff, slotStart)
		hi := min(endOff, slotEnd)
		if hi > lo {
			total += hi - lo
		}
	}
	return total
}

// ShouldPoll reports whether the scheduler should poll the origin at now and which trigger fired.
// Precedence: forced -> first_catchup (no prior success or attempt) -> event_based -> active window
// time_based (paced off max(lastSuccess, lastAttempt) to avoid hot retry storms) -> closed window
// background_refresh (only when explicitly configured, else (false, "closed")).
func (c *Compiled) ShouldPoll(now, lastSuccess, lastAttempt time.Time, schedule time.Duration, eventInvalidated, forced bool) (bool, string) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if forced {
		return true, TriggerForced
	}
	if lastSuccess.IsZero() && lastAttempt.IsZero() {
		return true, TriggerFirstCatchup
	}
	if eventInvalidated {
		return true, TriggerEventBased
	}
	if schedule <= 0 {
		schedule = time.Hour
	}
	if c == nil || c.IsActive(now) {
		ref := lastSuccess
		if lastAttempt.After(ref) {
			ref = lastAttempt
		}
		if ref.IsZero() || now.Sub(ref) >= schedule {
			return true, TriggerTimeBased
		}
		return false, TriggerTimeBased
	}
	// Window is closed: never hit origin unless operator explicitly configured background_refresh.
	if c.BackgroundRefresh > 0 {
		ref := lastAttempt
		if lastSuccess.After(ref) {
			ref = lastSuccess
		}
		if ref.IsZero() || now.Sub(ref) >= c.BackgroundRefresh {
			return true, TriggerBackgroundRefresh
		}
	}
	return false, TriggerClosed
}

// EvalInput holds the observed state for one module or path to evaluate freshness deterministically.
type EvalInput struct {
	Now                 time.Time
	Schedule            time.Duration
	FreshAsOf           time.Time
	ChangedSince        time.Time
	VersionCapturedAt   time.Time // creation time of the latest stored version (v1 silence baseline)
	SourceAsOf          time.Time // publisher date; future dates fail closed to nil SourceAge
	KnowableAt          time.Time // earliest point-in-time date; future dates fail closed to nil KnowableAge
	InvalidatedAt       time.Time
	InvalidatedBy       string
	EventSeq            uint64
	LastAttempt         time.Time
	ConsecutiveFailures int
	HasErrors           bool
	Forced              bool
}

// EvalResult is the deterministic freshness verdict and exact numeric ages for Graphula export.
type EvalResult struct {
	ActiveNow    bool
	Tier         string // fresh | stale_held | missing
	Stale        bool   // backward-compatible boolean (respects fail-closed default unless bit 3 opt-in)
	StaleByTime  bool
	StaleByEvent bool
	Silent       bool
	TriggerMode  string
	ShouldPoll   bool
	FreshAge     *time.Duration
	ActiveAge    *time.Duration
	SourceAge    *time.Duration
	KnowableAge  *time.Duration
	PackedMask   uint64
}

// Evaluate computes built-in freshness tiers, event invalidation, silence, and numeric ages.
// Safe to call on a nil *Compiled receiver (behaves as an always-open UTC window with default thresholds).
func (c *Compiled) Evaluate(in EvalInput) EvalResult {
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var mask uint64
	var freshFor, holdFor, expectedCadence time.Duration
	silenceFactor := DefaultSilenceFac
	if c != nil {
		mask = c.Mask
		freshFor = c.FreshFor
		holdFor = c.HoldFor
		expectedCadence = c.ExpectedCadence
		if c.SilenceFactor >= 1.0 && !math.IsNaN(c.SilenceFactor) && !math.IsInf(c.SilenceFactor, 0) {
			silenceFactor = c.SilenceFactor
		}
	}

	activeNow := c.IsActive(now)
	staleByEvent := !in.InvalidatedAt.IsZero() && (in.FreshAsOf.IsZero() || in.InvalidatedAt.After(in.FreshAsOf))
	shouldPoll, trig := c.ShouldPoll(now, in.FreshAsOf, in.LastAttempt, in.Schedule, staleByEvent, in.Forced)

	res := EvalResult{
		ActiveNow:    activeNow,
		StaleByEvent: staleByEvent,
		TriggerMode:  trig,
		ShouldPoll:   shouldPoll,
		PackedMask:   mask,
	}

	// Future publisher/knowable timestamps fail closed to nil (unobserved) rather than clamping to 0.
	if !in.SourceAsOf.IsZero() && !now.Before(in.SourceAsOf) {
		d := now.Sub(in.SourceAsOf)
		res.SourceAge = &d
	}
	if !in.KnowableAt.IsZero() && !now.Before(in.KnowableAt) {
		d := now.Sub(in.KnowableAt)
		res.KnowableAge = &d
	}

	if in.FreshAsOf.IsZero() {
		res.Tier = TierMissing
		res.Stale = true
		res.StaleByTime = true
		return res
	}

	freshAge := max(time.Duration(0), now.Sub(in.FreshAsOf))
	activeAge := c.ActiveElapsed(in.FreshAsOf, now)
	res.FreshAge = &freshAge
	res.ActiveAge = &activeAge

	if freshFor <= 0 {
		freshFor = in.Schedule
	}
	if freshFor <= 0 {
		freshFor = time.Hour
	}
	if holdFor < freshFor {
		holdFor = freshFor
	}

	res.StaleByTime = activeAge > freshFor
	switch {
	case !res.StaleByTime && !staleByEvent:
		res.Tier = TierFresh
	case activeAge <= holdFor:
		res.Tier = TierStaleHeld
	default:
		res.Tier = TierMissing
	}

	// Backward-compatible fail-closed stale rule: errors force stale=true and TierMissing
	// unless opt-in bit 3 (HoldOnTransientError) is set.
	if in.HasErrors || in.ConsecutiveFailures > 0 {
		if c.HoldOnTransientError() && !res.StaleByTime && !staleByEvent {
			res.Tier = TierStaleHeld
			res.Stale = false
		} else {
			res.Stale = true
			if !c.HoldOnTransientError() || res.Tier == TierFresh {
				res.Tier = TierMissing
			}
		}
	} else {
		res.Stale = res.StaleByTime || staleByEvent
	}

	// Silence is explicitly separate from stale: healthy source unchanged past expected_cadence * factor.
	// Uses ChangedSince -> VersionCapturedAt (handles v1 modules across 304 polls) -> KnowableAt;
	// never falls back to FreshAsOf (which resets on every unchanged poll).
	if expectedCadence > 0 && !in.HasErrors && in.ConsecutiveFailures == 0 {
		ref := in.ChangedSince
		if ref.IsZero() {
			ref = in.VersionCapturedAt
		}
		if ref.IsZero() {
			ref = in.KnowableAt
		}
		if !ref.IsZero() {
			limitF := float64(expectedCadence) * silenceFactor
			if limitF > 0 && limitF < float64(math.MaxInt64) {
				if c.ActiveElapsed(ref, now) > time.Duration(limitF) {
					res.Silent = true
				}
			}
		}
	}
	return res
}
