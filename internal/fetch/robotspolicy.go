package fetch

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tided-io/tided/internal/store"
)

// RobotsOptOutEnv names the operator-only environment variable listing hosts whose robots.txt
// check is skipped (DR-011). No manifest key, CLI flag, MCP argument or worker request field
// sets it; it is read from the environment of the process the operator starts.
const RobotsOptOutEnv = "TIDED_ROBOTS_OPT_OUT"

// RobotsPolicyOptOut marks content fetched while the operator opt-out skipped a robots.txt check.
const RobotsPolicyOptOut = store.RobotsPolicyOptOut

var robotsOptOutHostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// RobotsOptOut is a parsed TIDED_ROBOTS_OPT_OUT host list. The zero value matches no host.
type RobotsOptOut struct {
	all      bool
	exact    map[string]bool
	suffixes []string
}

// ParseRobotsOptOut parses a comma-separated host list: "example.org" (exact host),
// "*.example.org" (any subdomain, not the apex) or "*" (every host). An entry carrying a scheme,
// path, port, whitespace or an empty label is an error; callers fail closed on it.
func ParseRobotsOptOut(raw string) (RobotsOptOut, error) {
	var out RobotsOptOut
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	for _, part := range strings.Split(raw, ",") {
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			return RobotsOptOut{}, fmt.Errorf("%s: invalid entry %q", RobotsOptOutEnv, part)
		}
		if entry == "*" {
			out.all = true
			continue
		}
		if rest, ok := strings.CutPrefix(entry, "*."); ok {
			if !robotsOptOutHostRE.MatchString(rest) {
				return RobotsOptOut{}, fmt.Errorf("%s: invalid entry %q", RobotsOptOutEnv, part)
			}
			out.suffixes = append(out.suffixes, "."+rest)
			continue
		}
		if _, err := netip.ParseAddr(entry); err != nil && !robotsOptOutHostRE.MatchString(entry) {
			return RobotsOptOut{}, fmt.Errorf("%s: invalid entry %q", RobotsOptOutEnv, part)
		}
		if out.exact == nil {
			out.exact = map[string]bool{}
		}
		out.exact[entry] = true
	}
	return out, nil
}

// Empty reports whether the list opts no host out.
func (o RobotsOptOut) Empty() bool {
	return !o.all && len(o.exact) == 0 && len(o.suffixes) == 0
}

// Matches reports whether host (no port) is opted out of robots.txt enforcement.
func (o RobotsOptOut) Matches(host string) bool {
	if o.all {
		return true
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if o.exact[h] {
		return true
	}
	for _, suf := range o.suffixes {
		if strings.HasSuffix(h, suf) && len(h) > len(suf) {
			return true
		}
	}
	return false
}

// RobotsOptOutFromEnv parses TIDED_ROBOTS_OPT_OUT from the process environment.
func RobotsOptOutFromEnv() (RobotsOptOut, error) {
	return ParseRobotsOptOut(os.Getenv(RobotsOptOutEnv))
}

// fetchAudit records per-request facts a shared Client must not keep on itself, so a pooled
// worker serving concurrent requests reports each one accurately.
type fetchAudit struct {
	robotsSkipped atomic.Bool
	crawlDelayMS  atomic.Int64 // largest robots.txt Crawl-delay read for this request
}

type ctxFetchAuditKey struct{}

func withFetchAudit(ctx context.Context) (context.Context, *fetchAudit) {
	a := &fetchAudit{}
	return context.WithValue(ctx, ctxFetchAuditKey{}, a), a
}

// TrackRobotsPolicy returns a context that records whether any robots.txt check made under it was
// skipped by the operator opt-out, and a func reporting the policy seen so far: "" while every
// check was enforced, RobotsPolicyOptOut once one was skipped. A run that makes many fetches, as
// discovery does, uses it to mark its report whichever fetch the opt-out applied to.
func TrackRobotsPolicy(ctx context.Context) (context.Context, func() string) {
	a, ok := ctx.Value(ctxFetchAuditKey{}).(*fetchAudit)
	if !ok || a == nil {
		ctx, a = withFetchAudit(ctx)
	}
	return ctx, func() string {
		if a.robotsSkipped.Load() {
			return RobotsPolicyOptOut
		}
		return ""
	}
}

func noteCrawlDelay(ctx context.Context, d time.Duration) {
	a, ok := ctx.Value(ctxFetchAuditKey{}).(*fetchAudit)
	if !ok || a == nil || d <= 0 {
		return
	}
	ms := d.Milliseconds()
	for {
		cur := a.crawlDelayMS.Load()
		if ms <= cur || a.crawlDelayMS.CompareAndSwap(cur, ms) {
			return
		}
	}
}

func markRobotsSkipped(ctx context.Context) {
	if a, ok := ctx.Value(ctxFetchAuditKey{}).(*fetchAudit); ok && a != nil {
		a.robotsSkipped.Store(true)
	}
}
