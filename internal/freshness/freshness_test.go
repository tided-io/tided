package freshness

import (
	"math"
	"testing"
	"time"
)

func TestPacked63BitUSMarketMaskAndActiveElapsed(t *testing.T) {
	cfg := &Config{
		Preset:   "us-market",
		Closed:   []string{"2026-12-25"},
		FreshFor: "2h",
		HoldFor:  "16h",
	}
	c, err := Compile(cfg, 15*time.Minute)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if c.Mask&SignBitReserved != 0 {
		t.Fatalf("bit 63 must remain 0, got mask=%064b", c.Mask)
	}
	if !c.WindowEnabled() {
		t.Fatal("expected window enabled")
	}
	// US Market: Mon-Fri 09:30-16:00 = 13 half-hour slots = 6h30m per open day.
	if got := c.ActiveDayDuration(); got != 6*time.Hour+30*time.Minute {
		t.Fatalf("ActiveDayDuration = %s, want 6h30m", got)
	}

	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// Friday 2026-12-18 15:30 ET -> Monday 2026-12-21 10:00 ET:
	// 30m Friday afternoon + 0m weekend + 30m Monday morning = exactly 1h active time.
	fri := time.Date(2026, 12, 18, 15, 30, 0, 0, ny)
	sat := time.Date(2026, 12, 19, 14, 0, 0, 0, ny)
	mon := time.Date(2026, 12, 21, 10, 0, 0, 0, ny)

	if !c.IsActive(fri) || c.IsActive(sat) || !c.IsActive(mon) {
		t.Fatalf("active checks wrong: fri=%v sat=%v mon=%v", c.IsActive(fri), c.IsActive(sat), c.IsActive(mon))
	}
	if got := c.ActiveElapsed(fri, mon); got != time.Hour {
		t.Fatalf("ActiveElapsed(Fri 15:30 -> Mon 10:00) = %s, want 1h", got)
	}

	// Multi-day span covering full middle weekdays (Mon 15:00 -> Thu 10:30 = 1h Mon + 6h30m Tue + 6h30m Wed + 1h Thu = 15h).
	monLate := time.Date(2026, 12, 14, 15, 0, 0, 0, ny)
	thuMid := time.Date(2026, 12, 17, 10, 30, 0, 0, ny)
	if got := c.ActiveElapsed(monLate, thuMid); got != 15*time.Hour {
		t.Fatalf("ActiveElapsed(Mon 15:00 -> Thu 10:30) = %s, want 15h", got)
	}

	// Holiday closed date: Friday 2026-12-25 12:00 ET must be closed.
	xmas := time.Date(2026, 12, 25, 12, 0, 0, 0, ny)
	if c.IsActive(xmas) {
		t.Fatal("expected holiday 2026-12-25 to be closed")
	}
	// Thursday 15:30 -> Monday 10:00 across Christmas Friday = 1h active time.
	thu := time.Date(2026, 12, 24, 15, 30, 0, 0, ny)
	monAfter := time.Date(2026, 12, 28, 10, 0, 0, 0, ny)
	if got := c.ActiveElapsed(thu, monAfter); got != time.Hour {
		t.Fatalf("ActiveElapsed across holiday = %s, want 1h", got)
	}

	// Direct packed_mask round-trip must reproduce identical active behavior.
	c2, err := Compile(&Config{Timezone: "America/New_York", PackedMask: c.Mask}, 15*time.Minute)
	if err != nil {
		t.Fatalf("round-trip packed_mask: %v", err)
	}
	if c2.ActiveDayDuration() != c.ActiveDayDuration() || c2.IsActive(sat) || !c2.IsActive(fri) {
		t.Fatalf("packed_mask round-trip mismatch")
	}
}

func TestActiveElapsedDSTAndSubSecond(t *testing.T) {
	// 1. New York fall-back (2026-11-01 02:00 EDT -> 01:00 EST, 25-hour day).
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	cNY, err := Compile(&Config{
		Timezone: "America/New_York",
		Days:     []string{"Sun", "Mon"},
		Hours:    []string{"00:00-04:00"},
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// 01:30 EDT = 05:30 UTC; 01:15 EST = 06:15 UTC (wall elapsed = 45m).
	fbFrom := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC).In(ny)
	fbTo := time.Date(2026, 11, 1, 6, 15, 0, 0, time.UTC).In(ny)
	if got := cNY.ActiveElapsed(fbFrom, fbTo); got != 45*time.Minute {
		t.Fatalf("fall-back 01:30 EDT -> 01:15 EST = %s, want 45m", got)
	}
	// 01:30 EDT = 05:30 UTC; 01:45 EST = 06:45 UTC (wall elapsed = 1h15m).
	fbTo2 := time.Date(2026, 11, 1, 6, 45, 0, 0, time.UTC).In(ny)
	if got := cNY.ActiveElapsed(fbFrom, fbTo2); got != 75*time.Minute {
		t.Fatalf("fall-back 01:30 EDT -> 01:45 EST = %s, want 1h15m", got)
	}

	// 2. New York spring-forward (2026-03-08 02:00 EST -> 03:00 EDT, 23-hour day).
	// 01:30 EST = 06:30 UTC; 03:30 EDT = 07:30 UTC (wall elapsed = 1h; 02:00-03:00 does not exist).
	sfFrom := time.Date(2026, 3, 8, 6, 30, 0, 0, time.UTC).In(ny)
	sfTo := time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC).In(ny)
	if got := cNY.ActiveElapsed(sfFrom, sfTo); got != time.Hour {
		t.Fatalf("spring-forward 01:30 EST -> 03:30 EDT = %s, want 1h", got)
	}
	// Multi-day across spring-forward: full 00:00-04:00 Sunday has only 3 active hours, not 4.
	sfStart := time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC).In(ny) // 00:00 EST
	sfNext := time.Date(2026, 3, 9, 5, 0, 0, 0, time.UTC).In(ny)  // Mon 01:00 EDT
	if got := cNY.ActiveElapsed(sfStart, sfNext); got != 4*time.Hour {
		t.Fatalf("spring-forward Sun 00:00 EST -> Mon 01:00 EDT = %s, want 4h (3h Sun + 1h Mon)", got)
	}

	// 3. Havana midnight spring-forward (2026-03-08 00:00 CST -> 01:00 CDT at 05:00 UTC).
	havana, err := time.LoadLocation("America/Havana")
	if err != nil {
		t.Fatal(err)
	}
	cHav, err := Compile(&Config{
		Timezone: "America/Havana",
		Days:     []string{"Sat", "Sun"},
		Hours:    []string{"00:00-24:00"},
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Sat 2026-03-07 23:00 CST (04:00 UTC) -> Sun 2026-03-08 02:00 CDT (06:00 UTC) = 2h wall time.
	hFrom := time.Date(2026, 3, 8, 4, 0, 0, 0, time.UTC).In(havana)
	hTo := time.Date(2026, 3, 8, 6, 0, 0, 0, time.UTC).In(havana)
	if got := cHav.ActiveElapsed(hFrom, hTo); got != 2*time.Hour {
		t.Fatalf("Havana midnight spring-forward = %s, want 2h", got)
	}

	// 4. Sub-second precision invariant: 0 <= ActiveElapsed(from, to) <= to.Sub(from).
	cUTC, err := Compile(&Config{
		Timezone: "UTC",
		Days:     []string{"Mon"},
		Hours:    []string{"10:00-11:00"},
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 12, 21, 10, 0, 0, 900_000_000, time.UTC)
	t2 := time.Date(2026, 12, 21, 10, 0, 1, 100_000_000, time.UTC)
	if got := cUTC.ActiveElapsed(t1, t2); got != 200*time.Millisecond {
		t.Fatalf("sub-second cross-second = %s, want 200ms", got)
	}
	t3 := time.Date(2026, 12, 21, 10, 0, 0, 100_000_000, time.UTC)
	t4 := time.Date(2026, 12, 21, 10, 0, 0, 900_000_000, time.UTC)
	if got := cUTC.ActiveElapsed(t3, t4); got != 800*time.Millisecond {
		t.Fatalf("sub-second intra-second = %s, want 800ms", got)
	}
}

func TestExactSecondRangeOverlappingCoalesced(t *testing.T) {
	c, err := Compile(&Config{
		Timezone: "UTC",
		Days:     []string{"Mon", "Tue"},
		Hours:    []string{"09:45-10:45", "09:15-10:15", "09:15-10:15"},
	}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.ActiveDayDuration(); got != 90*time.Minute {
		t.Fatalf("coalesced ActiveDayDuration = %s, want 1h30m", got)
	}
	from := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)
	if got := c.ActiveElapsed(from, to); got != 90*time.Minute {
		t.Fatalf("coalesced ActiveElapsed = %s, want 1h30m", got)
	}
	// Multi-day exact-range span: Mon 09:45 -> Tue 10:15 = 60m Mon + 60m Tue = 2h.
	mFrom := time.Date(2026, 12, 21, 9, 45, 0, 0, time.UTC)
	tTo := time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC)
	if got := c.ActiveElapsed(mFrom, tTo); got != 2*time.Hour {
		t.Fatalf("multi-day exact ActiveElapsed = %s, want 2h", got)
	}

	// Adjacent quarter-hour intervals coalescing to exact half-hour boundary stay on ResHalfHour bitmask.
	cAligned, err := Compile(&Config{
		Timezone: "UTC",
		Days:     []string{"Mon"},
		Hours:    []string{"09:00-09:15", "09:15-09:30"},
	}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if (cAligned.Mask&FlagResMask)>>FlagResShift != ResHalfHour || len(cAligned.ExactRanges) != 0 {
		t.Fatalf("expected coalesced 09:00-09:30 to use pure half-hour bitmask, got res=%d ranges=%v", (cAligned.Mask&FlagResMask)>>FlagResShift, cAligned.ExactRanges)
	}
}

func TestHighFrequencyScheduleRetryPacingAndBackgroundRefresh(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	// 1-second schedule inside active window + NO background_refresh off-hours.
	cNoBg, err := Compile(&Config{Preset: "us-market"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	openT := time.Date(2026, 12, 18, 10, 0, 2, 0, ny)
	lastT := openT.Add(-time.Second)
	if due, trig := cNoBg.ShouldPoll(openT, lastT, lastT, time.Second, false, false); !due || trig != TriggerTimeBased {
		t.Fatalf("1s active schedule failed: due=%v trig=%s", due, trig)
	}
	// Retry pacing: if lastSuccess was 10m ago but a failed attempt happened 2s ago on a 1m schedule, do not hot-loop.
	if due, trig := cNoBg.ShouldPoll(openT, openT.Add(-10*time.Minute), openT.Add(-2*time.Second), time.Minute, false, false); due || trig != TriggerTimeBased {
		t.Fatalf("active retry storm regression: due=%v trig=%s", due, trig)
	}
	satT := time.Date(2026, 12, 19, 14, 0, 0, 0, ny)
	if due, trig := cNoBg.ShouldPoll(satT, openT, openT, time.Second, false, false); due || trig != TriggerClosed {
		t.Fatalf("closed window without background_refresh must not poll: due=%v trig=%s", due, trig)
	}

	// With background_refresh = 6h, closed window polls only after 6h.
	cBg, err := Compile(&Config{Preset: "us-market", BackgroundRefresh: "6h"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if due, trig := cBg.ShouldPoll(satT, satT.Add(-2*time.Hour), satT.Add(-2*time.Hour), time.Second, false, false); due || trig != TriggerClosed {
		t.Fatalf("background_refresh fired early: due=%v trig=%s", due, trig)
	}
	if due, trig := cBg.ShouldPoll(satT, satT.Add(-7*time.Hour), satT.Add(-7*time.Hour), time.Second, false, false); !due || trig != TriggerBackgroundRefresh {
		t.Fatalf("background_refresh did not fire after 7h: due=%v trig=%s", due, trig)
	}
}

func TestEvaluateErrorTierFailClosedVsHoldTransient(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	cStrict, err := Compile(&Config{FreshFor: "2h", HoldFor: "6h"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Default fail-closed (bit 3 OFF): errors force Stale=true AND Tier=missing (never Tier=fresh!).
	strictErr := cStrict.Evaluate(EvalInput{
		Now:       now,
		Schedule:  time.Hour,
		FreshAsOf: now.Add(-10 * time.Minute),
		HasErrors: true,
	})
	if !strictErr.Stale || strictErr.Tier != TierMissing {
		t.Fatalf("fail-closed error must yield Stale=true Tier=missing, got %+v", strictErr)
	}

	cHold, err := Compile(&Config{FreshFor: "2h", HoldFor: "6h", HoldOnTransientError: true, AllowFallbackMirror: true}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !cHold.HoldOnTransientError() || !cHold.AllowFallbackMirror() {
		t.Fatalf("expected option flags bit 3 and bit 4 set, mask=%064b", cHold.Mask)
	}
	// Opt-in bit 3 ON within fresh_for: Tier=stale_held, Stale=false.
	heldWithin := cHold.Evaluate(EvalInput{
		Now:       now,
		Schedule:  time.Hour,
		FreshAsOf: now.Add(-10 * time.Minute),
		HasErrors: true,
	})
	if heldWithin.Stale || heldWithin.Tier != TierStaleHeld {
		t.Fatalf("bit 3 within fresh_for must yield Stale=false Tier=stale_held, got %+v", heldWithin)
	}
	// Opt-in bit 3 ON past fresh_for but within hold_for: Tier=stale_held, Stale=true.
	heldPastFresh := cHold.Evaluate(EvalInput{
		Now:       now,
		Schedule:  time.Hour,
		FreshAsOf: now.Add(-3 * time.Hour),
		HasErrors: true,
	})
	if !heldPastFresh.Stale || heldPastFresh.Tier != TierStaleHeld {
		t.Fatalf("bit 3 within hold_for must yield Stale=true Tier=stale_held, got %+v", heldPastFresh)
	}
	// Past hold_for: Tier=missing, Stale=true.
	pastHold := cHold.Evaluate(EvalInput{
		Now:       now,
		Schedule:  time.Hour,
		FreshAsOf: now.Add(-7 * time.Hour),
		HasErrors: true,
	})
	if !pastHold.Stale || pastHold.Tier != TierMissing {
		t.Fatalf("past hold_for must yield Stale=true Tier=missing, got %+v", pastHold)
	}
}

func TestEventBasedInvalidationV1SilenceAndClockSkew(t *testing.T) {
	c, err := Compile(&Config{
		FreshFor:        "2h",
		HoldFor:         "6h",
		ExpectedCadence: "1h",
		SilenceFactor:   2.0,
	}, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)

	// 1. Fresh by clock (5m ago), invalidated by corridor event 1m ago -> stale_by_event.
	ev := c.Evaluate(EvalInput{
		Now:           now,
		Schedule:      15 * time.Minute,
		FreshAsOf:     now.Add(-5 * time.Minute),
		ChangedSince:  now.Add(-5 * time.Minute),
		InvalidatedAt: now.Add(-1 * time.Minute),
		InvalidatedBy: "edge:sitemap.xml",
		EventSeq:      42,
	})
	if !ev.StaleByEvent || ev.StaleByTime || !ev.Stale || ev.TriggerMode != TriggerEventBased || !ev.ShouldPoll {
		t.Fatalf("event invalidation wrong: %+v", ev)
	}

	// 2. Equal timestamps (InvalidatedAt == FreshAsOf) clear stale_by_event strictly (invariant is >).
	eq := c.Evaluate(EvalInput{
		Now:           now,
		Schedule:      15 * time.Minute,
		FreshAsOf:     now.Add(-1 * time.Minute),
		InvalidatedAt: now.Add(-1 * time.Minute),
	})
	if eq.StaleByEvent || eq.Stale || eq.Tier != TierFresh {
		t.Fatalf("InvalidatedAt == FreshAsOf must clear stale_by_event: %+v", eq)
	}

	// 3. v1 module with ChangedSince zero, FreshAsOf refreshed 5m ago by HTTP 304, VersionCapturedAt 3h ago -> Silent=true, Stale=false.
	silV1 := c.Evaluate(EvalInput{
		Now:               now,
		Schedule:          15 * time.Minute,
		FreshAsOf:         now.Add(-5 * time.Minute),
		VersionCapturedAt: now.Add(-3 * time.Hour),
	})
	if !silV1.Silent || silV1.Stale || silV1.Tier != TierFresh {
		t.Fatalf("v1 silence must trigger from VersionCapturedAt even across 304 polls: %+v", silV1)
	}

	// 4. Future SourceAsOf/KnowableAt fail closed to nil ages; valid past SourceAsOf/KnowableAt report exact ages.
	skew := c.Evaluate(EvalInput{
		Now:        now,
		Schedule:   15 * time.Minute,
		FreshAsOf:  now.Add(10 * time.Second), // future fresh_as_of clamps to 0
		SourceAsOf: now.Add(time.Hour),        // future publisher date -> nil
		KnowableAt: now.Add(-30 * time.Minute),
	})
	if skew.FreshAge == nil || *skew.FreshAge != 0 {
		t.Fatalf("future FreshAsOf should clamp FreshAge to 0, got %v", skew.FreshAge)
	}
	if skew.SourceAge != nil {
		t.Fatalf("future SourceAsOf must fail closed to nil, got %v", *skew.SourceAge)
	}
	if skew.KnowableAge == nil || *skew.KnowableAge != 30*time.Minute {
		t.Fatalf("past KnowableAt age = %v, want 30m", skew.KnowableAge)
	}
}

func TestCompileValidationEdgesAndNilSafety(t *testing.T) {
	badConfigs := []struct {
		name string
		cfg  *Config
	}{
		{"bit63", &Config{PackedMask: SignBitReserved | FlagEnabled}},
		{"reserved_bits_5_7", &Config{PackedMask: FlagEnabled | (1 << 5)}},
		{"raw_res_exact", &Config{PackedMask: FlagEnabled | (ResExactRange << FlagResShift)}},
		{"raw_res_quarter", &Config{PackedMask: FlagEnabled | (ResQuarterHour << FlagResShift)}},
		{"bits_without_enabled", &Config{PackedMask: MonFriMask << WeekdayShift}},
		{"packed_plus_days", &Config{PackedMask: FlagEnabled | (MonFriMask << WeekdayShift) | (AllHalfHoursMask << SlotShift), Days: []string{"Mon"}}},
		{"packed_plus_preset", &Config{Preset: "us-market", PackedMask: FlagEnabled | (MonFriMask << WeekdayShift) | (AllHalfHoursMask << SlotShift)}},
		{"silence_nan", &Config{SilenceFactor: math.NaN()}},
		{"silence_pos_inf", &Config{SilenceFactor: math.Inf(1)}},
		{"silence_neg_inf", &Config{SilenceFactor: math.Inf(-1)}},
		{"silence_lt_1", &Config{SilenceFactor: 0.5}},
	}
	for _, tc := range badConfigs {
		if _, err := Compile(tc.cfg, time.Hour); err == nil {
			t.Errorf("%s: expected Compile error, got nil", tc.name)
		}
	}

	// Nil *Compiled receiver and nil Loc must never panic.
	var nilComp *Compiled
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ev := nilComp.Evaluate(EvalInput{Now: now, FreshAsOf: now.Add(-10 * time.Minute), Schedule: 0})
	if ev.Tier != TierFresh || ev.Stale || !ev.ActiveNow {
		t.Fatalf("nil *Compiled Evaluate failed: %+v", ev)
	}
	manual := &Compiled{Mask: FlagEnabled | (AllWeekdaysMask << WeekdayShift) | (AllHalfHoursMask << SlotShift)}
	if !manual.IsActive(now) || manual.ActiveElapsed(now.Add(-time.Minute), now) != time.Minute {
		t.Fatalf("nil Loc compiled struct did not default cleanly to UTC")
	}
}

func TestExactSecondRangeWindow(t *testing.T) {
	c, err := Compile(&Config{
		Timezone: "UTC",
		Days:     []string{"Mon"},
		Hours:    []string{"09:31:15-09:31:45"},
	}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	monIn := time.Date(2026, 12, 21, 9, 31, 30, 0, time.UTC)
	monOut := time.Date(2026, 12, 21, 9, 31, 50, 0, time.UTC)
	if !c.IsActive(monIn) || c.IsActive(monOut) {
		t.Fatalf("exact second range mismatch: in=%v out=%v", c.IsActive(monIn), c.IsActive(monOut))
	}
	if got := c.ActiveDayDuration(); got != 30*time.Second {
		t.Fatalf("ActiveDayDuration = %s, want 30s", got)
	}
}
