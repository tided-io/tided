package upkeep

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const articleFixture = `<html><nav>changing navigation</nav><article><h1 id="title">Sunday School</h1><p id="p1">This is a deliberately synthetic reference for testing preservation of an article's structure, links and complete readable content.</p><h2>Teacher responsibilities</h2><ul><li>Learn together with <a href="/study/scriptures/ot/dan/1?lang=eng">Daniel</a>.</li><li>Respect every learner.</li></ul><script>unsafe()</script></article></html>`

func fixture(t *testing.T) (string, string, *fetcher, *int, *string, *int) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".oakfall/tided")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	note := "References/handbook.md"
	os.MkdirAll(filepath.Join(root, "References"), 0700)
	os.WriteFile(filepath.Join(root, note), []byte("personal baseline stays byte exact"), 0600)
	c := Connection{Schema: "tided.upkeep/v1", ConnectionID: "fixture", Name: "Fixture upkeep", ProjectRoot: "../..", IntervalSeconds: 86400, Sources: []Source{{ID: "source-1", NotePath: note, URL: "https://www.churchofjesuschrist.org/study/manual/example", Adapter: "church-article"}}}
	b, _ := json.Marshal(c)
	manifest := filepath.Join(dir, "connection.json")
	os.WriteFile(manifest, b, 0600)
	calls, body, status := 0, articleFixture, 200
	f := newFetcher()
	f.delay = -1
	f.robots["https://www.churchofjesuschrist.org/robots.txt"] = []byte("User-agent: *\nAllow: /\n")
	f.client.Transport = transport(func(req *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"text/html"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return root, manifest, f, &calls, &body, &status
}

func TestArticleStructureAndRefusals(t *testing.T) {
	got, err := Article([]byte(articleFixture), "https://www.churchofjesuschrist.org/study/manual/example")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# Sunday School", "## Teacher responsibilities", "- Respect every learner.", "[Daniel](https://www.churchofjesuschrist.org/study/scriptures/ot/dan/1?lang=eng)", `<a id="p1"></a>`} {
		if !bytes.Contains(got, []byte(want)) {
			t.Fatalf("missing %s in %s", want, got)
		}
	}
	if strings.Contains(string(got), "unsafe") || strings.Contains(string(got), "navigation") {
		t.Fatal("non-article content leaked")
	}
	for _, bad := range []string{"<html>challenge</html>", "<article>short</article>", "<article>one</article><article>two</article>", "<article>" + strings.Repeat("x", maxReadable+1) + "</article>"} {
		if _, err := Article([]byte(bad), "https://www.churchofjesuschrist.org/"); err == nil {
			t.Fatal("bad source was accepted")
		}
	}
}
func TestVersionsFailuresAndPersonalOwnership(t *testing.T) {
	root, manifest, f, _, body, httpStatus := fixture(t)
	s, err := operate(manifest, "check", f)
	if err != nil {
		t.Fatal(err)
	}
	first := s.Sources[0]
	if first.State != "current" || first.LastSuccessAt == "" || first.LastChangedAt != "" {
		t.Fatalf("invalid baseline: %+v", first)
	}
	before, _ := os.ReadFile(filepath.Join(root, first.ReadablePath))
	*body = strings.Replace(articleFixture, "changing navigation", "new chrome", 1)
	s, err = operate(manifest, "check", f)
	if err != nil {
		t.Fatal(err)
	}
	same := s.Sources[0]
	if same.SourceVersion != first.SourceVersion || same.LastChangedAt != "" || same.LastSuccessAt == first.LastSuccessAt || same.CaptureSHA256 == first.CaptureSHA256 {
		t.Fatal("navigation-only check semantics wrong")
	}
	*body = strings.Replace(articleFixture, "Respect every learner.", "Include every learner.", 1)
	s, err = operate(manifest, "check", f)
	if err != nil {
		t.Fatal(err)
	}
	changed := s.Sources[0]
	if changed.SourceVersion == first.SourceVersion || changed.LastChangedAt == "" {
		t.Fatal("content change not retained")
	}
	old, _ := os.ReadFile(filepath.Join(root, first.ReadablePath))
	if !bytes.Equal(old, before) {
		t.Fatal("old artifact changed")
	}
	*httpStatus = 503
	s, err = operate(manifest, "check", f)
	if err == nil {
		t.Fatal("HTTP failure ignored")
	}
	if s.Sources[0].State != "error" || s.Sources[0].SourceVersion != changed.SourceVersion || s.Sources[0].LastSuccessAt != changed.LastSuccessAt {
		t.Fatal("failure destroyed last successful evidence")
	}
	note, _ := os.ReadFile(filepath.Join(root, "References/handbook.md"))
	if string(note) != "personal baseline stays byte exact" {
		t.Fatal("source note was modified")
	}
}
func TestPauseResumeMailboxAndRestart(t *testing.T) {
	root, manifest, f, calls, _, _ := fixture(t)
	if _, err := operate(manifest, "tick", f); err != nil {
		t.Fatal(err)
	}
	initial := *calls
	if _, err := operate(manifest, "tick", f); err != nil || *calls != initial {
		t.Fatal("not-due task fetched again after reopening")
	}
	reqDir := filepath.Join(root, ".oakfall/tided/requests")
	os.MkdirAll(reqDir, 0700)
	submit := func(id, op string) {
		b, _ := json.Marshal(Request{Schema: "tided.upkeep-request/v1", RequestID: id, ConnectionID: "fixture", Operation: op})
		os.WriteFile(filepath.Join(reqDir, id+".json"), b, 0600)
	}
	submit("request-1", "pause")
	s, err := operate(manifest, "tick", f)
	if err != nil || !s.Paused || s.Sources[0].State != "paused" {
		t.Fatalf("pause failed: %+v %v", s, err)
	}
	if _, err = operate(manifest, "check", f); err == nil || *calls != initial {
		t.Fatal("paused check ran")
	}
	submit("request-2", "resume")
	s, err = operate(manifest, "tick", f)
	if err != nil || s.Paused || *calls != initial+1 {
		t.Fatalf("resume failed: %v", err)
	}
	if _, err = operate(manifest, "tick", f); err != nil || *calls != initial+1 {
		t.Fatal("mailbox request replayed")
	}
	for _, id := range []string{"request-1", "request-2"} {
		b, err := os.ReadFile(filepath.Join(root, ".oakfall/tided/results", id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var r Result
		json.Unmarshal(b, &r)
		if !r.OK {
			t.Fatal(string(b))
		}
	}
	w, _ := open(manifest)
	s, _ = w.status()
	s.NextRunAt = stamp(time.Now().Add(-time.Minute))
	atomicJSON(w.root, w.file("status.json"), s)
	w.root.Close()
	if _, err = operate(manifest, "tick", f); err != nil || *calls != initial+2 {
		t.Fatal("persisted overdue task not resumed")
	}
}
func TestScopedPathsAndLock(t *testing.T) {
	root, manifest, f, _, _, _ := fixture(t)
	w, err := open(manifest)
	if err != nil {
		t.Fatal(err)
	}
	defer w.root.Close()
	unlock, err := w.lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = operate(manifest, "check", f); err == nil {
		t.Fatal("concurrent mutation accepted")
	}
	unlock()
	outside := t.TempDir()
	if err = os.Symlink(outside, filepath.Join(root, ".oakfall/tided/captures")); err != nil {
		t.Fatal(err)
	}
	if _, err = operate(manifest, "check", f); err == nil {
		t.Fatal("symlink escape accepted")
	}
	files, _ := os.ReadDir(outside)
	if len(files) != 0 {
		t.Fatal("wrote outside project root")
	}
	w.c.Sources[0].NotePath = "../outside.md"
	atomicJSON(w.root, w.file("connection.json"), w.c)
	if _, err = open(manifest); err == nil {
		t.Fatal("traversal accepted")
	}
}
func TestNetworkScopeRobotsAndSize(t *testing.T) {
	for _, u := range []string{"http://www.churchofjesuschrist.org/a", "https://evil.example/a", "https://www.churchofjesuschrist.org:444/a", "https://user@www.churchofjesuschrist.org/a"} {
		if allowedURL(u) {
			t.Fatal("accepted " + u)
		}
	}
	if ok, _ := robotsPolicy("User-agent: *\nDisallow: /study\nAllow: /study/ok\n", "/study/no", ""); ok {
		t.Fatal("disallow ignored")
	}
	if ok, _ := robotsPolicy("User-agent: *\nDisallow: /study\nAllow: /study/ok\n", "/study/ok", ""); !ok {
		t.Fatal("longer allow ignored")
	}
	if ok, _ := robotsPolicy("User-agent: *\nDisallow: /\nUser-agent: tided\nAllow: /\n", "/study", ""); !ok {
		t.Fatal("specific user agent ignored")
	}
	_, manifest, f, calls, body, _ := fixture(t)
	f.robots["https://www.churchofjesuschrist.org/robots.txt"] = []byte("User-agent: *\nDisallow: /\n")
	if _, err := operate(manifest, "check", f); err == nil || *calls != 0 {
		t.Fatal("disallowed source fetched")
	}
	f.robots["https://www.churchofjesuschrist.org/robots.txt"] = nil
	*body = strings.Repeat("x", maxBody+1)
	if _, err := operate(manifest, "check", f); err == nil {
		t.Fatal("oversized response accepted")
	}
}
func TestRegistrationAndList(t *testing.T) {
	_, manifest, f, _, _, _ := fixture(t)
	store := t.TempDir()
	if err := Register(store, manifest); err != nil {
		t.Fatal(err)
	}
	if err := Register(store, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := operate(manifest, "tick", f); err != nil {
		t.Fatal(err)
	}
	jobs, err := List(store)
	if err != nil || len(jobs) != 1 || jobs[0].Status.ConnectionID != "fixture" {
		t.Fatalf("registration: %+v %v", jobs, err)
	}
	if err := Tick(store); err != nil {
		t.Fatal(err)
	} // Not due: no live network calls.
}

// The daemon writes the same fault in passes that follow each other once, and it can only know a
// fault by its text. A write that fails names the file, not the temporary one beside it.
func TestAWriteThatFailsNamesTheFile(t *testing.T) {
	r, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.MkdirAll("a-folder/with-content", 0700); err != nil {
		t.Fatal(err)
	}
	// A name with no room for the temporary file's ending fails when that file is opened, and a
	// folder in the way fails the rename.
	for _, p := range []string{strings.Repeat("n", 250), "a-folder"} {
		first, second := atomicBytes(r, p, []byte("x")), atomicBytes(r, p, []byte("x"))
		if first == nil || second == nil || first.Error() != second.Error() || !strings.Contains(first.Error(), " "+p+": ") {
			t.Errorf("two writes that fail alike: %v / %v, want the same words about %s", first, second, p)
		}
	}
	if err := atomicBytes(r, "a-file", []byte("x")); err != nil {
		t.Errorf("a write that works: %v", err)
	}
}

// The record of a run has a new name at every run, so a folder that takes none is named instead.
func TestARunWithoutARecordFailsInTheSameWords(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("no folder refuses a new file here")
	}
	root, manifest, f, _, _, _ := fixture(t)
	runs := filepath.Join(root, ".oakfall/tided/runs")
	if err := os.Mkdir(runs, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runs, 0700) })
	_, first := operate(manifest, "check", f)
	_, second := operate(manifest, "check", f)
	if first == nil || second == nil || first.Error() != second.Error() || !strings.Contains(first.Error(), "/runs: ") {
		t.Errorf("two runs whose record cannot be written: %v / %v, want the same words about the folder", first, second)
	}
}
