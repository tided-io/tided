package store

import (
	"fmt"
	"strings"
	"time"
)

// FetchSuccessCriteria records verifiable evidence of why a fetch recipe succeeded for a module.
type FetchSuccessCriteria struct {
	HTTPStatus    int       `json:"http_status,omitempty"`
	ContentBytes  int       `json:"content_bytes,omitempty"`
	MinBytes      int       `json:"min_bytes,omitempty"`
	WaitSelector  string    `json:"wait_selector,omitempty"`
	VerifiedAt    time.Time `json:"verified_at,omitempty"`
	ConsecutiveOK int       `json:"consecutive_ok,omitempty"`
	Origin        string    `json:"origin,omitempty"` // "configured" | "escalated_retry" | "manual"
}

// FetchRecipe persists the verified fetch strategy for a module (best driver, JS settle wait,
// selector, and why escalation happened) so subsequent sweeps jump directly to the working
// strategy instead of repeating failing primary attempts.
type FetchRecipe struct {
	Driver        string               `json:"driver"`                   // "http" | "chrome" | external slug (e.g. "cdp", "playwright")
	Render        bool                 `json:"render,omitempty"`         // true when built-in chrome render tier is active
	RenderWait    string               `json:"render_wait,omitempty"`    // bounded Go duration (e.g. "2s")
	WaitSelector  string               `json:"wait_selector,omitempty"`  // optional CSS selector required for JS hydration
	RequiresJS    bool                 `json:"requires_js,omitempty"`    // true when plain HTTP needed JS rendering
	EscalatedFrom string               `json:"escalated_from,omitempty"` // e.g. "http:thin_spa_shell", "http:below_min_bytes"
	Criteria      FetchSuccessCriteria `json:"criteria,omitempty"`
}

// ValidateFallbackDrivers checks and deduplicates an ordered list of fallback driver names.
func ValidateFallbackDrivers(drivers []string) ([]string, error) {
	if len(drivers) == 0 {
		return nil, nil
	}
	if len(drivers) > 8 {
		return nil, fmt.Errorf("fallback_drivers has %d entries (max 8)", len(drivers))
	}
	seen := make(map[string]bool, len(drivers))
	out := make([]string, 0, len(drivers))
	for _, raw := range drivers {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if s != "http" && s != "chrome" && !driverSlugRE.MatchString(s) {
			return nil, fmt.Errorf("fallback_drivers entry %q: want http, chrome, or lowercase slug [a-z0-9_-] (1-32 chars)", raw)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}

// normalizeAndMergeRecipe validates recipe and merges it with any existing state recipe.
func normalizeAndMergeRecipe(existing *FetchRecipe, recipe FetchRecipe, now time.Time) (*FetchRecipe, error) {
	recipe.Driver = strings.TrimSpace(recipe.Driver)
	if recipe.Driver == "" {
		if recipe.Render {
			recipe.Driver = "chrome"
		} else {
			recipe.Driver = "http"
		}
	}
	if recipe.Driver != "http" && recipe.Driver != "chrome" && !driverSlugRE.MatchString(recipe.Driver) {
		return nil, fmt.Errorf("recipe driver %q: want http, chrome, or lowercase slug [a-z0-9_-] (1-32 chars)", recipe.Driver)
	}
	if recipe.RenderWait != "" {
		d, perr := time.ParseDuration(recipe.RenderWait)
		if perr != nil || d < 0 || d > 60*time.Second {
			return nil, fmt.Errorf("recipe render_wait %q: want Go duration between 0s and 60s", recipe.RenderWait)
		}
	}
	if recipe.Criteria.VerifiedAt.IsZero() {
		recipe.Criteria.VerifiedAt = now
	}
	if recipe.Criteria.WaitSelector == "" && recipe.WaitSelector != "" {
		recipe.Criteria.WaitSelector = recipe.WaitSelector
	}
	if existing != nil &&
		existing.Driver == recipe.Driver &&
		existing.Render == recipe.Render &&
		existing.RenderWait == recipe.RenderWait &&
		existing.WaitSelector == recipe.WaitSelector {
		recipe.Criteria.ConsecutiveOK = existing.Criteria.ConsecutiveOK + 1
		if recipe.EscalatedFrom == "" {
			recipe.EscalatedFrom = existing.EscalatedFrom
		}
		if !recipe.RequiresJS && existing.RequiresJS {
			recipe.RequiresJS = true
		}
		if recipe.Criteria.Origin == "" || (recipe.Criteria.Origin == "configured" && (existing.Criteria.Origin == "escalated_retry" || existing.Criteria.Origin == "manual")) {
			recipe.Criteria.Origin = existing.Criteria.Origin
		}
	} else if recipe.Criteria.ConsecutiveOK <= 0 {
		recipe.Criteria.ConsecutiveOK = 1
	}
	return &recipe, nil
}

// RecordRecipe persists or refreshes a module's verified FetchRecipe under its state lock.
// Consecutive successes on the same driver/wait/selector increment Criteria.ConsecutiveOK.
func RecordRecipe(project, name string, recipe FetchRecipe) error {
	unlock, err := lockState(project, name)
	if err != nil {
		return err
	}
	defer unlock()

	now := time.Now().UTC()
	s := GetState(project, name)
	merged, err := normalizeAndMergeRecipe(s.Recipe, recipe, now)
	if err != nil {
		return err
	}
	s.Recipe = merged
	return putState(project, name, s)
}

// ResetRecipe clears any learned or pinned FetchRecipe so subsequent fetches use the manifest defaults.
func ResetRecipe(project, name string) error {
	unlock, err := lockState(project, name)
	if err != nil {
		return err
	}
	defer unlock()

	s := GetState(project, name)
	s.Recipe = nil
	return putState(project, name, s)
}
