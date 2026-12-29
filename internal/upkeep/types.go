// Package upkeep maintains explicitly enrolled public reference sources. It never writes notes.
package upkeep

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const maxSources = 16
const maxJSON = 1 << 20
const maxBody = 8 << 20
const maxReadable = 128 << 10

type Source struct {
	ID       string `json:"id"`
	NotePath string `json:"notePath"`
	URL      string `json:"url"`
	Adapter  string `json:"adapter"`
}
type Connection struct {
	Schema          string   `json:"schema"`
	ConnectionID    string   `json:"connectionId"`
	Name            string   `json:"name"`
	ProjectRoot     string   `json:"projectRoot"`
	Timezone        string   `json:"timezone,omitempty"`
	IntervalSeconds int      `json:"intervalSeconds"`
	Paused          bool     `json:"paused"`
	Sources         []Source `json:"sources"`
}
type SourceStatus struct {
	ID            string `json:"id"`
	NotePath      string `json:"notePath"`
	URL           string `json:"url"`
	State         string `json:"state"`
	LastAttemptAt string `json:"lastAttemptAt,omitempty"`
	LastSuccessAt string `json:"lastSuccessAt,omitempty"`
	LastChangedAt string `json:"lastChangedAt,omitempty"`
	SourceVersion string `json:"sourceVersion,omitempty"`
	CapturePath   string `json:"capturePath,omitempty"`
	CaptureSHA256 string `json:"captureSha256,omitempty"`
	ReadablePath  string `json:"readablePath,omitempty"`
	Error         string `json:"error,omitempty"`
}
type Status struct {
	Schema          string         `json:"schema"`
	ConnectionID    string         `json:"connectionId"`
	Name            string         `json:"name"`
	Mode            string         `json:"mode"`
	Paused          bool           `json:"paused"`
	IntervalSeconds int            `json:"intervalSeconds"`
	HeartbeatAt     string         `json:"heartbeatAt,omitempty"`
	LastRunAt       string         `json:"lastRunAt,omitempty"`
	NextRunAt       string         `json:"nextRunAt,omitempty"`
	Sources         []SourceStatus `json:"sources"`
}
type Request struct {
	Schema       string `json:"schema"`
	RequestID    string `json:"requestId"`
	ConnectionID string `json:"connectionId"`
	Operation    string `json:"operation"`
}
type Result struct {
	RequestID   string `json:"requestId"`
	Operation   string `json:"operation"`
	CompletedAt string `json:"completedAt"`
	OK          bool   `json:"ok"`
	Error       string `json:"error,omitempty"`
}
type workspace struct {
	root     *os.Root // Artifact operations cannot escape this root even via symlinks.
	dir      string   // relative bridge directory
	manifest string
	c        Connection
}

var safeID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,99}$`)

func allowedURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host == "www.churchofjesuschrist.org" && u.User == nil && u.Fragment == "" && strings.HasPrefix(u.Path, "/")
}
func relative(p string) bool {
	return p != "" && filepath.IsLocal(p) && p != "." && !strings.Contains(p, "\\") && filepath.ToSlash(filepath.Clean(p)) == p
}
func readJSON(r *os.Root, p string, v any) error {
	f, err := r.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxJSON+1))
	if err != nil {
		return err
	}
	if len(b) > maxJSON {
		return errors.New("JSON exceeds size limit")
	}
	return json.Unmarshal(b, v)
}
func open(manifest string) (*workspace, error) {
	abs, err := filepath.Abs(manifest)
	if err != nil {
		return nil, err
	}
	// Resolve the bridge location once; all subsequent IO uses directory-scoped handles.
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	dr, err := os.OpenRoot(filepath.Dir(abs))
	if err != nil {
		return nil, err
	}
	var c Connection
	err = readJSON(dr, filepath.Base(abs), &c)
	dr.Close()
	if err != nil {
		return nil, err
	}
	if c.Schema != "tided.upkeep/v1" || !safeID.MatchString(c.ConnectionID) || c.Name == "" {
		return nil, errors.New("invalid upkeep connection identity")
	}
	if c.IntervalSeconds < 60 || c.IntervalSeconds > 31*86400 {
		return nil, errors.New("intervalSeconds must be between 60 and 2678400")
	}
	if len(c.Sources) == 0 || len(c.Sources) > maxSources {
		return nil, errors.New("connection needs 1 to 16 explicit sources")
	}
	rootPath := c.ProjectRoot
	if !filepath.IsAbs(rootPath) {
		rootPath = filepath.Join(filepath.Dir(abs), rootPath)
	}
	rootPath, err = filepath.EvalSymlinks(rootPath)
	if err != nil {
		return nil, err
	}
	dir, err := filepath.Rel(rootPath, filepath.Dir(abs))
	if err != nil || !relative(filepath.ToSlash(dir)) {
		return nil, errors.New("bridge must be inside project root")
	}
	if filepath.ToSlash(dir) != ".oakfall/tided" {
		return nil, errors.New("bridge must be project-relative .oakfall/tided")
	}
	r, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	w := &workspace{root: r, dir: filepath.ToSlash(dir), manifest: abs, c: c}
	seen := map[string]bool{}
	for _, s := range c.Sources {
		if !safeID.MatchString(s.ID) || seen[s.ID] || !relative(s.NotePath) || s.Adapter != "church-article" || !allowedURL(s.URL) {
			r.Close()
			return nil, fmt.Errorf("invalid source binding %q", s.ID)
		}
		if strings.HasPrefix(s.NotePath, ".oakfall/") {
			r.Close()
			return nil, errors.New("source note cannot be inside the bridge")
		}
		// Validate readability and in-root resolution; contents are never interpreted or written.
		f, e := r.Open(s.NotePath)
		if e != nil {
			r.Close()
			return nil, fmt.Errorf("source note %s: %w", s.ID, e)
		}
		f.Close()
		seen[s.ID] = true
	}
	return w, nil
}
func token() string                       { var b [12]byte; _, _ = rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func stamp(t time.Time) string            { return t.UTC().Format(time.RFC3339Nano) }
func (w *workspace) file(p string) string { return filepath.ToSlash(filepath.Join(w.dir, p)) }
func atomicJSON(r *os.Root, p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicBytes(r, p, append(b, '\n'))
}
func atomicBytes(r *os.Root, p string, b []byte) error {
	if err := r.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	tmp := p + ".tmp-" + token()
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return aboutFile(p, err)
	}
	defer r.Remove(tmp)
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return aboutFile(p, err)
	}
	if closeErr != nil {
		return aboutFile(p, closeErr)
	}
	return aboutFile(p, r.Rename(tmp, p))
}

// aboutFile makes an error of a write name p. The system names the file it was writing, a temporary
// one with a new name at every write, and a fault that stays has to read the same each time.
func aboutFile(p string, err error) error {
	var path *os.PathError
	var link *os.LinkError
	switch {
	case errors.As(err, &path):
		return &os.PathError{Op: path.Op, Path: p, Err: path.Err}
	case errors.As(err, &link):
		return &os.PathError{Op: link.Op, Path: p, Err: link.Err}
	}
	return err
}
func immutable(r *os.Root, p string, b []byte) error {
	if err := r.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	f, err := r.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		old, e := r.ReadFile(p)
		if e != nil {
			return e
		}
		if string(old) != string(b) {
			return errors.New("immutable artifact hash collision")
		}
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	return ce
}
func (w *workspace) status() (Status, error) {
	s := Status{Schema: "tided.upkeep-status/v1", ConnectionID: w.c.ConnectionID, Name: w.c.Name, Mode: "scheduled", Paused: w.c.Paused, IntervalSeconds: w.c.IntervalSeconds}
	var old Status
	err := readJSON(w.root, w.file("status.json"), &old)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	if err == nil && old.ConnectionID != s.ConnectionID {
		return s, errors.New("status belongs to another connection")
	}
	s.HeartbeatAt, s.LastRunAt, s.NextRunAt = old.HeartbeatAt, old.LastRunAt, old.NextRunAt
	for _, src := range w.c.Sources {
		state := SourceStatus{ID: src.ID, NotePath: src.NotePath, URL: src.URL, State: "pending"}
		for _, prev := range old.Sources {
			if prev.ID == src.ID && prev.URL == src.URL {
				state = prev
				state.NotePath = src.NotePath
				break
			}
		}
		if w.c.Paused {
			state.State = "paused"
		}
		s.Sources = append(s.Sources, state)
	}
	return s, nil
}
