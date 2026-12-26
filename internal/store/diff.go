package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultDiffMaxBytes bounds diff text output when callers do not pass a tighter ceiling.
	DefaultDiffMaxBytes = 64 << 10
	maxLCSDiffLines     = 2000
	diffContextLines    = 3
)

// DiffResult holds a bounded, deterministic line diff between two retained versions (R-58).
type DiffResult struct {
	Project        string `json:"project"`
	Module         string `json:"module"`
	Path           string `json:"path"`
	FromVersion    int    `json:"from_version"`
	ToVersion      int    `json:"to_version"`
	FromCapturedAt string `json:"from_captured_at,omitempty"`
	ToCapturedAt   string `json:"to_captured_at,omitempty"`
	FromSHA256     string `json:"from_sha256,omitempty"`
	ToSHA256       string `json:"to_sha256,omitempty"`
	AddedLines     int    `json:"added_lines"`
	RemovedLines   int    `json:"removed_lines"`
	Changed        bool   `json:"changed"`
	Binary         bool   `json:"binary,omitempty"`
	Truncated      bool   `json:"truncated"`
	// RobotsPolicy is "operator_opt_out" when either compared version was fetched with a
	// robots.txt check skipped (DR-011): the diff then shows text collected that way.
	RobotsPolicy string `json:"robots_policy,omitempty"`
	Diff         string `json:"diff"`
}

func looksBinary(mimeType string, b []byte) bool {
	ct := strings.ToLower(strings.TrimSpace(mimeType))
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if strings.HasPrefix(ct, "image/") && ct != "image/svg+xml" {
		return true
	}
	if ct == "application/pdf" || ct == "application/octet-stream" || ct == "application/zip" {
		return true
	}
	if bytes.IndexByte(b, 0) >= 0 || bytes.HasPrefix(b, []byte("%PDF-")) {
		return true
	}
	return !utf8.Valid(b)
}

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// DiffVersions computes a bounded stdlib unified diff between two retained versions of a module.
// When fromVersion <= 0 and toVersion <= 0, it diffs the previous retained version against the latest.
func DiffVersions(project, name string, fromVersion, toVersion int, relPath string, maxBytes int) (DiffResult, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultDiffMaxBytes
	}
	versions, err := ListVersions(project, name, 500)
	if err != nil {
		return DiffResult{}, err
	}
	if len(versions) < 2 && (fromVersion <= 0 || toVersion <= 0) {
		return DiffResult{}, fmt.Errorf("module %s/%s needs at least 2 retained versions to diff (have %d)", project, name, len(versions))
	}
	if toVersion <= 0 {
		toVersion = versions[0].Version
	}
	if fromVersion <= 0 {
		for _, v := range versions {
			if v.Version < toVersion {
				fromVersion = v.Version
				break
			}
		}
		if fromVersion <= 0 {
			return DiffResult{}, fmt.Errorf("module %s/%s has no retained version older than %d", project, name, toVersion)
		}
	}

	oldBytes, oldMIME, oldMeta, err := ReadVersion(project, name, fromVersion, relPath)
	if err != nil {
		return DiffResult{}, err
	}
	newBytes, newMIME, newMeta, err := ReadVersion(project, name, toVersion, relPath)
	if err != nil {
		return DiffResult{}, err
	}

	p := relPath
	if p == "" {
		p = Path
	}
	res := DiffResult{
		Project:        project,
		Module:         name,
		Path:           p,
		FromVersion:    oldMeta.Version,
		ToVersion:      newMeta.Version,
		FromCapturedAt: oldMeta.CapturedAt.UTC().Format(time.RFC3339),
		ToCapturedAt:   newMeta.CapturedAt.UTC().Format(time.RFC3339),
		FromSHA256:     hexSHA(oldBytes),
		ToSHA256:       hexSHA(newBytes),
		Changed:        !bytes.Equal(oldBytes, newBytes),
	}
	if oldMeta.RobotsPolicy != "" {
		res.RobotsPolicy = oldMeta.RobotsPolicy
	} else {
		res.RobotsPolicy = newMeta.RobotsPolicy
	}
	if looksBinary(oldMIME, oldBytes) || looksBinary(newMIME, newBytes) {
		res.Binary = true
		return res, nil
	}
	if !res.Changed {
		return res, nil
	}

	diffText, added, removed, truncated := UnifiedLineDiff(
		fmt.Sprintf("v%d/%s", oldMeta.Version, p),
		fmt.Sprintf("v%d/%s", newMeta.Version, p),
		string(oldBytes),
		string(newBytes),
		maxBytes,
	)
	res.AddedLines = added
	res.RemovedLines = removed
	res.Truncated = truncated
	res.Diff = diffText
	return res, nil
}

type diffOp struct {
	kind byte // ' ', '-', '+'
	line string
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// UnifiedLineDiff produces a bounded stdlib unified diff between oldText and newText.
func UnifiedLineDiff(oldLabel, newLabel, oldText, newText string, maxBytes int) (diff string, added int, removed int, truncated bool) {
	a := splitLines(oldText)
	b := splitLines(newText)

	// Trim identical prefix and suffix to keep the DP matrix tiny even on large files with local edits.
	prefix := 0
	for prefix < len(a) && prefix < len(b) && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(a)-prefix && suffix < len(b)-prefix && a[len(a)-1-suffix] == b[len(b)-1-suffix] {
		suffix++
	}

	aMid := a[prefix : len(a)-suffix]
	bMid := b[prefix : len(b)-suffix]

	var ops []diffOp
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffOp{kind: ' ', line: a[i]})
	}
	if len(aMid) <= maxLCSDiffLines && len(bMid) <= maxLCSDiffLines && len(aMid)*len(bMid) <= 4_000_000 {
		ops = append(ops, lcsDiffOps(aMid, bMid)...)
	} else {
		// Bounded linear fallback when changed middle spans exceed DP ceiling.
		for _, l := range aMid {
			ops = append(ops, diffOp{kind: '-', line: l})
		}
		for _, l := range bMid {
			ops = append(ops, diffOp{kind: '+', line: l})
		}
	}
	for i := len(a) - suffix; i < len(a); i++ {
		ops = append(ops, diffOp{kind: ' ', line: a[i]})
	}

	for _, op := range ops {
		switch op.kind {
		case '+':
			added++
		case '-':
			removed++
		}
	}

	return renderUnifiedHunks(oldLabel, newLabel, ops, maxBytes), added, removed, isDiffTruncated(oldLabel, newLabel, ops, maxBytes)
}

func lcsDiffOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	// Flat DP table of (n+1)*(m+1) ints.
	stride := m + 1
	dp := make([]int, (n+1)*stride)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i*stride+j] = dp[(i+1)*stride+(j+1)] + 1
			} else {
				down := dp[(i+1)*stride+j]
				right := dp[i*stride+(j+1)]
				if down >= right {
					dp[i*stride+j] = down
				} else {
					dp[i*stride+j] = right
				}
			}
		}
	}
	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			ops = append(ops, diffOp{kind: ' ', line: a[i]})
			i++
			j++
		} else if dp[(i+1)*stride+j] >= dp[i*stride+(j+1)] {
			ops = append(ops, diffOp{kind: '-', line: a[i]})
			i++
		} else {
			ops = append(ops, diffOp{kind: '+', line: b[j]})
			j++
		}
	}
	for i < n {
		ops = append(ops, diffOp{kind: '-', line: a[i]})
		i++
	}
	for j < m {
		ops = append(ops, diffOp{kind: '+', line: b[j]})
		j++
	}
	return ops
}

func buildFullUnifiedText(oldLabel, newLabel string, ops []diffOp) string {
	// Identify changed ranges and expand by diffContextLines.
	var changed []int
	for idx, op := range ops {
		if op.kind != ' ' {
			changed = append(changed, idx)
		}
	}
	if len(changed) == 0 {
		return ""
	}
	type span struct{ start, end int }
	var hunks []span
	for _, idx := range changed {
		st := idx - diffContextLines
		if st < 0 {
			st = 0
		}
		en := idx + diffContextLines + 1
		if en > len(ops) {
			en = len(ops)
		}
		if len(hunks) > 0 && st <= hunks[len(hunks)-1].end {
			if en > hunks[len(hunks)-1].end {
				hunks[len(hunks)-1].end = en
			}
		} else {
			hunks = append(hunks, span{start: st, end: en})
		}
	}

	// Precompute 1-based line numbers in old/new before each op index.
	oldPos := make([]int, len(ops)+1)
	newPos := make([]int, len(ops)+1)
	oLine, nLine := 1, 1
	for i, op := range ops {
		oldPos[i] = oLine
		newPos[i] = nLine
		switch op.kind {
		case ' ':
			oLine++
			nLine++
		case '-':
			oLine++
		case '+':
			nLine++
		}
	}
	oldPos[len(ops)] = oLine
	newPos[len(ops)] = nLine

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", oldLabel, newLabel)
	for _, h := range hunks {
		oCount, nCount := 0, 0
		for i := h.start; i < h.end; i++ {
			switch ops[i].kind {
			case ' ':
				oCount++
				nCount++
			case '-':
				oCount++
			case '+':
				nCount++
			}
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", oldPos[h.start], oCount, newPos[h.start], nCount)
		for i := h.start; i < h.end; i++ {
			sb.WriteByte(ops[i].kind)
			sb.WriteString(ops[i].line)
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

func renderUnifiedHunks(oldLabel, newLabel string, ops []diffOp, maxBytes int) string {
	full := buildFullUnifiedText(oldLabel, newLabel, ops)
	if maxBytes > 0 && len(full) > maxBytes {
		cut := maxBytes
		for cut > 0 && (full[cut]&0xc0) == 0x80 {
			cut--
		}
		return full[:cut]
	}
	return full
}

func isDiffTruncated(oldLabel, newLabel string, ops []diffOp, maxBytes int) bool {
	if maxBytes <= 0 {
		return false
	}
	return len(buildFullUnifiedText(oldLabel, newLabel, ops)) > maxBytes
}
