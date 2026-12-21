package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tided-io/tided/internal/news"
	"github.com/tided-io/tided/internal/upkeep"
)

func TestNewsAndUpkeepIsolatedWorkerSubprocessesAndUA(t *testing.T) {
	if os.Getenv("TIDED_CI_SKIP_LOOPBACK") == "1" {
		t.Skip("requires loopback HTTP")
	}
	t.Setenv("TIDED_ALLOW_LOOPBACK", "1")
	t.Setenv("TIDED_HOME", t.TempDir())

	bin := filepath.Join(t.TempDir(), "tided-m2-iso")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build tided binary: %v\n%s", err, out)
	}

	var newsUA, upkeepUA atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			_, _ = w.Write([]byte("User-agent: *\nAllow: /\n"))
			return
		}
		if r.URL.Path == "/feed.xml" {
			newsUA.Store(r.Header.Get("User-Agent"))
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Feed</title><item><title>Story 1</title><link>` + "http://" + r.Host + `/story1</link><pubDate>Sun, 20 Dec 2026 12:00:00 GMT</pubDate></item></channel></rss>`))
			return
		}
		if r.URL.Path == "/story1" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Story 1</title></head><body><article><h1>Story 1</h1><p>Isolated news worker body content long enough to pass readable checks cleanly.</p></article></body></html>`))
			return
		}
		if r.URL.Path == "/upkeep-article" {
			upkeepUA.Store(r.Header.Get("User-Agent"))
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><title>Ref Article</title></head><body><main><h1>Reference Guide</h1><p>This upkeep reference article is fetched inside an isolated upkeep-worker subprocess with the canonical bot user agent.</p></main></body></html>`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// 1. News isolated worker subprocess
	cfg := news.Config{MinInterval: "1ms", MaxItems: 2}
	files, err := news.RunWorker(context.Background(), bin, news.WorkerRequest{
		Source:   srv.URL + "/feed.xml",
		Config:   cfg,
		MaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("news.RunWorker: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("news.RunWorker returned 0 files")
	}
	if got, _ := newsUA.Load().(string); got != "TIDED/0.1 (+https://tided.io/bot)" {
		t.Fatalf("news User-Agent = %q, want TIDED/0.1 (+https://tided.io/bot)", got)
	}

	// 2. Upkeep isolated worker subprocess: must enforce strict scope fail-closed across the
	// subprocess boundary without leaking TIDED_HOME or crashing the parent.
	if _, _, uerr := upkeep.RunArticleWorker(context.Background(), bin, srv.URL+"/upkeep-article"); uerr == nil || !strings.Contains(uerr.Error(), "outside permitted source scope") {
		t.Fatalf("upkeep.RunArticleWorker = %v, want fail-closed scope error from isolated subprocess", uerr)
	}
	if got := upkeepUA.Load(); got != nil {
		t.Fatalf("upkeep worker should not contact out-of-scope host, saw UA %v", got)
	}
}
