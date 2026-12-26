package fetch

import (
	"context"
	"fmt"
	"os"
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

// RobotsOptOut is a parsed TIDED_ROBOTS_OPT_OUT host list. The zero value matches no host.
type RobotsOptOut = HostList

// ParseRobotsOptOut parses the TIDED_ROBOTS_OPT_OUT value under the host list grammar
// (ParseHostList). Callers fail closed on an error.
func ParseRobotsOptOut(raw string) (RobotsOptOut, error) {
	list, err := ParseHostList(raw)
	if err != nil {
		return RobotsOptOut{}, fmt.Errorf("%s: %w", RobotsOptOutEnv, err)
	}
	return list, nil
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
