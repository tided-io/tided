package policy

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tided-io/tided/internal/freshness"
	"github.com/tided-io/tided/internal/manifest"
	"github.com/tided-io/tided/internal/store"
)

func TestFreshnessManifestNegativeAndFolderSchedule(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())

	// 1. Unknown [module.freshness] key must fail closed.
	badDir := t.TempDir()
	unknownPath := filepath.Join(badDir, "unknown.toml")
	if err := os.WriteFile(unknownPath, []byte(`
[project]
name = "badproj"
[[module]]
name = "m1"
source = "https://example.invalid/a"
[module.freshness]
background_refersh = "6h"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.Load(unknownPath); err == nil || !strings.Contains(err.Error(), "unknown freshness option") {
		t.Fatalf("expected unknown freshness option error, got %v", err)
	}

	// 2. TOML nan silence_factor must fail closed at manifest.Load.
	nanPath := filepath.Join(badDir, "nan.toml")
	if err := os.WriteFile(nanPath, []byte(`
[project]
name = "badproj"
[[module]]
name = "m1"
source = "https://example.invalid/a"
[module.freshness]
silence_factor = nan
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.Load(nanPath); err == nil {
		t.Fatal("expected TOML silence_factor=nan to fail manifest.Load")
	}

	// 3. shape=folder with omitted schedule rewrites default schedule to 10s BEFORE validating hold_for=30s.
	folderSrc := filepath.Join(badDir, "docs")
	if err := os.MkdirAll(folderSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	folderPath := filepath.Join(badDir, "folder.toml")
	if err := os.WriteFile(folderPath, []byte(`
[project]
name = "foldproj"
[[module]]
name = "docs"
source = "docs"
shape = "folder"
[module.freshness]
hold_for = "30s"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := manifest.Load(folderPath); err != nil {
		t.Fatalf("shape=folder with hold_for=30s should succeed after 10s schedule default: %v", err)
	}

	// 4. store.Add must also reject invalid freshness configs (including NaN).
	if err := store.Add(store.Module{
		Project:   "badproj",
		Name:      "m2",
		Source:    "https://example.invalid/b",
		Schedule:  "1h",
		Shape:     "page",
		Freshness: &freshness.Config{SilenceFactor: math.NaN()},
	}); err == nil {
		t.Fatal("expected store.Add to reject NaN silence_factor")
	}
}

func TestFreshnessRulesCSVKeysMatchFeatures(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	m := store.Module{
		Project:  "csvproj",
		Name:     "m1",
		Source:   "https://example.invalid/x",
		Schedule: "15m",
		Shape:    "page",
	}
	if err := store.Add(m); err != nil {
		t.Fatal(err)
	}
	row := extractModuleAt(m, time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC))

	csvPath := filepath.Join("..", "..", "examples", "policy-gate", "freshness-rules.csv")
	b, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("read freshness-rules.csv: %v", err)
	}
	foundAxes := 0
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"# axis_x=", "# axis_y="} {
			if strings.HasPrefix(line, prefix) {
				spec := strings.TrimPrefix(line, prefix)
				key := strings.SplitN(spec, ":", 2)[0]
				if _, ok := row.Params[key]; !ok {
					t.Fatalf("freshness-rules.csv axis key %q not exported by ExtractModule", key)
				}
				foundAxes++
			}
		}
	}
	if foundAxes != 2 {
		t.Fatalf("expected 2 axes in freshness-rules.csv, found %d", foundAxes)
	}
}

func TestFreshnessManifestAndFeatureProjection(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	projDir := t.TempDir()
	tomlBody := `
[project]
name = "fproj"

[[module]]
name = "filings"
source = "https://example.invalid/filings.xml"
schedule = "15m"
shape = "feed"
[module.freshness]
preset = "us-market"
closed = ["2026-12-25"]
fresh_for = "2h"
hold_for = "16h"
background_refresh = "6h"
expected_cadence = "1h"
silence_factor = 2.0
`
	mpath := filepath.Join(projDir, "tided.toml")
	if err := os.WriteFile(mpath, []byte(tomlBody), 0o644); err != nil {
		t.Fatal(err)
	}
	mf, err := manifest.Load(mpath)
	if err != nil {
		t.Fatalf("manifest.Load: %v", err)
	}
	if _, err := mf.Apply(); err != nil {
		t.Fatalf("manifest.Apply: %v", err)
	}
	m, err := store.Get("fproj", "filings")
	if err != nil || m.Freshness == nil || m.Freshness.Preset != "us-market" {
		t.Fatalf("freshness config did not persist: %+v %v", m, err)
	}
	if _, err := store.Put("fproj", "filings", []byte("item 1\n"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	verTime, ok := store.LatestVersionTime("fproj", "filings")
	if !ok || verTime.IsZero() {
		t.Fatalf("expected LatestVersionTime after store.Put")
	}

	compExpected, err := freshness.Compile(m.Freshness, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Deterministic evaluation during open US market hours (Mon 2026-12-21 10:00 ET = 15:00 UTC).
	// Using a fresh snapshot captured right before evalNow -> fresh, active_now=true, silent=false.
	st := store.GetState("fproj", "filings")
	row := extractModuleAt(m, st.FreshAsOf.Add(10*time.Second))
	if row.Params["active_window_mask"] == nil || *row.Params["active_window_mask"] != strconv.FormatUint(compExpected.Mask, 10) {
		t.Fatalf("active_window_mask = %v, want %d", row.Params["active_window_mask"], compExpected.Mask)
	}
	if row.Params["fresh_age_s"] == nil || *row.Params["fresh_age_s"] != "10" {
		t.Fatalf("fresh_age_s = %v, want 10", row.Params["fresh_age_s"])
	}
	if row.Params["active_age_s"] == nil {
		t.Fatalf("expected active_age_s observed, got nil")
	}
	if row.Params["source_age_s"] != nil {
		t.Fatalf("unobserved source_age_s must be JSON null, got %q", *row.Params["source_age_s"])
	}
	if row.Circumstances["freshness_tier"] != freshness.TierFresh {
		t.Fatalf("expected freshness_tier=fresh, got %q", row.Circumstances["freshness_tier"])
	}
	if row.Circumstances["stale_by_event"] != "false" || row.Circumstances["silent"] != "false" {
		t.Fatalf("unexpected stale_by_event/silent: %+v", row.Circumstances)
	}
	if row.Circumstances["trigger_mode"] == "" {
		t.Fatalf("expected non-empty trigger_mode")
	}

	// Verify projection against examples/policy-gate/freshness-policy.graphula.json.
	graphPath := filepath.Join("..", "..", "examples", "policy-gate", "freshness-policy.graphula.json")
	spec, err := LoadGraphSpec(graphPath)
	if err != nil {
		t.Fatalf("LoadGraphSpec: %v", err)
	}
	proj := ProjectRow(row, spec)
	if len(proj.Params) != len(spec.Params) || len(proj.Circumstances) != len(spec.Circumstances) {
		t.Fatalf("projected key count mismatch: params=%d/%d circ=%d/%d", len(proj.Params), len(spec.Params), len(proj.Circumstances), len(spec.Circumstances))
	}
	if _, ok := proj.Params["source_age_s"]; !ok || proj.Params["source_age_s"] != nil {
		t.Fatalf("projected source_age_s must stay explicit null: %+v", proj.Params)
	}

	// Deterministic offline RunBatch check via fake stub binary so gate plumbing always runs in default go test.
	stubBin := filepath.Join(t.TempDir(), "fake-graphula")
	stubScript := "#!/bin/sh\necho '{\"total_records\":1,\"defaulted_records\":0,\"items\":[{\"id\":\"fproj/filings\",\"outputs\":{\"verdict\":{\"status\":\"unresolved\",\"missing\":\"source_age_s\"}}}]}'\n"
	if err := os.WriteFile(stubBin, []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}
	stubOut, err := RunBatch(context.Background(), GateOptions{GraphPath: graphPath, Binary: stubBin}, []FeatureRow{row})
	if err != nil || !strings.Contains(string(stubOut), "fproj/filings") {
		t.Fatalf("offline RunBatch failed: err=%v out=%s", err, stubOut)
	}

	// Optional real graphula evaluation when TIDED_REAL_GRAPHULA_BIN is provided.
	if realBin := strings.TrimSpace(os.Getenv("TIDED_REAL_GRAPHULA_BIN")); realBin != "" {
		rows := []FeatureRow{
			row, // live stored module (http_status=null, source_age_s=null -> unresolved when active, trust_off_hours when closed)
			{
				ID:            "case/first-catchup",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "missing"},
				Params:        map[string]*string{"versions": intPtr(0), "error_count": intPtr(0), "http_status": nil, "active_age_s": nil, "source_age_s": nil},
			},
			{
				ID:            "case/404-relocate",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "stale_held"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(1), "http_status": intPtr(404), "active_age_s": intPtr(60), "source_age_s": nil},
			},
			{
				ID:            "case/event-refresh",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "true", "silent": "false", "freshness_tier": "stale_held"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(30), "source_age_s": intPtr(100)},
			},
			{
				ID:            "case/hold-errored",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "missing"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(2), "http_status": intPtr(503), "active_age_s": intPtr(60), "source_age_s": intPtr(60)},
			},
			{
				ID:            "case/warn-silent",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "true", "freshness_tier": "fresh"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(60), "source_age_s": intPtr(60)},
			},
			{
				ID:            "case/off-hours-fresh",
				Circumstances: map[string]string{"active_now": "false", "stale_by_event": "false", "silent": "false", "freshness_tier": "fresh"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(60), "source_age_s": nil},
			},
			{
				ID:            "case/tier-missing-short-sla",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "missing"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(3600), "source_age_s": intPtr(3600)},
			},
			{
				ID:            "case/tier-stale-held",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "stale_held"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(3600), "source_age_s": intPtr(3600)},
			},
			{
				ID:            "case/missing-active-age",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "fresh"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": nil, "source_age_s": intPtr(60)},
			},
			{
				ID:            "case/stale-over-2h",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "fresh"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(7201), "source_age_s": intPtr(60)},
			},
			{
				ID:            "case/active-missing-source-date",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "fresh"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(300), "source_age_s": nil},
			},
			{
				ID:            "case/old-source-caveat",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "fresh"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(300), "source_age_s": intPtr(3000000)},
			},
			{
				ID:            "case/clean-trust",
				Circumstances: map[string]string{"active_now": "true", "stale_by_event": "false", "silent": "false", "freshness_tier": "fresh"},
				Params:        map[string]*string{"versions": intPtr(2), "error_count": intPtr(0), "http_status": intPtr(200), "active_age_s": intPtr(300), "source_age_s": intPtr(600)},
			},
		}
		out, err := RunBatch(context.Background(), GateOptions{
			GraphPath: graphPath,
			Binary:    realBin,
		}, rows)
		if err != nil {
			t.Fatalf("real graphula RunBatch: %v", err)
		}
		var doc struct {
			TotalRecords     int `json:"total_records"`
			DefaultedRecords int `json:"defaulted_records"`
			Items            []struct {
				ID      string `json:"id"`
				Outputs map[string]struct {
					Status  string `json:"status"`
					Sym     string `json:"sym"`
					Missing string `json:"missing"`
				} `json:"outputs"`
			} `json:"items"`
		}
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("unmarshal real graphula output: %v\n%s", err, out)
		}
		if doc.TotalRecords != len(rows) || doc.DefaultedRecords != 0 {
			t.Fatalf("unexpected real graphula summary: total=%d defaulted=%d", doc.TotalRecords, doc.DefaultedRecords)
		}
		byID := map[string]struct{ Status, Sym, Missing string }{}
		for _, r := range doc.Items {
			v := r.Outputs["verdict"]
			byID[r.ID] = struct{ Status, Sym, Missing string }{v.Status, v.Sym, v.Missing}
		}
		// Live module fproj/filings has http_status=null and source_age_s=null: must evaluate cleanly
		// without tripping on missing http_status (trust_off_hours when closed, unresolved(source_age_s) when active).
		liveGot := byID["fproj/filings"]
		if row.Circumstances["active_now"] == "false" {
			if liveGot.Sym != "trust_off_hours" {
				t.Fatalf("live fproj/filings (off-hours) got %+v, want trust_off_hours", liveGot)
			}
		} else {
			if liveGot.Status != "unresolved" || liveGot.Missing != "source_age_s" {
				t.Fatalf("live fproj/filings (active) got %+v, want unresolved(source_age_s)", liveGot)
			}
		}
		wantSyms := map[string]string{
			"case/first-catchup":          "first_catchup",
			"case/404-relocate":           "run_relocate",
			"case/event-refresh":          "refresh_event",
			"case/hold-errored":           "hold_errored",
			"case/warn-silent":            "warn_silent",
			"case/off-hours-fresh":        "trust_off_hours",
			"case/tier-missing-short-sla": "refresh_time",
			"case/tier-stale-held":        "hold_stale",
			"case/stale-over-2h":          "refresh_time",
			"case/old-source-caveat":      "trust_with_age_caveat",
			"case/clean-trust":            "trust",
		}
		for id, want := range wantSyms {
			if byID[id].Sym != want {
				t.Errorf("%s: got %+v, want sym=%q", id, byID[id], want)
			}
		}
		if byID["case/missing-active-age"].Status != "unresolved" || byID["case/missing-active-age"].Missing != "active_age_s" {
			t.Errorf("missing-active-age got %+v", byID["case/missing-active-age"])
		}
		if byID["case/active-missing-source-date"].Status != "unresolved" || byID["case/active-missing-source-date"].Missing != "source_age_s" {
			t.Errorf("active-missing-source-date got %+v", byID["case/active-missing-source-date"])
		}
	}
}
