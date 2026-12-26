// Package manifest reads tided.toml (docs/DESIGN.md §6.1): the project, its modules and its budget.
// The manifest is found by walking up from a directory, so `tided mcp` run anywhere inside a
// checkout serves that checkout's project.
package manifest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tided-io/tided/internal/budget"
	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/freshness"
	"github.com/tided-io/tided/internal/news"
	"github.com/tided-io/tided/internal/pagecomp"
	"github.com/tided-io/tided/internal/reader"
	"github.com/tided-io/tided/internal/store"
	"github.com/tided-io/tided/internal/weburl"
)

const FileName = "tided.toml"

type Project struct {
	Name string `toml:"name"`
}

type Module struct {
	News               *news.Config      `toml:"news"`
	Name               string            `toml:"name"`
	Source             string            `toml:"source"`
	Schedule           string            `toml:"schedule"`
	Shape              string            `toml:"shape"`
	Render             bool              `toml:"render"`
	MaxPages           int               `toml:"max_pages"`
	HostInterval       string            `toml:"host_interval"`
	MaxConcurrent      int               `toml:"max_concurrent"`
	Include            []string          `toml:"include"`
	Exclude            []string          `toml:"exclude"`
	Parsers            []string          `toml:"parsers"`
	Driver             string            `toml:"driver"`
	RenderWait         string            `toml:"render_wait"`
	Capture            string            `toml:"capture"`
	Tools              []string          `toml:"tools"`
	KeepVersions       *int              `toml:"keep_versions"` // nil = store.DefaultKeepVersions; set = at least 1
	Reader             string            `toml:"reader"`
	ReaderOptions      map[string]any    `toml:"reader_options"`
	KeepRaw            bool              `toml:"keep_raw"`
	Exposure           string            `toml:"exposure"`
	Freshness          *freshness.Config `toml:"freshness"` // optional [module.freshness] active-window bitmask
	HeadersEnv         map[string]string `toml:"headers_env"`
	FallbackDrivers    []string          `toml:"fallback_drivers"`
	FallbackRenderWait string            `toml:"fallback_render_wait"`
	WaitSelector       string            `toml:"wait_selector"`
	MinContentBytes    int               `toml:"min_content_bytes"`
}

// Budget is §6.4; every key optional, defaults as in §6.1. Enforced at M1.3.
type Budget struct {
	BytesPerFetch string `toml:"bytes_per_fetch"`
	BytesPerRead  string `toml:"bytes_per_read"`
	TokensPerRead int    `toml:"tokens_per_read"`
	TokensPerDay  int    `toml:"tokens_per_day"`
}

type Manifest struct {
	Project Project  `toml:"project"`
	Modules []Module `toml:"module"`
	Budget  Budget   `toml:"budget"`
	Path    string   `toml:"-"` // where it was read from
}

// Find walks up from dir to the root looking for tided.toml. "" when none.
func Find(dir string) string {
	dir, _ = filepath.Abs(dir)
	for {
		p := filepath.Join(dir, FileName)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// Load reads and validates a manifest file.
func Load(path string) (*Manifest, error) {
	var m Manifest
	metadata, err := toml.DecodeFile(path, &m)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, key := range metadata.Undecoded() {
		ks := key.String()
		if strings.HasPrefix(ks, "module.news.") {
			return nil, fmt.Errorf("%s: unknown news option %s", path, ks)
		}
		if strings.HasPrefix(ks, "module.freshness.") {
			return nil, fmt.Errorf("%s: unknown freshness option %s", path, ks)
		}
		return nil, fmt.Errorf("%s: unknown manifest option %s", path, ks)
	}
	m.Path = path
	if m.Project.Name == "" {
		m.Project.Name = filepath.Base(filepath.Dir(path))
	}
	if err := store.ValidateIdent(m.Project.Name); err != nil {
		return nil, fmt.Errorf("%s: project name: %w", path, err)
	}
	if err := store.DeclarableProject(m.Project.Name); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if m.Budget.BytesPerFetch == "" {
		m.Budget.BytesPerFetch = "8MB"
	}
	if m.Budget.BytesPerRead == "" {
		m.Budget.BytesPerRead = "256KB"
	}
	if m.Budget.TokensPerRead == 0 {
		m.Budget.TokensPerRead = 8000
	}
	if m.Budget.TokensPerDay == 0 {
		m.Budget.TokensPerDay = 400000
	}
	if m.Budget.TokensPerRead < 0 || m.Budget.TokensPerDay < 0 {
		return nil, fmt.Errorf("%s: budget token ceilings must be non-negative", path)
	}
	if _, err := budget.Parse(m.Budget.BytesPerFetch, m.Budget.BytesPerRead, m.Budget.TokensPerRead, m.Budget.TokensPerDay); err != nil {
		return nil, fmt.Errorf("%s: budget: %w", path, err)
	}
	seen := map[string]bool{}
	for i := range m.Modules {
		mod := &m.Modules[i]
		if mod.Name == "" || mod.Source == "" {
			return nil, fmt.Errorf("%s: module %d needs name and source", path, i+1)
		}
		if err := store.ValidateIdent(mod.Name); err != nil {
			return nil, fmt.Errorf("%s: module %d name: %w", path, i+1, err)
		}
		if seen[mod.Name] {
			return nil, fmt.Errorf("%s: module name %q declared twice", path, mod.Name)
		}
		seen[mod.Name] = true
		if mod.Schedule == "" {
			mod.Schedule = "1h"
		}
		if _, err := time.ParseDuration(mod.Schedule); err != nil {
			return nil, fmt.Errorf("%s: module %q schedule: %w", path, mod.Name, err)
		}
		if mod.Shape == "" {
			mod.Shape = "page"
		}
		if mod.KeepVersions != nil {
			if mod.Shape == "news" {
				return nil, fmt.Errorf("%s: module %q keep_versions does not apply to shape=news (news keeps its own bounded snapshots)", path, mod.Name)
			}
			if *mod.KeepVersions < 1 {
				return nil, fmt.Errorf("%s: module %q keep_versions %d: must be at least 1", path, mod.Name, *mod.KeepVersions)
			}
		}
		if err := reader.ValidateSlug(mod.Reader); err != nil {
			return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
		}
		if mod.Reader != "" {
			if mod.Shape == "folder" || mod.Shape == "news" || mod.Shape == "pages" {
				return nil, fmt.Errorf("%s: module %q reader %q applies only to single-resource HTTP shapes", path, mod.Name, mod.Reader)
			}
			if mod.Capture == fetch.CapturePackage || mod.Capture == fetch.CaptureScreenshot {
				return nil, fmt.Errorf("%s: module %q reader %q cannot be combined with capture=%s", path, mod.Name, mod.Reader, mod.Capture)
			}
			if fetch.IsExternalDriver(mod.Driver) {
				return nil, fmt.Errorf("%s: module %q reader %q cannot be combined with external driver %q", path, mod.Name, mod.Reader, mod.Driver)
			}
		}
		if len(mod.ReaderOptions) > 0 && mod.Reader == "" {
			return nil, fmt.Errorf("%s: module %q reader_options requires reader to be set", path, mod.Name)
		}
		if mod.KeepRaw && mod.Reader == "" {
			return nil, fmt.Errorf("%s: module %q keep_raw requires reader to be set", path, mod.Name)
		}
		switch mod.Exposure {
		case "", "default":
		case "structured":
			if mod.Reader == "" && mod.Shape != "components" && mod.Shape != "links" && mod.Shape != "json" {
				return nil, fmt.Errorf("%s: module %q exposure=structured requires a structured shape (components, links, json) or a reader", path, mod.Name)
			}
		default:
			return nil, fmt.Errorf("%s: module %q exposure %q: want default or structured", path, mod.Name, mod.Exposure)
		}
		if mod.News != nil && mod.Shape != "news" {
			return nil, fmt.Errorf("%s: module %q news options require shape=news", path, mod.Name)
		}
		if len(mod.Parsers) > 0 {
			if mod.Shape != "components" && mod.Capture != fetch.CapturePackage {
				return nil, fmt.Errorf("%s: module %q parsers option requires shape=components or capture=package", path, mod.Name)
			}
			if _, err := pagecomp.ParseModuleSelection(mod.Parsers); err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
		}
		if mod.Driver != "" || mod.RenderWait != "" || mod.Capture != "" || len(mod.Tools) > 0 {
			if mod.Shape == "folder" || mod.Shape == "news" {
				return nil, fmt.Errorf("%s: module %q: driver, render_wait, capture, and tools apply only to HTTP shapes", path, mod.Name)
			}
			if err := fetch.ValidateDriver(mod.Driver); err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
			if _, err := fetch.ValidateRenderWait(mod.RenderWait); err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
			if err := fetch.ValidateCapture(mod.Capture); err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
			tools, err := fetch.ValidateTools(mod.Tools)
			if err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
			mod.Tools = tools
			if mod.Shape == "pages" && (mod.Capture == fetch.CapturePackage || mod.Capture == fetch.CaptureScreenshot || len(mod.Tools) > 0) {
				return nil, fmt.Errorf("%s: module %q: shape=pages supports capture=snapshot without single-page tools", path, mod.Name)
			}
		}
		switch mod.Shape {
		case "news":
			config := news.Config{}
			if mod.News != nil {
				config = *mod.News
			}
			if err := config.Validate(mod.Source); err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
			if d, _ := time.ParseDuration(mod.Schedule); d <= 0 {
				return nil, fmt.Errorf("news schedule must be positive")
			}
		case "page", "pages", "raw", "feed", "json", "links", "components":
			if err := weburl.Check(mod.Source); err != nil {
				return nil, fmt.Errorf("%s: module %q source %q: a %s module needs an http(s) source the keeper can parse: %w", path, mod.Name, mod.Source, mod.Shape, err)
			}
			if mod.HostInterval != "" {
				d, err := time.ParseDuration(mod.HostInterval)
				if err != nil || d < 0 {
					return nil, fmt.Errorf("%s: module %q host_interval %q: want non-negative Go duration", path, mod.Name, mod.HostInterval)
				}
			}
			if mod.MaxPages < 0 {
				return nil, fmt.Errorf("%s: module %q max_pages %d: must be non-negative", path, mod.Name, mod.MaxPages)
			}
			if mod.MaxConcurrent < 0 {
				return nil, fmt.Errorf("%s: module %q max_concurrent %d: must be non-negative", path, mod.Name, mod.MaxConcurrent)
			}
			for _, pat := range mod.Include {
				if _, err := regexp.Compile(pat); err != nil {
					return nil, fmt.Errorf("%s: module %q include regex %q: %w", path, mod.Name, pat, err)
				}
			}
			for _, pat := range mod.Exclude {
				if _, err := regexp.Compile(pat); err != nil {
					return nil, fmt.Errorf("%s: module %q exclude regex %q: %w", path, mod.Name, pat, err)
				}
			}
		case "folder":
			// A folder source declared in tided.toml must stay confined inside the manifest's
			// directory (after resolving symlinks) so untrusted repos cannot exfiltrate ~/.ssh or /etc.
			baseDir, err := filepath.Abs(filepath.Dir(path))
			if err != nil {
				return nil, fmt.Errorf("%s: resolve manifest dir: %w", path, err)
			}
			baseReal, err := filepath.EvalSymlinks(baseDir)
			if err != nil {
				baseReal = baseDir
			}
			resolved := mod.Source
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Clean(filepath.Join(baseDir, resolved))
			}
			st, err := os.Stat(resolved)
			if err != nil || !st.IsDir() {
				return nil, fmt.Errorf("%s: module %q folder %q: not a directory", path, mod.Name, mod.Source)
			}
			targetReal, err := filepath.EvalSymlinks(resolved)
			if err != nil {
				return nil, fmt.Errorf("%s: module %q folder %q: %w", path, mod.Name, mod.Source, err)
			}
			rel, err := filepath.Rel(baseReal, targetReal)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
				return nil, fmt.Errorf("%s: module %q folder %q escapes manifest directory", path, mod.Name, mod.Source)
			}
			mod.Source = targetReal
			if mod.Schedule == "1h" {
				mod.Schedule = "10s" // refreshed on change: the daemon's tick re-reads it and stores only when it differs
			}
		default:
			return nil, fmt.Errorf("%s: module %q shape %q: want page, pages, raw, json, feed, links, components, folder or news", path, mod.Name, mod.Shape)
		}
		if len(mod.HeadersEnv) > 0 {
			if mod.Shape == "folder" || mod.Shape == "news" {
				return nil, fmt.Errorf("%s: module %q: headers_env applies only to HTTP shapes", path, mod.Name)
			}
			if err := fetch.ValidateHeadersEnv(mod.HeadersEnv); err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
		}
		if len(mod.FallbackDrivers) > 0 || mod.FallbackRenderWait != "" || mod.WaitSelector != "" || mod.MinContentBytes != 0 {
			if mod.Shape == "folder" || mod.Shape == "news" {
				return nil, fmt.Errorf("%s: module %q: fallback_drivers, fallback_render_wait, wait_selector, and min_content_bytes apply only to HTTP shapes", path, mod.Name)
			}
			norm, err := store.ValidateFallbackDrivers(mod.FallbackDrivers)
			if err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
			mod.FallbackDrivers = norm
			if _, err := fetch.ValidateRenderWait(mod.FallbackRenderWait); err != nil {
				return nil, fmt.Errorf("%s: module %q fallback_render_wait: %w", path, mod.Name, err)
			}
			if mod.MinContentBytes < 0 {
				return nil, fmt.Errorf("%s: module %q min_content_bytes %d: must be non-negative", path, mod.Name, mod.MinContentBytes)
			}
		}
		if mod.Freshness != nil {
			sched, _ := time.ParseDuration(mod.Schedule)
			if _, err := freshness.Compile(mod.Freshness, sched); err != nil {
				return nil, fmt.Errorf("%s: module %q: %w", path, mod.Name, err)
			}
		}
	}
	return &m, nil
}

// LoadFrom finds and loads the manifest for a directory; ErrNone when there is none.
var ErrNone = errors.New("no tided.toml found")

func LoadFrom(dir string) (*Manifest, error) {
	p := Find(dir)
	if p == "" {
		return nil, ErrNone
	}
	return Load(p)
}

// Apply writes every module of the manifest into the store under the project's name in batch.
func (m *Manifest) Apply() ([]store.Module, error) {
	if err := store.PutBudget(m.Project.Name, store.Budget(m.Budget)); err != nil {
		return nil, err
	}
	out := make([]store.Module, 0, len(m.Modules))
	for _, mod := range m.Modules {
		sm := store.Module{
			Project:            m.Project.Name,
			Name:               mod.Name,
			Source:             mod.Source,
			Schedule:           mod.Schedule,
			Shape:              mod.Shape,
			News:               mod.News,
			Render:             mod.Render,
			MaxPages:           mod.MaxPages,
			HostInterval:       mod.HostInterval,
			MaxConcurrent:      mod.MaxConcurrent,
			Include:            mod.Include,
			Exclude:            mod.Exclude,
			Parsers:            mod.Parsers,
			Driver:             mod.Driver,
			RenderWait:         mod.RenderWait,
			Capture:            mod.Capture,
			Tools:              mod.Tools,
			Reader:             mod.Reader,
			ReaderOptions:      mod.ReaderOptions,
			KeepRaw:            mod.KeepRaw,
			Exposure:           mod.Exposure,
			Freshness:          mod.Freshness,
			HeadersEnv:         mod.HeadersEnv,
			FallbackDrivers:    mod.FallbackDrivers,
			FallbackRenderWait: mod.FallbackRenderWait,
			WaitSelector:       mod.WaitSelector,
			MinContentBytes:    mod.MinContentBytes,
		}
		if mod.KeepVersions != nil {
			sm.KeepVersions = *mod.KeepVersions
		}
		out = append(out, sm)
	}
	if err := store.AddBatch(out); err != nil {
		return nil, err
	}
	return out, nil
}
