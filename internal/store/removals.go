package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// RemovalSchema identifies one deterministic removal event in removals.jsonl (R-58).
	RemovalSchema         = "tided.removal/v1"
	maxRemovalsPerVersion = 200
	maxStoredRemovalLines = 2000
)

// RemovalRecord records one path or structured item removed between consecutive versions (R-58).
type RemovalRecord struct {
	Schema     string `json:"schema"`
	Project    string `json:"project"`
	Module     string `json:"module"`
	Version    int    `json:"version"`
	DetectedAt string `json:"detected_at"`
	Kind       string `json:"kind"` // "path" | "link" | "feed_item" | "json_key" | "csv_row"
	Item       string `json:"item"`
	// RobotsPolicy is "operator_opt_out" when the version the item was removed from had been
	// fetched with a robots.txt check skipped (DR-011): the item is text collected that way.
	RobotsPolicy string `json:"robots_policy,omitempty"`
}

func removalsFilePath(project, name string) string {
	return filepath.Join(moduleDir(project, name), "removals.jsonl")
}

// recordRemovalsLocked detects deterministic path and structured-item removals between prev
// and next snapshots and appends bounded JSONL records to <moduleDir>/removals.jsonl.
func recordRemovalsLocked(project, name string, version int, detectedAt time.Time, prevDir string, prev *index, nextIdx index, nextBlobs map[string][]byte) {
	if prev == nil {
		return
	}
	var records []RemovalRecord
	ts := detectedAt.UTC().Format(time.RFC3339)
	policy := cleanRobotsPolicy(prev.RobotsPolicy)

	// 1. Removed stored paths (pages, folder, package, etc.).
	var removedPaths []string
	for p := range prev.Paths {
		if _, ok := nextIdx.Paths[p]; !ok {
			removedPaths = append(removedPaths, p)
		}
	}
	sort.Strings(removedPaths)
	for _, p := range removedPaths {
		records = append(records, RemovalRecord{
			Schema:       RemovalSchema,
			Project:      project,
			Module:       name,
			Version:      version,
			DetectedAt:   ts,
			Kind:         "path",
			Item:         p,
			RobotsPolicy: policy,
		})
	}

	// 2. Structured item removals on index when shape is links, feed, json, or csv reader.
	if m, err := Get(project, name); err == nil {
		prevEnt, prevOK := prev.Paths[Path]
		nextEnt, nextOK := nextIdx.Paths[Path]
		if prevOK && nextOK && prevEnt.SHA256 != nextEnt.SHA256 {
			prevBytes, perr := ReadBlob(prevDir, prevEnt.SHA256)
			nextBytes := nextBlobs[nextEnt.SHA256]
			if perr == nil && len(prevBytes) > 0 && len(nextBytes) > 0 {
				var kind string
				var dropped []string
				switch {
				case m.Shape == "links":
					kind = "link"
					dropped = diffLineKeys(prevBytes, nextBytes, false)
				case m.Shape == "feed":
					kind = "feed_item"
					dropped = diffFeedItems(prevBytes, nextBytes)
				case m.Shape == "json":
					kind = "json_key"
					dropped = diffJSONKeys(prevBytes, nextBytes)
				case m.Reader == "csv":
					kind = "csv_row"
					dropped = diffLineKeys(prevBytes, nextBytes, true)
				}
				for _, item := range dropped {
					if len(records) >= maxRemovalsPerVersion {
						break
					}
					records = append(records, RemovalRecord{
						Schema:       RemovalSchema,
						Project:      project,
						Module:       name,
						Version:      version,
						DetectedAt:   ts,
						Kind:         kind,
						Item:         item,
						RobotsPolicy: policy,
					})
				}
			}
		}
	}

	if len(records) == 0 {
		return
	}
	if len(records) > maxRemovalsPerVersion {
		records = records[:maxRemovalsPerVersion]
	}

	rpath := removalsFilePath(project, name)
	var existingLines [][]byte
	if raw, err := os.ReadFile(rpath); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) > 0 {
				cp := make([]byte, len(line))
				copy(cp, line)
				existingLines = append(existingLines, cp)
			}
		}
	}
	for _, rec := range records {
		b, err := json.Marshal(rec)
		if err == nil {
			existingLines = append(existingLines, b)
		}
	}
	if len(existingLines) > maxStoredRemovalLines {
		existingLines = existingLines[len(existingLines)-maxStoredRemovalLines:]
	}
	var out bytes.Buffer
	for _, l := range existingLines {
		out.Write(l)
		out.WriteByte('\n')
	}
	_ = WriteFileAtomic(rpath, out.Bytes(), 0o644)
}

func diffLineKeys(prevBytes, nextBytes []byte, skipFirstNonEmpty bool) []string {
	extract := func(b []byte) map[string]bool {
		m := map[string]bool{}
		first := true
		for _, raw := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if skipFirstNonEmpty && first {
				first = false
				continue
			}
			if len(line) > 240 {
				line = line[:240]
			}
			m[line] = true
		}
		return m
	}
	oldSet := extract(prevBytes)
	newSet := extract(nextBytes)
	var dropped []string
	for k := range oldSet {
		if !newSet[k] {
			dropped = append(dropped, k)
		}
	}
	sort.Strings(dropped)
	return dropped
}

func diffFeedItems(prevBytes, nextBytes []byte) []string {
	// TIDED feed shape formats items as "- <date> <title> (<link>)" or headings/lines.
	extract := func(b []byte) map[string]bool {
		m := map[string]bool{}
		for _, raw := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") || strings.Contains(line, "http://") || strings.Contains(line, "https://") {
				if len(line) > 240 {
					line = line[:240]
				}
				m[line] = true
			}
		}
		return m
	}
	oldSet := extract(prevBytes)
	newSet := extract(nextBytes)
	var dropped []string
	for k := range oldSet {
		if !newSet[k] {
			dropped = append(dropped, k)
		}
	}
	sort.Strings(dropped)
	return dropped
}

func diffJSONKeys(prevBytes, nextBytes []byte) []string {
	var oldObj, newObj map[string]any
	if err := json.Unmarshal(prevBytes, &oldObj); err != nil || oldObj == nil {
		return nil
	}
	if err := json.Unmarshal(nextBytes, &newObj); err != nil || newObj == nil {
		return nil
	}
	var dropped []string
	for k := range oldObj {
		if _, ok := newObj[k]; !ok {
			dropped = append(dropped, k)
		}
	}
	sort.Strings(dropped)
	return dropped
}

// ListRemovals reads bounded removal records for a module, ordered newest-first (R-58).
func ListRemovals(project, name string, limit int) ([]RemovalRecord, error) {
	unlock, err := lockState(project, name)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	raw, err := os.ReadFile(removalsFilePath(project, name))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []RemovalRecord
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec RemovalRecord
		if json.Unmarshal(line, &rec) == nil {
			all = append(all, rec)
		}
	}
	out := make([]RemovalRecord, 0, min(len(all), limit))
	for i := len(all) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, all[i])
	}
	return out, nil
}
