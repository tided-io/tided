// Package store keeps module manifests, stored versions and freshness state on disk.
// Layout follows docs/DESIGN.md §6.5. One path per module for the M0 spike ("index").
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/news"
	"github.com/tided-io/tided/internal/pagecomp"
)

const Path = "index" // the path of a single-source module (page, raw, feed)

var driverSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// File is one stored path of a module.
type File struct {
	Path     string
	Content  []byte
	MIMEType string
}

type Module struct {
	News          *news.Config `json:"news,omitempty"`
	Project       string       `json:"project"`
	Name          string       `json:"name"`
	Source        string       `json:"source"`
	Schedule      string       `json:"schedule"`                 // Go duration; stale when last success is older than this
	Shape         string       `json:"shape"`                    // page | pages | raw | feed | json | links | components | folder | news
	Render        bool         `json:"render,omitempty"`         // headless browser render tier (§5.2)
	MaxPages      int          `json:"max_pages,omitempty"`      // page cap for shape=pages (§6.1)
	HostInterval  string       `json:"host_interval,omitempty"`  // per-origin minimum request interval (§5.5)
	MaxConcurrent int          `json:"max_concurrent,omitempty"` // per-origin concurrency limit (§5.5)
	Include       []string     `json:"include,omitempty"`        // path regexes for shape=pages (§6.1)
	Exclude       []string     `json:"exclude,omitempty"`        // path regexes for shape=pages (§6.1)
	Parsers       []string     `json:"parsers,omitempty"`        // optional module selection for shape=components or capture=package
	Driver        string       `json:"driver,omitempty"`         // "" | http | chrome | external driver slug
	RenderWait    string       `json:"render_wait,omitempty"`    // bounded Go duration (0s..60s) for JS settle wait
	Capture       string       `json:"capture,omitempty"`        // "" | snapshot | package | screenshot
	Tools         []string     `json:"tools,omitempty"`          // opt-in tools: redirect_trace, screenshot
}

type State struct {
	NextAttempt  time.Time `json:"next_attempt,omitempty"`
	LastAttempt  time.Time `json:"last_attempt"`
	LastSuccess  time.Time `json:"last_success"`
	FreshAsOf    time.Time `json:"fresh_as_of"`
	ChangedSince time.Time `json:"changed_since"` // when the content last differed from the version before it
	Versions     int       `json:"versions"`
	Errors       []string  `json:"errors,omitempty"`
	Failures     int       `json:"failures,omitempty"` // consecutive failed attempts since the last success; drives backoff
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
}

type entry struct {
	SHA256   string `json:"sha256"`
	Bytes    int    `json:"bytes"`
	MIMEType string `json:"mimeType"`
}

type index struct {
	Paths map[string]entry `json:"paths"`
}

// Budget is the project's budget as written in its manifest (strings as written; zero = default).
type Budget struct {
	BytesPerFetch string `json:"bytes_per_fetch,omitempty"`
	BytesPerRead  string `json:"bytes_per_read,omitempty"`
	TokensPerRead int    `json:"tokens_per_read,omitempty"`
	TokensPerDay  int    `json:"tokens_per_day,omitempty"`
}

// PutBudget records a project's budget; GetBudget returns it (zero values when none).
func PutBudget(project string, b Budget) error {
	return writeJSON(filepath.Join(Root(), "modules", project, "budget.json"), b)
}

func GetBudget(project string) Budget {
	var b Budget
	_ = readJSON(filepath.Join(Root(), "modules", project, "budget.json"), &b)
	return b
}

// Root is the store directory: $TIDED_HOME, else the platform's application-support path.
func Root() string {
	if v := os.Getenv("TIDED_HOME"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "tided")
	}
	if v := os.Getenv("XDG_DATA_HOME"); v != "" {
		return filepath.Join(v, "tided")
	}
	return filepath.Join(home, ".local", "share", "tided")
}

func moduleDir(project, name string) string {
	return filepath.Join(Root(), "modules", project, name)
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// Add writes a module manifest. It is an error if the module exists with a different source.
func Add(m Module) error {
	if m.Project == "" || m.Name == "" || m.Source == "" {
		return errors.New("module needs project, name and source")
	}
	if _, err := time.ParseDuration(m.Schedule); err != nil {
		return fmt.Errorf("schedule %q: %w", m.Schedule, err)
	}
	switch m.Shape {
	case "page", "pages", "raw", "feed", "json", "links", "components", "folder", "news":
	default:
		return fmt.Errorf("shape %q: want page, pages, raw, json, feed, links, components, folder or news", m.Shape)
	}
	if len(m.Parsers) > 0 {
		if m.Shape != "components" && m.Capture != "package" {
			return fmt.Errorf("parsers option requires shape=components or capture=package")
		}
		if _, err := pagecomp.ParseModuleSelection(m.Parsers); err != nil {
			return err
		}
	}
	if m.Driver != "" || m.RenderWait != "" || m.Capture != "" || len(m.Tools) > 0 {
		if m.Shape == "folder" || m.Shape == "news" {
			return fmt.Errorf("driver, render_wait, capture, and tools apply only to HTTP shapes")
		}
		if m.Shape == "pages" && (m.Capture == "package" || m.Capture == "screenshot" || len(m.Tools) > 0) {
			return fmt.Errorf("shape=pages supports capture=snapshot without single-page tools")
		}
	}
	if m.Driver != "" && m.Driver != "http" && m.Driver != "chrome" {
		if !driverSlugRE.MatchString(m.Driver) {
			return fmt.Errorf("driver %q: want http, chrome, or lowercase slug [a-z0-9_-] (1-32 chars)", m.Driver)
		}
	}
	if m.RenderWait != "" {
		d, err := time.ParseDuration(m.RenderWait)
		if err != nil || d < 0 || d > 60*time.Second {
			return fmt.Errorf("render_wait %q: want Go duration between 0s and 60s", m.RenderWait)
		}
	}
	switch m.Capture {
	case "", "snapshot", "package", "screenshot":
	default:
		return fmt.Errorf("capture %q: want snapshot, package or screenshot", m.Capture)
	}
	if len(m.Tools) > 0 {
		seenTools := map[string]bool{}
		normTools := make([]string, 0, len(m.Tools))
		for _, raw := range m.Tools {
			t := strings.ToLower(strings.TrimSpace(raw))
			if t == "" {
				continue
			}
			switch t {
			case "redirect_trace", "screenshot":
			default:
				return fmt.Errorf("unknown tool %q: want redirect_trace or screenshot", raw)
			}
			if !seenTools[t] {
				seenTools[t] = true
				normTools = append(normTools, t)
			}
		}
		sort.Strings(normTools)
		m.Tools = normTools
	}
	if m.HostInterval != "" {
		d, err := time.ParseDuration(m.HostInterval)
		if err != nil || d < 0 {
			return fmt.Errorf("host_interval %q: want non-negative Go duration", m.HostInterval)
		}
	}
	if m.MaxPages < 0 {
		return fmt.Errorf("max_pages %d: must be non-negative", m.MaxPages)
	}
	if m.MaxConcurrent < 0 {
		return fmt.Errorf("max_concurrent %d: must be non-negative", m.MaxConcurrent)
	}
	for _, pat := range m.Include {
		if _, err := regexp.Compile(pat); err != nil {
			return fmt.Errorf("include regex %q: %w", pat, err)
		}
	}
	for _, pat := range m.Exclude {
		if _, err := regexp.Compile(pat); err != nil {
			return fmt.Errorf("exclude regex %q: %w", pat, err)
		}
	}
	if m.Shape == "news" {
		config := news.Config{}
		if m.News != nil {
			config = *m.News
		}
		if err := config.Validate(m.Source); err != nil {
			return err
		}
		if d, _ := time.ParseDuration(m.Schedule); d <= 0 {
			return errors.New("news schedule must be positive")
		}
	}
	var old Module
	if err := readJSON(filepath.Join(moduleDir(m.Project, m.Name), "manifest.json"), &old); err == nil && old.Source != m.Source {
		return fmt.Errorf("module %s/%s exists with source %s", m.Project, m.Name, old.Source)
	}
	return writeJSON(filepath.Join(moduleDir(m.Project, m.Name), "manifest.json"), m)
}

// List returns the modules of a project, or of every project when project is empty.
func List(project string) ([]Module, error) {
	var out []Module
	projects, _ := os.ReadDir(filepath.Join(Root(), "modules"))
	for _, p := range projects {
		if !p.IsDir() || (project != "" && p.Name() != project) {
			continue
		}
		mods, _ := os.ReadDir(filepath.Join(Root(), "modules", p.Name()))
		for _, d := range mods {
			if !d.IsDir() {
				continue
			}
			var m Module
			if err := readJSON(filepath.Join(moduleDir(p.Name(), d.Name()), "manifest.json"), &m); err == nil {
				out = append(out, m)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Project+"/"+out[i].Name < out[j].Project+"/"+out[j].Name
	})
	return out, nil
}

func Get(project, name string) (Module, error) {
	var m Module
	err := readJSON(filepath.Join(moduleDir(project, name), "manifest.json"), &m)
	return m, err
}

func GetState(project, name string) State {
	var s State
	_ = readJSON(filepath.Join(moduleDir(project, name), "state.json"), &s)
	return s
}

func putState(project, name string, s State) error {
	return writeJSON(filepath.Join(moduleDir(project, name), "state.json"), s)
}

// Retry backoff for failing modules (docs/DESIGN.md §3: "backoff on errors"). DESIGN names no
// numbers, so these are conservative defaults: the first retry waits min(schedule, backoffBase),
// each further consecutive failure doubles the wait, the wait never exceeds max(schedule,
// backoffCap), and every wait is spread by ±backoffJitter so modules that fail together do not
// retry together. News modules keep their own retry timing (RecordDeferredAttempt).
const (
	backoffBase   = 30 * time.Second
	backoffCap    = time.Hour
	backoffJitter = 0.2
)

// jitterFn returns a value in [0, 1); tests replace it to make delays deterministic.
var jitterFn = rand.Float64

// backoffDelay returns the wait before the next attempt after the given number of consecutive
// failures (failures >= 1), for a module with the given schedule. r in [0, 1) picks the jitter.
func backoffDelay(schedule time.Duration, failures int, r float64) time.Duration {
	base := backoffBase
	if schedule > 0 && schedule < base {
		base = schedule
	}
	limit := backoffCap
	if schedule > limit {
		limit = schedule
	}
	d := base
	for i := 1; i < failures && d < limit; i++ {
		d *= 2
	}
	if d > limit {
		d = limit
	}
	d = time.Duration(float64(d) * (1 - backoffJitter + 2*backoffJitter*r))
	if d > limit {
		d = limit
	}
	return d
}

// RecordAttempt notes a fetch attempt; err != nil appends to the error list (kept to the last 5)
// and, except for news modules, schedules the next attempt with capped exponential backoff.
func RecordAttempt(project, name string, err error) {
	s := GetState(project, name)
	now := time.Now().UTC()
	s.LastAttempt = now
	if err != nil {
		s.Errors = append(s.Errors, now.Format(time.RFC3339)+" "+err.Error())
		if len(s.Errors) > 5 {
			s.Errors = s.Errors[len(s.Errors)-5:]
		}
		if m, gerr := Get(project, name); gerr != nil || m.Shape != "news" {
			schedule, _ := time.ParseDuration(m.Schedule)
			s.Failures++
			s.NextAttempt = now.Add(backoffDelay(schedule, s.Failures, jitterFn()))
		}
	}
	_ = putState(project, name, s)
}

// Put stores a fetched version of a single-path module (path "index").
func Put(project, name string, content []byte, mimeType string) (changed bool, err error) {
	return PutFiles(project, name, []File{{Path: Path, Content: content, MIMEType: mimeType}})
}

// PutFiles stores a version holding every file given. Content is content-addressed; a version
// whose paths and hashes all match the previous one adds no version and does not move
// changed_since, but still records fresh_as_of.
func PutFiles(project, name string, files []File) (changed bool, err error) {
	return PutFilesWithValidators(project, name, files, "", "")
}

// PutFilesWithValidators stores a version holding every file given and persists any HTTP
// conditional-GET validators (ETag and Last-Modified) returned by the origin.
func PutFilesWithValidators(project, name string, files []File, etag, lastModified string) (changed bool, err error) {
	now := time.Now().UTC()
	s := GetState(project, name)
	prev, _ := latestIndex(project, name)
	idx := index{Paths: map[string]entry{}}
	blobs := map[string][]byte{}
	for _, f := range files {
		sum := sha256.Sum256(f.Content)
		sha := hex.EncodeToString(sum[:])
		idx.Paths[f.Path] = entry{SHA256: sha, Bytes: len(f.Content), MIMEType: f.MIMEType}
		blobs[sha] = f.Content
	}
	changed = prev == nil || len(prev.Paths) != len(idx.Paths)
	if !changed {
		for p, e := range idx.Paths {
			if pe, ok := prev.Paths[p]; !ok || pe.SHA256 != e.SHA256 {
				changed = true
				break
			}
		}
	}
	if changed {
		vroot := filepath.Join(moduleDir(project, name), "versions")
		if err := os.MkdirAll(vroot, 0o755); err != nil {
			return false, err
		}
		vdir, err := os.MkdirTemp(vroot, ".pending-")
		if err != nil {
			return false, err
		}
		defer os.RemoveAll(vdir)
		if err := os.MkdirAll(filepath.Join(vdir, "blobs"), 0o755); err != nil {
			return false, err
		}
		for sha, content := range blobs {
			if err := os.WriteFile(filepath.Join(vdir, "blobs", sha), content, 0o644); err != nil {
				return false, err
			}
		}
		if err := writeJSON(filepath.Join(vdir, "index.json"), idx); err != nil {
			return false, err
		}
		final := filepath.Join(vroot, now.Format("2006-01-02T15-04-05.000000000Z"))
		if err := os.Rename(vdir, final); err != nil {
			return false, err
		}
		s.Versions++
		if prev != nil {
			s.ChangedSince = now
		}
	}
	s.NextAttempt = time.Time{}
	s.LastAttempt, s.LastSuccess, s.FreshAsOf = now, now, now
	s.Errors = nil
	s.Failures = 0
	s.ETag = strings.TrimSpace(etag)
	s.LastModified = strings.TrimSpace(lastModified)
	return changed, putState(project, name, s)
}

// TouchNotModified records a successful HTTP 304 Not Modified conditional poll against an existing
// stored snapshot: it refreshes fresh_as_of, clears prior errors, updates any refreshed validators,
// and leaves versions, changed_since, and stored blobs untouched. Fails closed when no baseline
// snapshot is stored yet.
func TouchNotModified(project, name, etag, lastModified string) error {
	prev, _ := latestIndex(project, name)
	if prev == nil || len(prev.Paths) == 0 {
		s := GetState(project, name)
		if s.ETag != "" || s.LastModified != "" {
			s.ETag = ""
			s.LastModified = ""
			_ = putState(project, name, s)
		}
		return fmt.Errorf("module %s/%s received 304 Not Modified without a stored baseline snapshot", project, name)
	}
	now := time.Now().UTC()
	s := GetState(project, name)
	s.NextAttempt = time.Time{}
	s.LastAttempt, s.LastSuccess, s.FreshAsOf = now, now, now
	s.Errors = nil
	s.Failures = 0
	if v := strings.TrimSpace(etag); v != "" {
		s.ETag = v
	}
	if v := strings.TrimSpace(lastModified); v != "" {
		s.LastModified = v
	}
	return putState(project, name, s)
}

// latestIndex returns the newest version's index and directory, or nil when nothing is stored.
func latestIndex(project, name string) (*index, string) {
	idx, dir, _ := loadIndex(project, name)
	return idx, dir
}

func loadIndex(project, name string) (*index, string, error) {
	vroot := filepath.Join(moduleDir(project, name), "versions")
	dirs, err := os.ReadDir(vroot)
	if os.IsNotExist(err) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var names []string
	for _, d := range dirs {
		if d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			names = append(names, d.Name())
		}
	}
	if len(names) == 0 {
		return nil, "", nil
	}
	sort.Strings(names)
	last := filepath.Join(vroot, names[len(names)-1])
	var idx index
	if err := readJSON(filepath.Join(last, "index.json"), &idx); err != nil {
		return nil, "", err
	}
	return &idx, last, nil
}

// Paths lists the stored paths of a module's newest version, sorted.
func Paths(project, name string) []string {
	idx, _ := latestIndex(project, name)
	if idx == nil {
		return nil
	}
	out := make([]string, 0, len(idx.Paths))
	for p := range idx.Paths {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// LatestPath returns the stored content and mime type of one path of a module.
func LatestPath(project, name, path string) ([]byte, string, error) {
	idx, dir := latestIndex(project, name)
	if idx == nil {
		return nil, "", fmt.Errorf("module %s/%s has no stored version yet", project, name)
	}
	e, ok := idx.Paths[path]
	if !ok {
		return nil, "", fmt.Errorf("module %s/%s has no path %q", project, name, path)
	}
	content, err := os.ReadFile(filepath.Join(dir, "blobs", e.SHA256))
	return content, e.MIMEType, err
}

// Latest returns the index for news, package/screenshot/tooled bundles, and single-path modules.
// Other multi-path modules (such as folders and pages) return joined content, each under a "## <path>" line.
func Latest(project, name string) ([]byte, string, error) {
	if m, err := Get(project, name); err == nil && (m.Shape == "news" || m.Capture == "package" || m.Capture == "screenshot" || len(m.Tools) > 0) {
		if content, mime, err := LatestPath(project, name, Path); err == nil {
			return content, mime, nil
		}
	}
	paths := Paths(project, name)
	if len(paths) == 0 {
		return nil, "", fmt.Errorf("module %s/%s has no stored version yet", project, name)
	}
	if len(paths) == 1 {
		return LatestPath(project, name, paths[0])
	}
	var b []byte
	for _, p := range paths {
		c, _, err := LatestPath(project, name, p)
		if err != nil {
			return nil, "", err
		}
		b = append(b, []byte("## "+p+"\n")...)
		b = append(b, c...)
		if len(c) == 0 || c[len(c)-1] != '\n' {
			b = append(b, '\n')
		}
	}
	return b, "text/plain", nil
}

// Stale reports whether the module has recorded fetch errors or its last success is older than its schedule.
func Stale(m Module, s State) bool {
	if len(s.Errors) > 0 {
		return true
	}
	d, err := time.ParseDuration(m.Schedule)
	if err != nil || s.LastSuccess.IsZero() {
		return true
	}
	return time.Since(s.LastSuccess) > d
}

// Due reports whether the scheduler should fetch the module now: it is stale and not inside a
// retry delay recorded by a failed attempt.
func Due(m Module, s State, now time.Time) bool {
	if s.NextAttempt.After(now) {
		return false
	}
	return Stale(m, s)
}

// LatestMeta returns the SHA-256 hex digest and byte length of the latest stored content
// returned by Latest(project, name), or ("", 0, false) when no version is stored yet.
func LatestMeta(project, name string) (sha256Hex string, size int, ok bool) {
	idx, _ := latestIndex(project, name)
	if idx == nil || len(idx.Paths) == 0 {
		return "", 0, false
	}
	if m, err := Get(project, name); err == nil && m.Shape == "news" {
		if e, exists := idx.Paths[Path]; exists {
			return e.SHA256, e.Bytes, true
		}
	}
	if len(idx.Paths) == 1 {
		for _, e := range idx.Paths {
			return e.SHA256, e.Bytes, true
		}
	}
	content, _, err := Latest(project, name)
	if err != nil {
		return "", 0, false
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:]), len(content), true
}
