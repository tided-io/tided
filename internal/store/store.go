// Package store keeps module manifests, stored versions and freshness state on disk.
// Layout follows docs/DESIGN.md §6.5. One path per module for the M0 spike ("index").
package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/freshness"
	"github.com/tided-io/tided/internal/newsconf"
	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/weburl"
)

const Path = "index" // the path of a single-source module (page, raw, feed)

var driverSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

var (
	headerNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
	envVarNameRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
)

func validateHeadersEnvNames(m map[string]string) error {
	if len(m) > 16 {
		return fmt.Errorf("headers_env has %d entries (max 16)", len(m))
	}
	forbidden := map[string]bool{
		"host": true, "user-agent": true, "content-length": true, "transfer-encoding": true,
		"connection": true, "keep-alive": true, "proxy-authorization": true,
		"if-none-match": true, "if-modified-since": true, "te": true, "upgrade": true,
	}
	seen := map[string]string{}
	for rawName, rawEnv := range m {
		name := strings.TrimSpace(rawName)
		envName := strings.TrimSpace(rawEnv)
		if !headerNameRE.MatchString(name) {
			return fmt.Errorf("headers_env header %q: invalid header name", rawName)
		}
		lower := strings.ToLower(name)
		if forbidden[lower] {
			return fmt.Errorf("headers_env header %q is reserved", name)
		}
		if prev, dup := seen[lower]; dup {
			return fmt.Errorf("headers_env duplicate header %q and %q", prev, name)
		}
		seen[lower] = name
		if !envVarNameRE.MatchString(envName) {
			return fmt.Errorf("headers_env[%q] = %q: must be an uppercase env var name", name, rawEnv)
		}
	}
	return nil
}

var identRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidateIdent validates a project or module identifier so it cannot traverse outside the store root.
func ValidateIdent(s string) error {
	if s == "" {
		return errors.New("identifier cannot be empty")
	}
	if strings.Contains(s, "..") || strings.ContainsAny(s, `/\`) || !identRE.MatchString(s) {
		return fmt.Errorf("invalid identifier %q: must start with alphanumeric and contain only [A-Za-z0-9._-] without '..'", s)
	}
	return nil
}

func lockState(project, name string) (func(), error) {
	if err := ValidateIdent(project); err != nil {
		return nil, fmt.Errorf("project: %w", err)
	}
	if err := ValidateIdent(name); err != nil {
		return nil, fmt.Errorf("module: %w", err)
	}
	return LockPath(filepath.Join(moduleDir(project, name), "state.lock"))
}

// File is one stored path of a module.
type File struct {
	Path     string
	Content  []byte
	MIMEType string
}

type Module struct {
	News               *newsconf.Config  `json:"news,omitempty"`
	Project            string            `json:"project"`
	Name               string            `json:"name"`
	Source             string            `json:"source"`
	Schedule           string            `json:"schedule"`                       // Go duration; stale when last success is older than this
	Shape              string            `json:"shape"`                          // page | pages | raw | feed | json | links | components | folder | news
	Render             bool              `json:"render,omitempty"`               // headless browser render tier (§5.2)
	MaxPages           int               `json:"max_pages,omitempty"`            // page cap for shape=pages (§6.1)
	HostInterval       string            `json:"host_interval,omitempty"`        // per-origin minimum request interval (§5.5)
	MaxConcurrent      int               `json:"max_concurrent,omitempty"`       // per-origin concurrency limit (§5.5)
	Include            []string          `json:"include,omitempty"`              // path regexes for shape=pages (§6.1)
	Exclude            []string          `json:"exclude,omitempty"`              // path regexes for shape=pages (§6.1)
	Parsers            []string          `json:"parsers,omitempty"`              // optional module selection for shape=components or capture=package
	Driver             string            `json:"driver,omitempty"`               // "" | http | chrome | external driver slug
	RenderWait         string            `json:"render_wait,omitempty"`          // bounded Go duration (0s..60s) for JS settle wait
	Capture            string            `json:"capture,omitempty"`              // "" | snapshot | package | screenshot
	Tools              []string          `json:"tools,omitempty"`                // opt-in tools: redirect_trace, screenshot
	KeepVersions       int               `json:"keep_versions,omitempty"`        // stored versions retained; 0 = DefaultKeepVersions (§6.5)
	Reader             string            `json:"reader,omitempty"`               // "" | csv | json-select | external reader slug
	ReaderOptions      map[string]any    `json:"reader_options,omitempty"`       // bounded options passed to Reader
	KeepRaw            bool              `json:"keep_raw,omitempty"`             // store raw bytes beside reader-extracted index
	Exposure           string            `json:"exposure,omitempty"`             // "" | default | structured (withholds raw prose over MCP)
	Freshness          *freshness.Config `json:"freshness,omitempty"`            // optional active-window bitmask and freshness contract
	HeadersEnv         map[string]string `json:"headers_env,omitempty"`          // R-38 header name -> env var name (never literal values)
	FallbackDrivers    []string          `json:"fallback_drivers,omitempty"`     // ordered escalation ladder (e.g. ["cdp","playwright","chrome"])
	FallbackRenderWait string            `json:"fallback_render_wait,omitempty"` // bounded Go duration (0s..60s) applied on JS escalation
	WaitSelector       string            `json:"wait_selector,omitempty"`        // optional CSS selector forwarded to JS drivers
	MinContentBytes    int               `json:"min_content_bytes,omitempty"`    // optional minimum content bytes criterion before escalation
}

type State struct {
	NextAttempt         time.Time       `json:"next_attempt,omitempty"`
	LastAttempt         time.Time       `json:"last_attempt"`
	LastSuccess         time.Time       `json:"last_success"`
	FreshAsOf           time.Time       `json:"fresh_as_of"`
	ChangedSince        time.Time       `json:"changed_since"` // when the content last differed from the version before it
	SourceAsOf          time.Time       `json:"source_as_of,omitempty"`
	SourceAsOfBasis     string          `json:"source_as_of_basis,omitempty"`
	ContentRootSHA256   string          `json:"content_root_sha256,omitempty"`
	InvalidatedAt       time.Time       `json:"invalidated_at,omitempty"`
	InvalidatedBy       string          `json:"invalidated_by,omitempty"`
	EventSeq            uint64          `json:"event_seq,omitempty"`
	Versions            int             `json:"versions"` // versions written since the module was added; retention does not lower it
	Failures            int             `json:"failures,omitempty"`
	ConsecutiveFailures int             `json:"consecutive_failures,omitempty"`
	Errors              []string        `json:"errors,omitempty"`
	ETag                string          `json:"etag,omitempty"`
	LastModified        string          `json:"last_modified,omitempty"`
	RelocationHint      *RelocationHint `json:"relocation_hint,omitempty"`
	Recipe              *FetchRecipe    `json:"recipe,omitempty"`
	RobotsPolicy        string          `json:"robots_policy,omitempty"` // "operator_opt_out" when the last successful fetch skipped a robots.txt check (DR-011)
}

// PutMeta holds optional HTTP validator, source-clock, and fetch-recipe metadata persisted beside a stored snapshot.
type PutMeta struct {
	ETag            string
	LastModified    string
	SourceAsOf      time.Time
	SourceAsOfBasis string
	Recipe          *FetchRecipe
	RobotsPolicy    string
}

// sourceDate returns the date of the source with its basis, neither without the other.
func (m PutMeta) sourceDate() (asOf time.Time, basis string) {
	basis = strings.TrimSpace(m.SourceAsOfBasis)
	if m.SourceAsOf.IsZero() || basis == "" {
		return time.Time{}, ""
	}
	return m.SourceAsOf.UTC(), basis
}

type entry struct {
	SHA256   string `json:"sha256"`
	Bytes    int    `json:"bytes"`
	MIMEType string `json:"mimeType"`
}

type index struct {
	ContentRootSHA256 string           `json:"content_root_sha256,omitempty"`
	Paths             map[string]entry `json:"paths"`
	// RobotsPolicy is the robots policy of the most recent fetch that produced or confirmed this
	// version ("" when robots.txt was enforced, RobotsPolicyOptOut when it was skipped; DR-011).
	RobotsPolicy string `json:"robots_policy,omitempty"`
	// SourceAsOf is the date the source gave the content when it was first stored, with its basis
	// (DR-007). A later fetch of the same content does not move it.
	SourceAsOf      time.Time `json:"source_as_of,omitzero"`
	SourceAsOfBasis string    `json:"source_as_of_basis,omitempty"`
}

// RobotsPolicyOptOut marks content fetched with a robots.txt check skipped by operator opt-out
// (DR-011). It is the only robots policy the store records.
const RobotsPolicyOptOut = "operator_opt_out"

// cleanRobotsPolicy keeps the one mark the keeper sets and drops every other value, so a string
// that arrived from outside the keeper is never stored as a robots policy.
func cleanRobotsPolicy(p string) string {
	if strings.TrimSpace(p) == RobotsPolicyOptOut {
		return RobotsPolicyOptOut
	}
	return ""
}

// setIndexPolicy rewrites the robots policy of the version stored in dir when it differs. The
// stored paths and their hashes are never touched.
func setIndexPolicy(dir string, idx *index, policy string) error {
	if idx == nil || dir == "" || idx.RobotsPolicy == policy {
		return nil
	}
	idx.RobotsPolicy = policy
	return writeJSON(filepath.Join(dir, "index.json"), idx)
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
	if err := ValidateIdent(project); err != nil {
		return fmt.Errorf("project: %w", err)
	}
	return writeJSON(filepath.Join(Root(), "modules", project, "budget.json"), b)
}

func GetBudget(project string) Budget {
	if ValidateIdent(project) != nil {
		return Budget{}
	}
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
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, b, 0o644)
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
	if err := validateModule(&m); err != nil {
		return err
	}
	var old Module
	if err := readJSON(filepath.Join(moduleDir(m.Project, m.Name), "manifest.json"), &old); err == nil && old.Source != m.Source {
		return fmt.Errorf("module %s/%s exists with source %s", m.Project, m.Name, old.Source)
	}
	if err := writeJSON(filepath.Join(moduleDir(m.Project, m.Name), "manifest.json"), m); err != nil {
		return err
	}
	invalidateCatalog(m.Project)
	return nil
}

func validateModule(m *Module) error {
	if m.Project == "" || m.Name == "" || m.Source == "" {
		return errors.New("module needs project, name and source")
	}
	if err := ValidateIdent(m.Project); err != nil {
		return fmt.Errorf("project: %w", err)
	}
	if err := ValidateIdent(m.Name); err != nil {
		return fmt.Errorf("module name: %w", err)
	}
	if _, err := time.ParseDuration(m.Schedule); err != nil {
		return fmt.Errorf("schedule %q: %w", m.Schedule, err)
	}
	switch m.Shape {
	case "page", "pages", "raw", "feed", "json", "links", "components":
		// A web module is kept only when the keeper can read its source as a web address: it is
		// the URL the robots.txt check, the host check and every driver are given (DR-011).
		if err := weburl.Check(m.Source); err != nil {
			return fmt.Errorf("source: %w", err)
		}
	case "folder", "news":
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
	if m.KeepVersions < 0 {
		return fmt.Errorf("keep_versions %d: must be at least 1", m.KeepVersions)
	}
	if m.KeepVersions != 0 && m.Shape == "news" {
		return errors.New("keep_versions does not apply to shape=news; news keeps its own bounded snapshots")
	}
	if m.Reader != "" {
		if m.Shape == "folder" || m.Shape == "news" || m.Shape == "pages" {
			return fmt.Errorf("reader %q applies only to single-resource HTTP shapes", m.Reader)
		}
		if m.Capture == "package" || m.Capture == "screenshot" {
			return fmt.Errorf("reader %q cannot be combined with capture=%s", m.Reader, m.Capture)
		}
		if m.Driver != "" && m.Driver != "http" && m.Driver != "chrome" {
			return fmt.Errorf("reader %q cannot be combined with external driver %q", m.Reader, m.Driver)
		}
		if !driverSlugRE.MatchString(m.Reader) {
			return fmt.Errorf("reader %q: want built-in (csv, json-select) or lowercase slug [a-z0-9_-] (1-32 chars)", m.Reader)
		}
	}
	if len(m.ReaderOptions) > 0 && m.Reader == "" {
		return errors.New("reader_options requires reader to be set")
	}
	if m.KeepRaw && m.Reader == "" {
		return errors.New("keep_raw requires reader to be set")
	}
	switch m.Exposure {
	case "", "default":
	case "structured":
		if m.Reader == "" && m.Shape != "components" && m.Shape != "links" && m.Shape != "json" {
			return errors.New("exposure=structured requires a structured shape (components, links, json) or a reader")
		}
	default:
		return fmt.Errorf("exposure %q: want default or structured", m.Exposure)
	}
	if len(m.HeadersEnv) > 0 {
		if m.Shape == "folder" || m.Shape == "news" {
			return errors.New("headers_env applies only to HTTP shapes")
		}
		if err := validateHeadersEnvNames(m.HeadersEnv); err != nil {
			return err
		}
	}
	if len(m.FallbackDrivers) > 0 || m.FallbackRenderWait != "" || m.WaitSelector != "" || m.MinContentBytes != 0 {
		if m.Shape == "folder" || m.Shape == "news" {
			return errors.New("fallback_drivers, fallback_render_wait, wait_selector, and min_content_bytes apply only to HTTP shapes")
		}
		if len(m.FallbackDrivers) > 0 {
			norm, err := ValidateFallbackDrivers(m.FallbackDrivers)
			if err != nil {
				return err
			}
			m.FallbackDrivers = norm
		}
		if m.FallbackRenderWait != "" {
			d, err := time.ParseDuration(m.FallbackRenderWait)
			if err != nil || d < 0 || d > 60*time.Second {
				return fmt.Errorf("fallback_render_wait %q: want Go duration between 0s and 60s", m.FallbackRenderWait)
			}
		}
		if m.MinContentBytes < 0 {
			return fmt.Errorf("min_content_bytes %d: must be non-negative", m.MinContentBytes)
		}
	}
	if m.Freshness != nil {
		sched, _ := time.ParseDuration(m.Schedule)
		if _, err := freshness.Compile(m.Freshness, sched); err != nil {
			return err
		}
	}
	if m.Shape == "news" {
		config := newsconf.Config{}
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
	return nil
}

// ScratchProject is the per-user project holding pages read through `tided mcp -fetch` (DR-012
// item 6). It is a cache of what callers asked for, not a set of kept sources: List leaves it out
// of "every project", so a sweep, the daemon and a status listing never refresh or show it unasked,
// and its name cannot be declared by a manifest or `tided add`.
const ScratchProject = "tided-scratch"

// DeclarableProject reports whether a manifest or `tided add` may declare modules in project.
func DeclarableProject(project string) error {
	if project == ScratchProject {
		return fmt.Errorf("project %q is reserved for pages read through `tided mcp -fetch`", project)
	}
	return nil
}

// List returns the modules of a project, or of every kept project when project is empty: the
// scratch project is listed by name only.
// Uses per-project catalog.json caches when fresh to avoid O(N) manifest file opens at scale.
func List(project string) ([]Module, error) {
	var out []Module
	projects, _ := os.ReadDir(filepath.Join(Root(), "modules"))
	for _, p := range projects {
		if !p.IsDir() || (project != "" && p.Name() != project) || (project == "" && p.Name() == ScratchProject) {
			continue
		}
		if cached, ok := readProjectCatalog(p.Name()); ok {
			out = append(out, cached...)
			continue
		}
		scanned, _ := scanProjectModules(p.Name())
		if len(scanned) > 0 {
			writeProjectCatalog(p.Name(), scanned)
		}
		out = append(out, scanned...)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Project+"/"+out[i].Name < out[j].Project+"/"+out[j].Name
	})
	return out, nil
}

func Get(project, name string) (Module, error) {
	if err := ValidateIdent(project); err != nil {
		return Module{}, fmt.Errorf("project: %w", err)
	}
	if err := ValidateIdent(name); err != nil {
		return Module{}, fmt.Errorf("module: %w", err)
	}
	var m Module
	err := readJSON(filepath.Join(moduleDir(project, name), "manifest.json"), &m)
	return m, err
}

func GetState(project, name string) State {
	if ValidateIdent(project) != nil || ValidateIdent(name) != nil {
		return State{}
	}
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
	unlock, lerr := lockState(project, name)
	if lerr != nil {
		return
	}
	defer unlock()

	s := GetState(project, name)
	now := time.Now().UTC()
	s.LastAttempt = now
	if err != nil {
		s.ConsecutiveFailures++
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
// conditional-GET validators (ETag and Last-Modified) returned by the origin. After the
// state is written it applies the module's keep_versions retention (retention.go), changed
// or not, so a store holding more versions than the limit is trimmed on the next fetch.
// State.Versions keeps counting versions written; pruning does not lower it.
func PutFilesWithValidators(project, name string, files []File, etag, lastModified string) (changed bool, err error) {
	return PutFilesWithMeta(project, name, files, PutMeta{
		ETag:         etag,
		LastModified: lastModified,
	})
}

// PutFilesWithMeta stores a version holding every file given and persists HTTP validators and
// optional source-authored clock metadata (e.g., Reader.Output.SourceAsOf).
func PutFilesWithMeta(project, name string, files []File, meta PutMeta) (changed bool, err error) {
	unlock, err := lockState(project, name)
	if err != nil {
		return false, err
	}
	defer unlock()

	now := time.Now().UTC()
	s := GetState(project, name)
	prev, prevDir := latestIndex(project, name)
	policy := cleanRobotsPolicy(meta.RobotsPolicy)
	asOf, basis := meta.sourceDate()
	idx := index{Paths: map[string]entry{}, RobotsPolicy: policy, SourceAsOf: asOf, SourceAsOfBasis: basis}
	blobs := map[string][]byte{}
	for _, f := range files {
		sum := sha256.Sum256(f.Content)
		sha := hex.EncodeToString(sum[:])
		idx.Paths[f.Path] = entry{SHA256: sha, Bytes: len(f.Content), MIMEType: f.MIMEType}
		blobs[sha] = f.Content
	}
	idx.ContentRootSHA256 = ComputeContentRoot(idx.Paths)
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
		for sha, content := range blobs {
			if err := WriteSharedBlob(sha, content); err != nil {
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
			recordRemovalsLocked(project, name, s.Versions, now, prevDir, prev, idx, blobs)
		}
	} else if err := setIndexPolicy(prevDir, prev, policy); err != nil {
		// The same bytes were fetched again: the newest version now carries this fetch's policy.
		return false, err
	}
	s.NextAttempt = time.Time{}
	s.LastAttempt, s.LastSuccess, s.FreshAsOf = now, now, now
	s.Failures = 0
	s.ConsecutiveFailures = 0
	s.Errors = nil
	s.RelocationHint = nil
	s.ContentRootSHA256 = idx.ContentRootSHA256
	s.ETag = strings.TrimSpace(meta.ETag)
	s.LastModified = strings.TrimSpace(meta.LastModified)
	s.RobotsPolicy = policy
	// The date belongs to this content: one the source no longer gives is not kept for it.
	s.SourceAsOf, s.SourceAsOfBasis = asOf, basis
	if meta.Recipe != nil {
		if merged, rerr := normalizeAndMergeRecipe(s.Recipe, *meta.Recipe, now); rerr == nil {
			s.Recipe = merged
		}
	}
	if err := putState(project, name, s); err != nil {
		return changed, err
	}
	return changed, pruneModule(project, name)
}

// TouchNotModified records a successful HTTP 304 Not Modified conditional poll against an existing
// stored snapshot: it refreshes fresh_as_of, clears prior errors, updates any refreshed validators,
// and leaves versions, changed_since, and stored blobs untouched. Fails closed when no baseline
// snapshot is stored yet.
func TouchNotModified(project, name, etag, lastModified string) error {
	return TouchNotModifiedWithMeta(project, name, PutMeta{ETag: etag, LastModified: lastModified})
}

// storedWithin is more than the time from an answer to its version: the rest of the transfer, a
// reader that takes a while, and the difference between the clock of the source and this one.
const storedWithin = 5 * time.Minute

// TouchNotModifiedWithMeta is TouchNotModified that also records the robots policy in force
// for the 304 poll ("" when robots.txt was enforced, "operator_opt_out" when skipped; DR-011),
// on the module state and on the newest version, which the poll confirmed.
func TouchNotModifiedWithMeta(project, name string, meta PutMeta) error {
	unlock, err := lockState(project, name)
	if err != nil {
		return err
	}
	defer unlock()

	prev, prevDir := latestIndex(project, name)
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
	s.Failures = 0
	s.ConsecutiveFailures = 0
	s.Errors = nil
	s.RelocationHint = nil
	if v := strings.TrimSpace(meta.ETag); v != "" {
		s.ETag = v
	}
	if v := strings.TrimSpace(meta.LastModified); v != "" {
		s.LastModified = v
	}
	if s.Recipe != nil {
		s.Recipe.Criteria.ConsecutiveOK++
		s.Recipe.Criteria.VerifiedAt = now
	}
	// The content is the same, and so is the date it has, unless the source gives it a new one. A
	// header is no newer word than what was read from the content itself. Content without a date
	// was stored by a TIDED that kept none, or it came with the time of its answer, which is no date
	// of the content. That time is behind this 304 too, and it is not behind the capture.
	captured, known := versionTime(prevDir)
	switch asOf, basis := meta.sourceDate(); {
	case basis == "":
	case s.SourceAsOfBasis == basis, s.SourceAsOfBasis == "" && known && asOf.Before(captured.Add(-storedWithin)):
		s.SourceAsOf, s.SourceAsOfBasis = asOf, basis
	}
	s.RobotsPolicy = cleanRobotsPolicy(meta.RobotsPolicy)
	// A 304 confirms the newest version, so that version carries this poll's policy.
	if err := setIndexPolicy(prevDir, prev, s.RobotsPolicy); err != nil {
		return err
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

// LatestVersionTime returns the UTC capture timestamp of the module's newest stored version
// (derived from its version directory name), or (zero, false) when nothing is stored.
func LatestVersionTime(project, name string) (time.Time, bool) {
	idx, dir := latestIndex(project, name)
	if idx == nil || dir == "" {
		return time.Time{}, false
	}
	return versionTime(dir)
}

// versionTime returns when the version in dir was captured, which is the name of dir.
func versionTime(dir string) (time.Time, bool) {
	ts, err := time.Parse("2006-01-02T15-04-05.000000000Z", filepath.Base(dir))
	if err != nil {
		return time.Time{}, false
	}
	return ts.UTC(), true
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
	unlock, err := lockState(project, name)
	if err != nil {
		return nil, "", err
	}
	defer unlock()

	idx, dir := latestIndex(project, name)
	if idx == nil {
		return nil, "", fmt.Errorf("module %s/%s has no stored version yet", project, name)
	}
	e, ok := idx.Paths[path]
	if !ok {
		return nil, "", fmt.Errorf("module %s/%s has no path %q", project, name, path)
	}
	content, err := ReadBlob(dir, e.SHA256)
	return content, e.MIMEType, err
}

// Latest returns the index for news, package/screenshot/tooled bundles, and single-path modules.
// Other multi-path modules (such as folders and pages) return joined content, each under a "## <path>" line.
// Reads consistently from a single version snapshot under the per-module lock.
func Latest(project, name string) ([]byte, string, error) {
	unlock, err := lockState(project, name)
	if err != nil {
		return nil, "", err
	}
	defer unlock()

	idx, dir := latestIndex(project, name)
	if idx == nil || len(idx.Paths) == 0 {
		return nil, "", fmt.Errorf("module %s/%s has no stored version yet", project, name)
	}
	if m, err := Get(project, name); err == nil && (m.Shape == "news" || m.Capture == "package" || m.Capture == "screenshot" || len(m.Tools) > 0 || m.Reader != "") {
		if e, ok := idx.Paths[Path]; ok {
			content, rerr := ReadBlob(dir, e.SHA256)
			if rerr == nil {
				return content, e.MIMEType, nil
			}
		}
	}
	paths := make([]string, 0, len(idx.Paths))
	for p := range idx.Paths {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	if len(paths) == 1 {
		e := idx.Paths[paths[0]]
		content, rerr := ReadBlob(dir, e.SHA256)
		return content, e.MIMEType, rerr
	}
	var b []byte
	for _, p := range paths {
		e := idx.Paths[p]
		c, rerr := ReadBlob(dir, e.SHA256)
		if rerr != nil {
			return nil, "", rerr
		}
		b = append(b, []byte("## "+p+"\n")...)
		b = append(b, c...)
		if len(c) == 0 || c[len(c)-1] != '\n' {
			b = append(b, '\n')
		}
	}
	return b, "text/plain", nil
}

// EvaluateFreshness compiles and evaluates m.Freshness at now against state s.
// When m.Freshness is nil, it still returns a compiled 24x7 evaluation using m.Schedule.
func EvaluateFreshness(m Module, s State, now time.Time) freshness.EvalResult {
	sched, _ := time.ParseDuration(m.Schedule)
	comp, err := freshness.Compile(m.Freshness, sched)
	if err != nil {
		comp, _ = freshness.Compile(nil, sched)
	}
	verTime, _ := LatestVersionTime(m.Project, m.Name)
	return comp.Evaluate(freshness.EvalInput{
		Now:                 now.UTC(),
		Schedule:            sched,
		FreshAsOf:           s.FreshAsOf,
		ChangedSince:        s.ChangedSince,
		VersionCapturedAt:   verTime,
		SourceAsOf:          s.SourceAsOf,
		LastAttempt:         s.LastAttempt,
		InvalidatedAt:       s.InvalidatedAt,
		HasErrors:           len(s.Errors) > 0,
		ConsecutiveFailures: s.ConsecutiveFailures,
	})
}

// Stale reports whether the module should be treated as stale. When [module.freshness] is
// configured, staleness follows the 63-bit active-window evaluation (so closed windows hold fresh
// snapshots without false STALE alerts); otherwise it uses schedule elapsed time and errors.
func Stale(m Module, s State) bool {
	if m.Freshness != nil {
		return EvaluateFreshness(m, s, time.Now().UTC()).Tier != freshness.TierFresh
	}
	if len(s.Errors) > 0 {
		return true
	}
	if !s.InvalidatedAt.IsZero() && s.InvalidatedAt.After(s.FreshAsOf) {
		return true
	}
	d, err := time.ParseDuration(m.Schedule)
	if err != nil || s.LastSuccess.IsZero() {
		return true
	}
	return time.Since(s.LastSuccess) > d
}

// Due reports whether the scheduler should fetch the module now: it is stale/due and not inside a
// retry delay recorded by a failed attempt.
func Due(m Module, s State, now time.Time) bool {
	return IsDue(m, s, now)
}

// IsDue reports whether the keeper should poll module m at now. Respects [module.freshness]
// active windows, background_refresh, hold_for, retry pacing, and explicit NextAttempt backoff.
func IsDue(m Module, s State, now time.Time) bool {
	return IsDueWithLead(m, s, now, 0)
}

// IsDueWithLead reports whether the keeper should poll module m at now, allowing a proactive
// lookahead of up to lead (capped at half the module's schedule) for plain schedule-driven
// modules so fixed-tick daemons refresh before a module slips into STALE between ticks.
// Modules with an explicit [module.freshness] contract always evaluate at exact now so
// active-window boundaries are never crossed early.
func IsDueWithLead(m Module, s State, now time.Time, lead time.Duration) bool {
	if !s.NextAttempt.IsZero() && s.NextAttempt.After(now) {
		return false
	}
	if m.Freshness != nil {
		return EvaluateFreshness(m, s, now).ShouldPoll
	}
	if len(s.Errors) > 0 {
		return true
	}
	if !s.InvalidatedAt.IsZero() && s.InvalidatedAt.After(s.FreshAsOf) {
		return true
	}
	d, err := time.ParseDuration(m.Schedule)
	if err != nil || s.LastSuccess.IsZero() {
		return true
	}
	if lead > 0 {
		maxLead := d / 2
		if maxLead <= 0 {
			lead = 0
		} else if lead > maxLead {
			lead = maxLead
		}
		return now.Sub(s.LastSuccess)+lead > d
	}
	return now.Sub(s.LastSuccess) > d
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
