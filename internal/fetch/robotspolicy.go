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
	exact    map[string]bool     // host names, in ASCII (punycode) form
	addrs    map[netip.Addr]bool // IP literals, compared as addresses and never as text
	suffixes []string            // ".example.org" for "*.example.org"
}

// ParseRobotsOptOut parses a comma-separated host list: "example.org" (exact host),
// "*.example.org" (any subdomain, not the apex), an IP literal, or "*" (every host). A host name
// is written in ASCII, an internationalised one in its punycode form ("xn--..."), and may end in a
// dot. An entry carrying a scheme, path, port, whitespace, an empty label or a character outside
// ASCII is an error, and so is a wildcard over a numeric name ("*.0.0.1"), which would read as a
// range of addresses. Callers fail closed on an error.
func ParseRobotsOptOut(raw string) (RobotsOptOut, error) {
	var out RobotsOptOut
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	for _, part := range strings.Split(raw, ",") {
		invalid := fmt.Errorf("%s: invalid entry %q", RobotsOptOutEnv, part)
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			return RobotsOptOut{}, invalid
		}
		if entry == "*" {
			out.all = true
			continue
		}
		if rest, ok := strings.CutPrefix(entry, "*."); ok {
			name, ok := optOutHostName(rest)
			if !ok {
				return RobotsOptOut{}, invalid
			}
			out.suffixes = append(out.suffixes, "."+name)
			continue
		}
		if addr, ok := optOutAddr(entry); ok {
			if out.addrs == nil {
				out.addrs = map[netip.Addr]bool{}
			}
			out.addrs[addr] = true
			continue
		}
		name, ok := optOutHostName(entry)
		if !ok {
			return RobotsOptOut{}, invalid
		}
		if out.exact == nil {
			out.exact = map[string]bool{}
		}
		out.exact[name] = true
	}
	return out, nil
}

// optOutHostName returns a host name in the form the list and a URL host are compared in: lower
// case and without a trailing dot. Only ASCII names pass, so a URL host spelled in Unicode matches
// no entry and robots.txt stays enforced for it. A name whose last label is all digits is not a
// host name (no top-level domain is numeric), so a dotted number that is not an address is refused.
func optOutHostName(raw string) (string, bool) {
	name := strings.ToLower(strings.TrimSuffix(raw, "."))
	if !robotsOptOutHostRE.MatchString(name) {
		return "", false
	}
	last := name[strings.LastIndexByte(name, '.')+1:]
	if strings.Trim(last, "0123456789") == "" {
		return "", false
	}
	return name, true
}

// optOutAddr reads an IP literal, with or without the brackets a URL puts around IPv6, in the
// one form two spellings of an address share.
func optOutAddr(raw string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]"))
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap().WithZone(""), true
}

// Empty reports whether the list opts no host out.
func (o RobotsOptOut) Empty() bool {
	return !o.all && len(o.exact) == 0 && len(o.addrs) == 0 && len(o.suffixes) == 0
}

// Matches reports whether host (no port) is opted out of robots.txt enforcement. An IP literal is
// matched as an address against the listed addresses only; a wildcard entry never covers one.
func (o RobotsOptOut) Matches(host string) bool {
	if o.all {
		return true
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if addr, ok := optOutAddr(h); ok {
		return o.addrs[addr]
	}
	name, ok := optOutHostName(h)
	if !ok {
		return false
	}
	if o.exact[name] {
		return true
	}
	for _, suf := range o.suffixes {
		if strings.HasSuffix(name, suf) && len(name) > len(suf) {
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
