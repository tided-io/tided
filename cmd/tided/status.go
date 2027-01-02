package main

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/tided-io/tided/internal/store"
)

// StatusEntry is the deterministic per-module JSON record emitted by `tided status -json`.
type StatusEntry struct {
	Project         string                `json:"project"`
	Name            string                `json:"name"`
	Source          string                `json:"source"`
	URI             string                `json:"uri"`
	Shape           string                `json:"shape"`
	Schedule        string                `json:"schedule"`
	Versions        int                   `json:"versions"`
	FreshAsOf       string                `json:"fresh_as_of"`
	ChangedSince    string                `json:"changed_since"`
	SourceAsOf      string                `json:"source_as_of,omitempty"`
	SourceAsOfBasis string                `json:"source_as_of_basis,omitempty"`
	Stale           bool                  `json:"stale"`
	LastAttempt     string                `json:"last_attempt"`
	NextAttempt     string                `json:"next_attempt"`
	ContentSHA256   string                `json:"content_sha256"`
	Bytes           int                   `json:"bytes"`
	InvalidatedAt   string                `json:"invalidated_at,omitempty"`
	InvalidatedBy   string                `json:"invalidated_by,omitempty"`
	EventSeq        uint64                `json:"event_seq,omitempty"`
	RelocationHint  *store.RelocationHint `json:"relocation_hint,omitempty"`
	Recipe          *store.FetchRecipe    `json:"recipe,omitempty"`
	RobotsPolicy    string                `json:"robots_policy,omitempty"`
	Errors          []string              `json:"errors"`
}

func fmtStatusTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func collectStatus(scope string) ([]StatusEntry, error) {
	mods, err := store.List(scope)
	if err != nil {
		return nil, err
	}
	entries := make([]StatusEntry, 0, len(mods))
	for _, m := range mods {
		st := store.GetState(m.Project, m.Name)
		sha, size, _ := store.LatestMeta(m.Project, m.Name)
		errs := st.Errors
		if errs == nil {
			errs = []string{}
		}
		entries = append(entries, StatusEntry{
			Project:         m.Project,
			Name:            m.Name,
			Source:          m.Source,
			URI:             "tided://" + m.Project + "/" + m.Name + "/" + store.Path,
			Shape:           m.Shape,
			Schedule:        m.Schedule,
			Versions:        st.Versions,
			FreshAsOf:       fmtStatusTime(st.FreshAsOf),
			ChangedSince:    fmtStatusTime(st.ChangedSince),
			SourceAsOf:      fmtStatusTime(st.SourceAsOf),
			SourceAsOfBasis: st.SourceAsOfBasis,
			Stale:           store.Stale(m, st),
			LastAttempt:     fmtStatusTime(st.LastAttempt),
			NextAttempt:     fmtStatusTime(st.NextAttempt),
			ContentSHA256:   sha,
			Bytes:           size,
			InvalidatedAt:   fmtStatusTime(st.InvalidatedAt),
			InvalidatedBy:   st.InvalidatedBy,
			EventSeq:        st.EventSeq,
			RelocationHint:  st.RelocationHint,
			Recipe:          st.Recipe,
			RobotsPolicy:    st.RobotsPolicy,
			Errors:          errs,
		})
	}
	return entries, nil
}

func formatStatusJSON(scope string) ([]byte, error) {
	entries, err := collectStatus(scope)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(entries); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
