package discover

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

	"github.com/tided-io/tided/internal/fetch"
	"github.com/tided-io/tided/internal/netguard"
)

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if rem := l.max - l.buf.Len(); rem > 0 {
		if len(p) > rem {
			l.buf.Write(p[:rem])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return l.buf.String() }

func sanitizedDiscoverEnv(tmpDir string) []string {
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
		"TIDED_BROWSER",
		"TIDED_ALLOW_LOOPBACK",
		fetch.RobotsOptOutEnv,
		"SYSTEMROOT",
		"WINDIR",
	}
	env := make([]string, 0, len(allow)+3)
	env = append(env, "TMPDIR="+tmpDir, "TEMP="+tmpDir, "TMP="+tmpDir)
	for _, k := range allow {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			if k == "TIDED_BROWSER" && !strings.EqualFold(strings.TrimSpace(v), "none") && !filepath.IsAbs(v) {
				if p, err := exec.LookPath(v); err == nil {
					v = p
				} else if abs, err := filepath.Abs(v); err == nil {
					v = abs
				}
			}
			env = append(env, k+"="+v)
		}
	}
	return env
}

// RunWorker executes one bounded discovery request inside an isolated subprocess (`discover-worker`)
// with stripped environment ($TIDED_HOME and $HOME withheld), an empty temp working directory, and
// bounded stdout/stderr pipes. External drivers selected by req.Driver resolve fail-closed via
// $TIDED_DRIVER_<UPPER_SLUG> or `tided-driver-<slug>` on PATH (R-50).
func RunWorker(ctx context.Context, workerBin string, req Request) (Report, error) {
	norm, err := req.NormalizeAndValidate()
	if err != nil {
		return Report{}, err
	}
	if _, err := fetch.RobotsOptOutFromEnv(); err != nil {
		return Report{}, err
	}
	// DR-011: the keeper checks robots.txt for every seed before any binary that is not its own
	// worker starts: an external discovery driver, whoever supplied its path, and a worker put in
	// place of the built-in one through TIDED_WORKER_BIN.
	external := fetch.IsExternalDriver(norm.Driver)
	replaced := false
	if workerBin == "" {
		switch override := strings.TrimSpace(os.Getenv("TIDED_WORKER_BIN")); {
		case external:
			resolved, err := fetch.ResolveExternalDriver(norm.Driver)
			if err != nil {
				return Report{}, err
			}
			workerBin = resolved
		case override != "":
			workerBin = override
			replaced = true
		default:
			self, err := os.Executable()
			if err != nil {
				return Report{}, fmt.Errorf("resolve discover worker binary: %w", err)
			}
			workerBin = self
		}
	}
	gatePolicy := ""
	if external || replaced {
		// Every seed is checked, each robots.txt request and the dispatch itself wait their turn
		// on the seed's origin, and one slot per origin is held while the driver runs.
		release, checks, gerr := fetch.GateExternalSources(ctx, norm.SeedURLs, norm.HostIntervalMS, 0)
		if gerr != nil {
			return Report{}, gerr
		}
		defer release()
		for i, check := range checks {
			// The driver is given the URL the keeper checked.
			norm.SeedURLs[i] = check.URL
			if check.Policy != "" {
				gatePolicy = check.Policy
			}
		}
	}
	if p, err := exec.LookPath(workerBin); err == nil {
		workerBin = p
	}
	if !filepath.IsAbs(workerBin) {
		if abs, err := filepath.Abs(workerBin); err == nil {
			workerBin = abs
		}
	}

	tmpDir, err := os.MkdirTemp("", "tided-discover-worker-*")
	if err != nil {
		return Report{}, fmt.Errorf("discover worker temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inBytes, err := json.Marshal(norm)
	if err != nil {
		return Report{}, fmt.Errorf("encode discover request: %w", err)
	}

	timeout := time.Duration(norm.TimeoutMS)*time.Millisecond + 15*time.Second
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(wctx, workerBin, "discover-worker")
	cmd.Dir = tmpDir
	cmd.Env = sanitizedDiscoverEnv(tmpDir)
	cmd.Stdin = bytes.NewReader(inBytes)
	netguard.ConfigureSubprocess(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return Report{}, fmt.Errorf("discover stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{max: 4 << 10}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return Report{}, fmt.Errorf("start discover worker: %w", err)
	}

	const readCap int64 = 16 << 20 // 16 MiB bounded report ceiling
	outBytes, readErr := io.ReadAll(io.LimitReader(stdoutPipe, readCap+1))
	exceeded := int64(len(outBytes)) > readCap
	if exceeded {
		cancel()
		_ = stdoutPipe.Close()
	}
	waitErr := cmd.Wait()

	if exceeded {
		return Report{}, errors.New("discover worker exceeded output ceiling")
	}
	if readErr != nil {
		return Report{}, fmt.Errorf("read discover worker output: %w", readErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 240 {
			msg = msg[:240]
		}
		if msg != "" {
			return Report{}, fmt.Errorf("discover worker crashed (%v): %s", waitErr, msg)
		}
		return Report{}, fmt.Errorf("discover worker crashed: %w", waitErr)
	}

	var rep Report
	if err := json.Unmarshal(outBytes, &rep); err != nil {
		return Report{}, fmt.Errorf("discover worker returned malformed JSON: %w", err)
	}
	switch {
	case external:
		// The robots policy belongs to the keeper: whatever a driver wrote there is replaced.
		rep.Robots.Policy = gatePolicy
	case replaced && (gatePolicy != "" || rep.Robots.Policy != fetch.RobotsPolicyOptOut):
		// A replaced worker speaks the built-in worker's contract and may report a check it
		// skipped itself. Its mark is kept, the keeper's is added, any other value is dropped.
		rep.Robots.Policy = gatePolicy
	}
	if rep.Error != "" {
		return rep, errors.New(rep.Error)
	}
	if rep.Schema != SchemaVersion {
		return Report{}, fmt.Errorf("discover worker returned unexpected schema %q (want %q)", rep.Schema, SchemaVersion)
	}
	return rep, nil
}
