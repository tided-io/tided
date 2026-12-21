package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tided-io/tided/internal/fetch"
)

func TestFetchOneShotPNGSnapshotAndPackageOptions(t *testing.T) {
	samplePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13}

	t.Run("screenshot-out defaults to capture=screenshot and forwards driver env", func(t *testing.T) {
		var gotReq fetch.WorkerRequest
		var gotViewport, gotFull, gotSel string
		orig := runFetchWorker
		runFetchWorker = func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			gotReq = req
			gotViewport = os.Getenv("TIDED_VIEWPORT")
			gotFull = os.Getenv("TIDED_FULL_PAGE")
			gotSel = os.Getenv("TIDED_WAIT_SELECTOR")
			return fetch.WorkerResponse{
				Files: []fetch.WorkerFile{
					{Path: "index", Content: []byte(`{"schema":"tided.capture-screenshot/v1"}`), MIMEType: "application/json"},
					{Path: "screenshot.png", Content: samplePNG, MIMEType: "image/png"},
				},
				FinalURL:    req.Source,
				ContentType: "application/json",
				RawBytes:    len(samplePNG),
			}, nil
		}
		t.Cleanup(func() { runFetchWorker = orig })

		shotFile := filepath.Join(t.TempDir(), "snap.png")
		var outBuf, errBuf bytes.Buffer
		err := runFetchOneShot([]string{
			"https://example.invalid/chart",
			"-driver", "cdp",
			"-render-wait", "2500ms",
			"-viewport", "1280,720",
			"-full-page",
			"-wait-selector", "#ready",
			"-screenshot-out", shotFile,
		}, &outBuf, &errBuf)
		if err != nil {
			t.Fatalf("runFetchOneShot: %v", err)
		}
		if gotReq.Capture != fetch.CaptureScreenshot || gotReq.Driver != "cdp" || gotReq.RenderWaitMS != 2500 {
			t.Fatalf("unexpected WorkerRequest: %+v", gotReq)
		}
		if gotViewport != "1280,720" || gotFull != "1" || gotSel != "#ready" {
			t.Fatalf("driver env options not forwarded: viewport=%q full=%q sel=%q", gotViewport, gotFull, gotSel)
		}
		// Scoped env vars must be restored after call.
		if os.Getenv("TIDED_FULL_PAGE") != "" || os.Getenv("TIDED_WAIT_SELECTOR") != "" {
			t.Fatalf("scoped env vars leaked past runFetchOneShot")
		}
		written, rerr := os.ReadFile(shotFile)
		if rerr != nil || !bytes.Equal(written, samplePNG) {
			t.Fatalf("written PNG mismatch: err=%v bytes=%x", rerr, written)
		}
		if !strings.Contains(errBuf.String(), "saved screenshot.png") {
			t.Fatalf("expected stderr summary, got %q", errBuf.String())
		}
		if !strings.Contains(outBuf.String(), "tided.capture-screenshot/v1") {
			t.Fatalf("expected index manifest on stdout, got %q", outBuf.String())
		}
	})

	t.Run("shape + screenshot-out adds screenshot tool and writes both text and PNG", func(t *testing.T) {
		var gotReq fetch.WorkerRequest
		orig := runFetchWorker
		runFetchWorker = func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			gotReq = req
			return fetch.WorkerResponse{
				Files: []fetch.WorkerFile{
					{Path: "index", Content: []byte("Rendered body text\n"), MIMEType: "text/plain"},
					{Path: "screenshot.png", Content: samplePNG, MIMEType: "image/png"},
				},
				FinalURL:    req.Source,
				ContentType: "text/plain",
				RawBytes:    19,
			}, nil
		}
		t.Cleanup(func() { runFetchWorker = orig })

		shotFile := filepath.Join(t.TempDir(), "both.png")
		var outBuf, errBuf bytes.Buffer
		err := runFetchOneShot([]string{
			"-driver", "playwright",
			"-shape", "page",
			"-screenshot-out", shotFile,
			"https://example.invalid/article",
		}, &outBuf, &errBuf)
		if err != nil {
			t.Fatalf("runFetchOneShot: %v", err)
		}
		if gotReq.Capture != "" || !fetch.HasTool(gotReq.Tools, fetch.ToolScreenshot) {
			t.Fatalf("expected snapshot + screenshot tool, got capture=%q tools=%v", gotReq.Capture, gotReq.Tools)
		}
		if strings.TrimSpace(outBuf.String()) != "Rendered body text" {
			t.Fatalf("unexpected stdout text: %q", outBuf.String())
		}
		written, rerr := os.ReadFile(shotFile)
		if rerr != nil || !bytes.Equal(written, samplePNG) {
			t.Fatalf("written PNG mismatch: err=%v", rerr)
		}
	})

	t.Run("capture=package writes all artifacts to -out directory and emits JSON with -json", func(t *testing.T) {
		orig := runFetchWorker
		runFetchWorker = func(_ context.Context, req fetch.WorkerRequest) (fetch.WorkerResponse, error) {
			return fetch.WorkerResponse{
				Files: []fetch.WorkerFile{
					{Path: "index", Content: []byte(`{"schema":"tided.capture-package/v1"}`), MIMEType: "application/json"},
					{Path: "raw.html", Content: []byte("<html>ok</html>"), MIMEType: "text/html"},
					{Path: "screenshot.png", Content: samplePNG, MIMEType: "image/png"},
				},
				FinalURL:    req.Source,
				ContentType: "application/json",
				RawBytes:    15,
			}, nil
		}
		t.Cleanup(func() { runFetchWorker = orig })

		outDir := filepath.Join(t.TempDir(), "bundle")
		var outBuf, errBuf bytes.Buffer
		err := runFetchOneShot([]string{
			"https://example.invalid/pkg",
			"-capture", "package",
			"-tools", "screenshot",
			"-out", outDir,
			"-json",
		}, &outBuf, &errBuf)
		if err != nil {
			t.Fatalf("runFetchOneShot package: %v", err)
		}
		for _, name := range []string{"index", "raw.html", "screenshot.png"} {
			if _, err := os.Stat(filepath.Join(outDir, name)); err != nil {
				t.Fatalf("expected bundle file %s: %v", name, err)
			}
		}
		var decoded fetch.WorkerResponse
		if err := json.Unmarshal(outBuf.Bytes(), &decoded); err != nil || len(decoded.Files) != 3 {
			t.Fatalf("expected valid WorkerResponse JSON with 3 files, err=%v got=%s", err, outBuf.String())
		}
	})
}
