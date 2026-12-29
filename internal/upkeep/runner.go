package upkeep

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func execute(w *workspace, s *Status, f *fetcher) error {
	if w.c.Paused {
		return errors.New("upkeep is paused; resume before checking")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	started := time.Now()
	s.LastRunAt = stamp(started)
	s.NextRunAt = stamp(started.Add(time.Duration(w.c.IntervalSeconds) * time.Second))
	var failures []string
	for i, src := range w.c.Sources {
		if f.daemon {
			s.HeartbeatAt = stamp(time.Now())
		}
		v := &s.Sources[i]
		v.State = "checking"
		v.LastAttemptAt = stamp(time.Now())
		v.Error = ""
		if err := atomicJSON(w.root, w.file("status.json"), s); err != nil {
			return err
		}
		raw, article, err := f.article(ctx, src.URL)
		if err == nil {
			version, rawHash := digest(article), digest(raw)
			// Raw changes such as page chrome remain separately addressable without inventing a content change.
			base := w.file(filepath.Join("captures", src.ID, version))
			capture := filepath.ToSlash(filepath.Join(base, rawHash+".html"))
			reader := filepath.ToSlash(filepath.Join(base, "article.md"))
			if err = immutable(w.root, capture, raw); err == nil {
				err = immutable(w.root, reader, article)
			}
			if err == nil {
				now := stamp(time.Now())
				if v.SourceVersion != "" && v.SourceVersion != version {
					v.LastChangedAt = now
				}
				v.State = "current"
				v.SourceVersion = version
				v.CapturePath = capture
				v.CaptureSHA256 = rawHash
				v.ReadablePath = reader
				v.LastSuccessAt = now
			}
		}
		if err != nil {
			v.State = "error"
			v.Error = err.Error()
			failures = append(failures, src.ID+": "+err.Error())
		}
		if err := atomicJSON(w.root, w.file("status.json"), s); err != nil {
			return err
		}
	}
	run := struct {
		Schema       string         `json:"schema"`
		ConnectionID string         `json:"connectionId"`
		StartedAt    string         `json:"startedAt"`
		CompletedAt  string         `json:"completedAt"`
		OK           bool           `json:"ok"`
		Sources      []SourceStatus `json:"sources"`
	}{"tided.upkeep-run/v1", s.ConnectionID, stamp(started), stamp(time.Now()), len(failures) == 0, s.Sources}
	if err := atomicJSON(w.root, w.file("runs/"+started.UTC().Format("20060102T150405.000000000")+"-"+token()+".json"), run); err != nil {
		return aboutFile(w.file("runs"), err) // the record has a new name at every run
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}

func changePause(w *workspace, s *Status, paused bool) error {
	w.c.Paused = paused
	s.Paused = paused
	if paused {
		s.NextRunAt = ""
		for i := range s.Sources {
			s.Sources[i].State = "paused"
		}
	} else {
		s.NextRunAt = stamp(time.Now())
		for i := range s.Sources {
			v := &s.Sources[i]
			if v.Error != "" {
				v.State = "error"
			} else if v.SourceVersion != "" {
				v.State = "current"
			} else {
				v.State = "pending"
			}
		}
	}
	// Preserve configuration extensions owned by enrollment; change only the pause policy.
	var config map[string]json.RawMessage
	if err := readJSON(w.root, w.file("connection.json"), &config); err != nil {
		return err
	}
	config["paused"], _ = json.Marshal(paused)
	return atomicJSON(w.root, w.file("connection.json"), config)
}

func requests(w *workspace, s *Status, f *fetcher) error {
	dir := w.file("requests")
	if err := w.root.MkdirAll(dir, 0700); err != nil {
		return err
	}
	d, err := w.root.Open(dir)
	if err != nil {
		return err
	}
	entries, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool {
		a, ae := entries[i].Info()
		b, be := entries[j].Info()
		if ae == nil && be == nil && !a.ModTime().Equal(b.ModTime()) {
			return a.ModTime().Before(b.ModTime())
		}
		return entries[i].Name() < entries[j].Name()
	})
	processed := 0
	for _, entry := range entries {
		name := entry.Name()
		id := strings.TrimSuffix(name, ".json")
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || !safeID.MatchString(id) {
			continue
		}
		if _, err := w.root.Stat(w.file("results/" + name)); err == nil {
			continue
		}
		if processed >= 16 {
			break
		}
		processed++
		var req Request
		err = readJSON(w.root, filepath.Join(dir, name), &req)
		if err == nil && (req.Schema != "tided.upkeep-request/v1" || req.RequestID != id || req.ConnectionID != w.c.ConnectionID) {
			err = errors.New("request identity mismatch")
		}
		if err == nil {
			switch req.Operation {
			case "check":
				err = execute(w, s, f)
			case "pause":
				err = changePause(w, s, true)
			case "resume":
				err = changePause(w, s, false)
			default:
				err = errors.New("unsupported upkeep operation")
			}
		}
		res := Result{RequestID: id, Operation: req.Operation, CompletedAt: stamp(time.Now()), OK: err == nil}
		if err != nil {
			res.Error = err.Error()
		}
		if e := atomicJSON(w.root, w.file("status.json"), s); e != nil {
			return e
		}
		if e := atomicJSON(w.root, w.file("results/"+name), res); e != nil {
			return e
		}
	}
	return nil
}

// Operate changes only a declared bridge. Source-note content is never written.
func Operate(manifest, operation string) (Status, error) {
	return operate(manifest, operation, newFetcher())
}
func operate(manifest, operation string, f *fetcher) (Status, error) {
	w, err := open(manifest)
	if err != nil {
		return Status{}, err
	}
	defer w.root.Close()
	if operation == "status" {
		return w.status()
	}
	unlock, err := w.lock()
	if err != nil {
		return Status{}, fmt.Errorf("upkeep is busy: %w", err)
	}
	defer unlock()
	// Revalidate after acquiring the cross-process lock so a concurrent pause cannot be lost.
	fresh, err := open(manifest)
	if err != nil {
		return Status{}, err
	}
	defer fresh.root.Close()
	w = fresh
	s, err := w.status()
	if err != nil {
		return s, err
	}
	switch operation {
	case "check":
		err = execute(w, &s, f)
	case "pause":
		err = changePause(w, &s, true)
	case "resume":
		err = changePause(w, &s, false)
	case "tick":
		f.daemon = true
		s.HeartbeatAt = stamp(time.Now())
		err = requests(w, &s, f)
		if err == nil && !w.c.Paused {
			next, e := time.Parse(time.RFC3339Nano, s.NextRunAt)
			if e != nil || !time.Now().Before(next) {
				err = execute(w, &s, f)
			}
		}
	default:
		return s, errors.New("unsupported upkeep operation")
	}
	if f.daemon {
		s.HeartbeatAt = stamp(time.Now())
	}
	if e := atomicJSON(w.root, w.file("status.json"), s); e != nil {
		return s, e
	}
	return s, err
}

type registration struct {
	Schema       string `json:"schema"`
	Manifest     string `json:"manifest"`
	ConnectionID string `json:"connectionId"`
}

// Register persists a scheduled task. The caller starts the existing keeper daemon.
func Register(storeRoot, manifest string) error {
	w, err := open(manifest)
	if err != nil {
		return err
	}
	defer w.root.Close()
	if err = os.MkdirAll(filepath.Join(storeRoot, "upkeep"), 0700); err != nil {
		return err
	}
	r, err := os.OpenRoot(storeRoot)
	if err != nil {
		return err
	}
	defer r.Close()
	return atomicJSON(r, "upkeep/"+digest([]byte(w.manifest))+".json", registration{"tided.upkeep-registration/v1", w.manifest, w.c.ConnectionID})
}
func registrations(storeRoot string) ([]registration, error) {
	entries, err := os.ReadDir(filepath.Join(storeRoot, "upkeep"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(storeRoot)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out []registration
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var reg registration
		if err := readJSON(r, "upkeep/"+e.Name(), &reg); err != nil {
			return nil, err
		}
		if reg.Schema != "tided.upkeep-registration/v1" {
			return nil, errors.New("unknown upkeep registration")
		}
		out = append(out, reg)
	}
	return out, nil
}
func Tick(storeRoot string) error {
	regs, err := registrations(storeRoot)
	if err != nil {
		return err
	}
	var failures []string
	for _, reg := range regs {
		if _, err := Operate(reg.Manifest, "tick"); err != nil {
			failures = append(failures, reg.ConnectionID+": "+err.Error())
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}

type Job struct {
	Manifest string          `json:"manifest"`
	Status   Status          `json:"status"`
	Applied  json.RawMessage `json:"applied,omitempty"`
	Error    string          `json:"error,omitempty"`
}

// List exposes standing upkeep tasks; the preview can display this without executing a model job.
func List(storeRoot string) ([]Job, error) {
	regs, err := registrations(storeRoot)
	if err != nil {
		return nil, err
	}
	jobs := []Job{}
	for _, reg := range regs {
		j := Job{Manifest: reg.Manifest}
		w, e := open(reg.Manifest)
		if e == nil {
			j.Status, e = w.status()
			var applied json.RawMessage
			if ae := readJSON(w.root, w.file("applied.json"), &applied); ae == nil {
				j.Applied = applied
			}
			w.root.Close()
		}
		if e != nil {
			j.Error = e.Error()
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}
