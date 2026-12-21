package upkeep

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
	"sync"
	"time"

	"github.com/tided-io/tided/internal/netguard"
)

var (
	workerBinMu sync.RWMutex
	workerBin   string
)

// UseIsolatedWorker configures upkeep network fetches to run inside an isolated
// `tided upkeep-worker` subprocess with a stripped environment and no store access (R-17).
// Passing "" resolves the current executable; passing "off" disables subprocess delegation.
func UseIsolatedWorker(bin string) {
	workerBinMu.Lock()
	defer workerBinMu.Unlock()
	if strings.EqualFold(strings.TrimSpace(bin), "off") {
		workerBin = ""
		return
	}
	if strings.TrimSpace(bin) == "" {
		if self, err := os.Executable(); err == nil {
			workerBin = self
			return
		}
	}
	workerBin = strings.TrimSpace(bin)
}

func getIsolatedWorkerBin() string {
	workerBinMu.RLock()
	defer workerBinMu.RUnlock()
	return workerBin
}

// ArticleWorkerRequest is passed as JSON on stdin to `tided upkeep-worker`.
type ArticleWorkerRequest struct {
	URL string `json:"url"`
}

// ArticleWorkerResponse is emitted as JSON on stdout by `tided upkeep-worker`.
type ArticleWorkerResponse struct {
	Raw     []byte `json:"raw,omitempty"`
	Article []byte `json:"article,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ExecuteArticleWorker fetches and extracts one upkeep article inside the isolated child process.
func ExecuteArticleWorker(ctx context.Context, req ArticleWorkerRequest) ArticleWorkerResponse {
	f := newFetcher()
	raw, readable, err := f.articleInProcess(ctx, req.URL)
	if err != nil {
		return ArticleWorkerResponse{Error: err.Error()}
	}
	return ArticleWorkerResponse{Raw: raw, Article: readable}
}

func sanitizedUpkeepWorkerEnv(tmpDir string) []string {
	allow := []string{
		"PATH",
		"SSL_CERT_FILE",
		"SSL_CERT_DIR",
		"HTTP_PROXY",
		"HTTPS_PROXY",
		"NO_PROXY",
		"http_proxy",
		"https_proxy",
		"no_proxy",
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

// RunArticleWorker runs one upkeep article capture inside an isolated `tided upkeep-worker`
// subprocess with stripped environment, empty temp dir, and bounded pipes (R-17).
func RunArticleWorker(ctx context.Context, bin, rawURL string) ([]byte, []byte, error) {
	if strings.TrimSpace(bin) == "" {
		self, err := os.Executable()
		if err != nil {
			return nil, nil, fmt.Errorf("resolve upkeep-worker binary: %w", err)
		}
		bin = self
	}
	if p, err := exec.LookPath(bin); err == nil {
		bin = p
	}
	if !filepath.IsAbs(bin) {
		if abs, err := filepath.Abs(bin); err == nil {
			bin = abs
		}
	}

	tmpDir, err := os.MkdirTemp("", "tided-upkeep-worker-*")
	if err != nil {
		return nil, nil, fmt.Errorf("upkeep worker temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inBytes, err := json.Marshal(ArticleWorkerRequest{URL: rawURL})
	if err != nil {
		return nil, nil, err
	}

	wctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	cmd := exec.CommandContext(wctx, bin, "upkeep-worker")
	cmd.Dir = tmpDir
	cmd.Env = sanitizedUpkeepWorkerEnv(tmpDir)
	cmd.Stdin = bytes.NewReader(inBytes)
	netguard.ConfigureSubprocess(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedErrWriter{buf: &stderr, max: 4 << 10}

	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start upkeep worker: %w", err)
	}

	readCap := int64(maxBody*4 + (2 << 20))
	outBytes, readErr := io.ReadAll(io.LimitReader(stdoutPipe, readCap+1))
	exceeded := int64(len(outBytes)) > readCap
	if exceeded {
		cancel()
		_ = stdoutPipe.Close()
	}
	waitErr := cmd.Wait()
	if exceeded {
		return nil, nil, errors.New("upkeep worker exceeded output ceiling")
	}
	if readErr != nil {
		return nil, nil, fmt.Errorf("read upkeep worker output: %w", readErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return nil, nil, fmt.Errorf("upkeep worker crashed (%v): %s", waitErr, msg)
		}
		return nil, nil, fmt.Errorf("upkeep worker crashed: %w", waitErr)
	}
	var resp ArticleWorkerResponse
	if err := json.Unmarshal(outBytes, &resp); err != nil {
		return nil, nil, fmt.Errorf("upkeep worker malformed output: %w", err)
	}
	if resp.Error != "" {
		return nil, nil, errors.New(resp.Error)
	}
	return resp.Raw, resp.Article, nil
}

type limitedErrWriter struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedErrWriter) Write(p []byte) (int, error) {
	if rem := l.max - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}
