package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

var hostListNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)

// HostList is an operator's list of hosts: the robots.txt opt-out (DR-011) and the hosts the MCP
// fetch tool may request (DR-012) are both written in it. The zero value matches no host.
type HostList struct {
	all      bool
	exact    map[string]bool     // host names, in ASCII (punycode) form
	addrs    map[netip.Addr]bool // IP literals, compared as addresses and never as text
	suffixes []string            // ".example.org" for "*.example.org"
}

// ParseHostList parses a comma-separated host list: "example.org" (exact host),
// "*.example.org" (any subdomain, not the apex), an IP literal, or "*" (every host). A host name
// is written in ASCII, an internationalised one in its punycode form ("xn--..."), and may end in a
// dot. An entry carrying a scheme, path, port, whitespace, an empty label or a character outside
// ASCII is an error, and so is a wildcard over a numeric name ("*.0.0.1"), which would read as a
// range of addresses.
func ParseHostList(raw string) (HostList, error) {
	var out HostList
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	for _, part := range strings.Split(raw, ",") {
		invalid := fmt.Errorf("invalid entry %q", part)
		entry := strings.ToLower(strings.TrimSpace(part))
		if entry == "" {
			return HostList{}, invalid
		}
		if entry == "*" {
			out.all = true
			continue
		}
		if rest, ok := strings.CutPrefix(entry, "*."); ok {
			name, ok := hostListName(rest)
			if !ok {
				return HostList{}, invalid
			}
			out.suffixes = append(out.suffixes, "."+name)
			continue
		}
		if addr, ok := hostListAddr(entry); ok {
			if out.addrs == nil {
				out.addrs = map[netip.Addr]bool{}
			}
			out.addrs[addr] = true
			continue
		}
		name, ok := hostListName(entry)
		if !ok {
			return HostList{}, invalid
		}
		if out.exact == nil {
			out.exact = map[string]bool{}
		}
		out.exact[name] = true
	}
	return out, nil
}

// hostListName returns a host name in the form the list and a URL host are compared in: lower
// case and without a trailing dot. Only ASCII names pass, so a URL host spelled in Unicode matches
// no entry. A name whose last label is all digits is not a
// host name (no top-level domain is numeric), so a dotted number that is not an address is refused.
func hostListName(raw string) (string, bool) {
	name := strings.ToLower(strings.TrimSuffix(raw, "."))
	if !hostListNameRE.MatchString(name) {
		return "", false
	}
	last := name[strings.LastIndexByte(name, '.')+1:]
	if strings.Trim(last, "0123456789") == "" {
		return "", false
	}
	return name, true
}

// hostListAddr reads an IP literal, with or without the brackets a URL puts around IPv6, in the
// one form two spellings of an address share.
func hostListAddr(raw string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]"))
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap().WithZone(""), true
}

// Empty reports whether the list names no host.
func (o HostList) Empty() bool {
	return !o.all && len(o.exact) == 0 && len(o.addrs) == 0 && len(o.suffixes) == 0
}

// Matches reports whether host (no port) is on the list. An IP literal is matched as an address
// against the listed addresses only; a wildcard entry never covers one.
func (o HostList) Matches(host string) bool {
	if o.all {
		return true
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if addr, ok := hostListAddr(h); ok {
		return o.addrs[addr]
	}
	name, ok := hostListName(h)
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

type ctxRedirectHostsKey struct{}

// withRedirectHosts makes every request issued under ctx stay on the listed hosts.
func withRedirectHosts(ctx context.Context, list HostList) context.Context {
	return context.WithValue(ctx, ctxRedirectHostsKey{}, list)
}

// checkRedirectHosts refuses a request to a host outside the list the fetch carries, if it
// carries one. It is called where every built-in request is issued, so it holds for the source,
// each redirect target and each robots.txt lookup.
func checkRedirectHosts(ctx context.Context, host, rawURL string) error {
	list, ok := ctx.Value(ctxRedirectHostsKey{}).(HostList)
	if !ok || list.Matches(host) {
		return nil
	}
	return failed(OutcomeFailedPermanent, ReasonRedirectRefused, 0, fmt.Errorf("%s: host is outside the hosts this fetch may request", rawURL))
}

// redirectHostList parses a request's redirect_hosts and refuses the options no built-in HTTP
// fetch serves: only that fetch issues each request itself and can check each host.
func redirectHostList(req WorkerRequest) (HostList, error) {
	list, err := ParseHostList(strings.Join(req.RedirectHosts, ","))
	if err != nil {
		return HostList{}, failedConfig(ReasonInvalidRequest, fmt.Errorf("redirect_hosts: %w", err))
	}
	capture := strings.TrimSpace(req.Capture)
	switch {
	case list.Empty():
		return HostList{}, failedConfig(ReasonInvalidRequest, errors.New("redirect_hosts: the list names no host"))
	case req.Render, strings.TrimSpace(req.Driver) != "" && strings.TrimSpace(req.Driver) != "http":
		return HostList{}, failedConfig(ReasonInvalidRequest, errors.New("redirect_hosts is held by the built-in HTTP fetch: a browser or an external driver cannot be given it"))
	case capture != "" && capture != CaptureSnapshot, len(req.Tools) > 0, req.Shape == "pages":
		return HostList{}, failedConfig(ReasonInvalidRequest, errors.New("redirect_hosts applies to a single-resource snapshot fetch without tools"))
	}
	return list, nil
}
