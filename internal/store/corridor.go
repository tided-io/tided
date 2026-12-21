package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// RelocationHint records the top read-only `tided discover -mode relocate` recovery candidate
// discovered after an HTTP 404/410 failure (DR-007). TIDED never mutates tided.toml silently.
type RelocationHint struct {
	SuggestedURL   string    `json:"suggested_url"`
	Score          int       `json:"score"`
	EvidenceSHA256 string    `json:"evidence_sha256,omitempty"`
	CheckedAt      time.Time `json:"checked_at"`
}

// CorridorState stores the last observed hub/sitemap/feed digest for a module's local corridor watcher.
type CorridorState struct {
	Detector  string    `json:"detector,omitempty"`
	TargetURL string    `json:"target_url,omitempty"`
	Digest    string    `json:"digest,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitempty"`
}

// Invalidate records a causal external or corridor change-detection event on a module (DR-007).
// Setting InvalidatedAt > FreshAsOf marks the module immediately due on the next keeper sweep
// (clearing any retry backoff) and increments EventSeq monotonically.
func Invalidate(project, name, invalidatedBy string, at time.Time) (uint64, error) {
	unlock, err := lockState(project, name)
	if err != nil {
		return 0, err
	}
	defer unlock()

	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	by := strings.TrimSpace(invalidatedBy)
	if by == "" {
		by = "manual"
	}
	if len(by) > 128 {
		by = by[:128]
	}

	s := GetState(project, name)
	if !s.FreshAsOf.IsZero() && !at.After(s.FreshAsOf) {
		at = s.FreshAsOf.Add(time.Nanosecond)
	}
	s.InvalidatedAt = at
	s.InvalidatedBy = by
	s.EventSeq++
	s.NextAttempt = time.Time{}
	if err := putState(project, name, s); err != nil {
		return 0, fmt.Errorf("persist invalidation: %w", err)
	}
	return s.EventSeq, nil
}

// SetRelocationHint persists (or clears when hint == nil) the latest 404/410 relocation candidate.
func SetRelocationHint(project, name string, hint *RelocationHint) error {
	unlock, err := lockState(project, name)
	if err != nil {
		return err
	}
	defer unlock()

	s := GetState(project, name)
	s.RelocationHint = hint
	return putState(project, name, s)
}

// GetCorridorState returns the last local corridor observation for a module.
func GetCorridorState(project, name string) CorridorState {
	if ValidateIdent(project) != nil || ValidateIdent(name) != nil {
		return CorridorState{}
	}
	var cs CorridorState
	_ = readJSON(filepath.Join(moduleDir(project, name), "corridor.json"), &cs)
	return cs
}

// PutCorridorState atomically stores the latest local corridor baseline digest for a module.
func PutCorridorState(project, name string, cs CorridorState) error {
	unlock, err := lockState(project, name)
	if err != nil {
		return err
	}
	defer unlock()
	return writeJSON(filepath.Join(moduleDir(project, name), "corridor.json"), cs)
}
