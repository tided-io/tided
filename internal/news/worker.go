package news

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tided-io/tided/internal/netguard"
)

// WorkerRequest is the minimal single-module news fetch request passed to `tided news-worker` (R-17).
type WorkerRequest struct {
	Source   string `json:"source"`
	Config   Config `json:"config"`
	MaxBytes int    `json:"max_bytes"`
	Prior    []File `json:"prior,omitempty"`
}

// WorkerResponse is emitted as JSON on stdout by the isolated `tided news-worker` subprocess.
type WorkerResponse struct {
	Files   []File    `json:"files,omitempty"`
	Error   string    `json:"error,omitempty"`
	RetryAt time.Time `json:"retry_at,omitempty"`
}

// ExecuteWorker runs one news refresh inside the isolated worker subprocess.
func ExecuteWorker(ctx context.Context, req WorkerRequest) WorkerResponse {
	files, err := Refresh(ctx, req.Source, req.Config, req.MaxBytes, req.Prior)
	if err != nil {
		resp := WorkerResponse{Error: err.Error()}
		var fe *FetchError
		if errors.As(err, &fe) {
			resp.RetryAt = fe.RetryAt
		}
		return resp
	}
	return WorkerResponse{Files: files}
}

func sanitizedWorkerEnv(tmpDir string) []string {
	allow := []string{
		"PATH",
		"SSL_CERT_FILE",
		"SSL_CERT_DIR",
		"TIDED_ALLOW_LOOPBACK",
		"SYSTEMROOT",
		"WINDIR",
	}
	env := make([]string, 0, len(allow)+3)
	env = append(env, "TMPDIR="+tmpDir, "TEMP="+tmpDir, "TMP="+tmpDir)
	for _, k := range allow {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// RunWorker executes one news refresh inside an isolated `tided news-worker` subprocess with a
// stripped environment (no $TIDED_HOME or $HOME), empty temp dir, and bounded pipes (R-17).
func RunWorker(ctx context.Context, workerBin string, req WorkerRequest) ([]File, error) {
	if workerBin == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve news-worker binary: %w", err)
		}
		workerBin = self
	}
	if p, err := exec.LookPath(workerBin); err == nil {
		workerBin = p
	}
	if !filepath.IsAbs(workerBin) {
		if abs, err := filepath.Abs(workerBin); err == nil {
			workerBin = abs
		}
	}

	tmpDir, err := os.MkdirTemp("", "tided-news-worker-*")
	if err != nil {
		return nil, fmt.Errorf("news worker temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode news worker request: %w", err)
	}

	wctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(wctx, workerBin, "news-worker")
	cmd.Dir = tmpDir
	cmd.Env = sanitizedWorkerEnv(tmpDir)
	cmd.Stdin = bytes.NewReader(inBytes)
	netguard.ConfigureSubprocess(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("news worker stdout pipe: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{buf: &stderr, max: 4 << 10}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start news worker: %w", err)
	}

	readCap := int64(MaxSnapshotBytes*3 + (4 << 20))
	outBytes, readErr := io.ReadAll(io.LimitReader(stdoutPipe, readCap+1))
	exceeded := int64(len(outBytes)) > readCap
	if exceeded {
		cancel()
		_ = stdoutPipe.Close()
	}
	waitErr := cmd.Wait()
	if exceeded {
		return nil, errors.New("news worker exceeded output ceiling")
	}
	if readErr != nil {
		return nil, fmt.Errorf("read news worker output: %w", readErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return nil, fmt.Errorf("news worker crashed (%v): %s", waitErr, msg)
		}
		return nil, fmt.Errorf("news worker crashed: %w", waitErr)
	}
	var resp WorkerResponse
	if err := json.Unmarshal(outBytes, &resp); err != nil {
		return nil, fmt.Errorf("news worker malformed output: %w", err)
	}
	if resp.Error != "" {
		if !resp.RetryAt.IsZero() {
			return nil, &FetchError{Reason: resp.Error, RetryAt: resp.RetryAt}
		}
		return nil, errors.New(resp.Error)
	}
	return resp.Files, nil
}

type limitedWriter struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if rem := l.max - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}
