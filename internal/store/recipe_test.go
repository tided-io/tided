package store

import (
	"testing"
	"time"
)

func TestRecordAndResetRecipe(t *testing.T) {
	t.Setenv("TIDED_HOME", t.TempDir())
	mod := Module{
		Project:            "demo",
		Name:               "spa",
		Source:             "https://example.com/app",
		Schedule:           "1h",
		Shape:              "page",
		FallbackDrivers:    []string{"cdp", "playwright", "cdp"},
		FallbackRenderWait: "2s",
		WaitSelector:       "#app-ready",
		MinContentBytes:    256,
	}
	if err := Add(mod); err != nil {
		t.Fatalf("Add: %v", err)
	}
	gotMod, err := Get("demo", "spa")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(gotMod.FallbackDrivers) != 2 || gotMod.FallbackDrivers[0] != "cdp" || gotMod.FallbackDrivers[1] != "playwright" {
		t.Fatalf("expected deduplicated fallback_drivers [cdp playwright], got %v", gotMod.FallbackDrivers)
	}

	r := FetchRecipe{
		Driver:        "cdp",
		RenderWait:    "2s",
		WaitSelector:  "#app-ready",
		RequiresJS:    true,
		EscalatedFrom: "http:thin_spa_shell",
		Criteria: FetchSuccessCriteria{
			HTTPStatus:   200,
			ContentBytes: 1420,
			MinBytes:     256,
			Origin:       "escalated_retry",
		},
	}
	if err := RecordRecipe("demo", "spa", r); err != nil {
		t.Fatalf("RecordRecipe #1: %v", err)
	}
	st := GetState("demo", "spa")
	if st.Recipe == nil || st.Recipe.Driver != "cdp" || !st.Recipe.RequiresJS || st.Recipe.Criteria.ConsecutiveOK != 1 {
		t.Fatalf("unexpected recipe after #1: %+v", st.Recipe)
	}
	if st.Recipe.Criteria.VerifiedAt.IsZero() {
		t.Fatalf("expected VerifiedAt populated")
	}

	// Recording a subsequent success with the same recipe increments ConsecutiveOK and keeps EscalatedFrom.
	if err := RecordRecipe("demo", "spa", FetchRecipe{
		Driver:       "cdp",
		RenderWait:   "2s",
		WaitSelector: "#app-ready",
		Criteria: FetchSuccessCriteria{
			ContentBytes: 1500,
			VerifiedAt:   time.Now().UTC(),
			Origin:       "configured",
		},
	}); err != nil {
		t.Fatalf("RecordRecipe #2: %v", err)
	}
	st = GetState("demo", "spa")
	if st.Recipe.Criteria.ConsecutiveOK != 2 || st.Recipe.EscalatedFrom != "http:thin_spa_shell" || st.Recipe.Criteria.Origin != "escalated_retry" {
		t.Fatalf("expected sticky escalation preserved with ConsecutiveOK=2, got %+v", st.Recipe)
	}

	if err := ResetRecipe("demo", "spa"); err != nil {
		t.Fatalf("ResetRecipe: %v", err)
	}
	st = GetState("demo", "spa")
	if st.Recipe != nil {
		t.Fatalf("expected nil recipe after ResetRecipe, got %+v", st.Recipe)
	}
}
