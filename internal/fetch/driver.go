package fetch

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// MaxRenderWait bounds JS settle waits so a manifest cannot hang a fetch-worker indefinitely.
	MaxRenderWait = 60 * time.Second
	// DefaultRenderWaitMS is the default headless virtual-time budget when render_wait is unset.
	DefaultRenderWaitMS = 5000
	// DefaultScreenshotViewport is the default Chrome --window-size for screenshot captures.
	DefaultScreenshotViewport = "1440,900"
)

// Capture modes supported on HTTP(S) modules.
const (
	CaptureSnapshot   = "snapshot"
	CapturePackage    = "package"
	CaptureScreenshot = "screenshot"
)

// Opt-in tool identifiers supported on HTTP(S) modules.
const (
	ToolRedirectTrace = "redirect_trace"
	ToolScreenshot    = "screenshot"
)

var driverSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidateDriver validates a module's driver field. Built-in names ("", "http", "chrome")
// and strict external driver slugs (matching ^[a-z0-9][a-z0-9_-]{0,31}$) are accepted;
// path separators, whitespace, and shell metacharacters are rejected fail-closed.
func ValidateDriver(name string) error {
	s := strings.TrimSpace(name)
	if s == "" || s == "http" || s == "chrome" {
		return nil
	}
	if !driverSlugRE.MatchString(s) {
		return failedConfig(ReasonInvalidRequest, fmt.Errorf("driver %q: want http, chrome, or lowercase slug [a-z0-9_-] (1-32 chars)", name))
	}
	return nil
}

// IsExternalDriver reports whether name selects an operator-installed external fetch-worker binary.
func IsExternalDriver(name string) bool {
	s := strings.TrimSpace(name)
	return s != "" && s != "http" && s != "chrome"
}

// DriverEnvVar returns the operator environment variable used to register an external driver slug.
// Example: "playwright" -> "TIDED_DRIVER_PLAYWRIGHT", "deep-spider" -> "TIDED_DRIVER_DEEP_SPIDER".
func DriverEnvVar(name string) string {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
	return "TIDED_DRIVER_" + norm
}

// ResolveExternalDriver locates an operator-installed external fetch-worker executable for name.
// Checked-in manifests cannot supply arbitrary paths: resolution checks only $TIDED_DRIVER_<NAME>
// and then `tided-driver-<name>` on PATH, failing closed when absent.
func ResolveExternalDriver(name string) (string, error) {
	if err := ValidateDriver(name); err != nil {
		return "", err
	}
	s := strings.TrimSpace(name)
	if !IsExternalDriver(s) {
		return "", fmt.Errorf("driver %q is built-in", name)
	}
	if envPath := strings.TrimSpace(os.Getenv(DriverEnvVar(s))); envPath != "" {
		if p, err := exec.LookPath(envPath); err == nil {
			if abs, absErr := filepath.Abs(p); absErr == nil {
				return abs, nil
			}
			return p, nil
		}
		if isExecutableFile(envPath) {
			if abs, absErr := filepath.Abs(envPath); absErr == nil {
				return abs, nil
			}
			return envPath, nil
		}
		return "", failedConfig(ReasonDriverMissing, fmt.Errorf("errored: driver %s not installed (%s is not executable)", s, DriverEnvVar(s)))
	}
	if p, err := exec.LookPath("tided-driver-" + s); err == nil {
		if abs, absErr := filepath.Abs(p); absErr == nil {
			return abs, nil
		}
		return p, nil
	}
	return "", failedConfig(ReasonDriverMissing, fmt.Errorf("errored: driver %s not installed", s))
}

// ValidateCapture checks a module's capture mode ("" defaults to snapshot).
func ValidateCapture(mode string) error {
	switch strings.TrimSpace(mode) {
	case "", CaptureSnapshot, CapturePackage, CaptureScreenshot:
		return nil
	default:
		return fmt.Errorf("capture %q: want snapshot, package or screenshot", mode)
	}
}

// ValidateRenderWait parses and bounds a module's render_wait duration (0s..60s).
func ValidateRenderWait(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("render_wait %q: want non-negative Go duration", raw)
	}
	if d > MaxRenderWait {
		return 0, fmt.Errorf("render_wait %q: exceeds maximum %s", raw, MaxRenderWait)
	}
	return d, nil
}

// ValidateTools validates, normalizes, deduplicates, and sorts a module's opt-in tools list.
func ValidateTools(tools []string) ([]string, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, raw := range tools {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		switch t {
		case ToolRedirectTrace, ToolScreenshot:
		default:
			return nil, fmt.Errorf("unknown tool %q: want redirect_trace or screenshot", raw)
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out, nil
}

// HasTool reports whether toolName is enabled in tools.
func HasTool(tools []string, toolName string) bool {
	for _, t := range tools {
		if strings.EqualFold(strings.TrimSpace(t), toolName) {
			return true
		}
	}
	return false
}
