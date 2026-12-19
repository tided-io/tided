package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Files loads one complete version with a byte ceiling and verifies its blobs.
// The news writer holds LockModule across this read and the following refresh.
func Files(project, name string, maxBytes int) ([]File, error) {
	idx, dir, err := loadIndex(project, name)
	if err != nil || idx == nil {
		return nil, err
	}
	if len(idx.Paths) > 4096 {
		return nil, errors.New("snapshot has too many paths")
	}
	var out []File
	remaining := maxBytes
	for path, e := range idx.Paths {
		decoded, err := hex.DecodeString(e.SHA256)
		if err != nil || len(decoded) != sha256.Size || e.Bytes < 0 || e.Bytes > remaining {
			return nil, errors.New("snapshot index invalid or exceeds byte limit")
		}
		f, err := os.Open(filepath.Join(dir, "blobs", e.SHA256))
		if err != nil {
			return nil, err
		}
		b, readErr := io.ReadAll(io.LimitReader(f, int64(e.Bytes)+1))
		closeErr := f.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(b)
		if len(b) != e.Bytes || hex.EncodeToString(sum[:]) != e.SHA256 {
			return nil, fmt.Errorf("snapshot blob integrity check failed: %s", path)
		}
		remaining -= len(b)
		out = append(out, File{Path: path, Content: b, MIMEType: e.MIMEType})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// RecordDeferredAttempt preserves the last successful version and persists retry timing.
func RecordDeferredAttempt(project, name string, failure error, next time.Time) error {
	s := GetState(project, name)
	s.LastAttempt = time.Now().UTC()
	s.NextAttempt = next.UTC()
	s.Errors = append(s.Errors, s.LastAttempt.Format(time.RFC3339)+" "+failure.Error())
	if len(s.Errors) > 5 {
		s.Errors = s.Errors[len(s.Errors)-5:]
	}
	return putState(project, name, s)
}

// PruneNews keeps two complete keeper snapshots. Article revision history is already
// bounded inside each snapshot; news ignores keep_versions (see retention.go).
func PruneNews(project, name string) error {
	m, err := Get(project, name)
	if err != nil {
		return err
	}
	if m.Shape != "news" {
		return errors.New("news pruning requires a news module")
	}
	return pruneVersions(project, name, newsKeepVersions)
}
