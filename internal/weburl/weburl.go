// Package weburl holds the one definition of a web address the keeper fetches: an absolute http
// or https URL with a host and without embedded credentials, in normalised spelling. The store
// uses it to refuse a module whose source it could not check, and the fetcher uses it for every
// request, so a URL is read the same way where it is declared and where it is fetched.
package weburl

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/tided-io/tided/internal/robots"
)

// Parse reads raw as a web address. It lower-cases the scheme and host, decodes escapes of
// unreserved characters in the path and removes "." and ".." segments (RFC 3986 sections 6.2.2
// and 5.2.4), so the robots.txt check and the request see the path a server would route:
// "/public/../private/x" is "/private/x". The authority is written one way (RFC 3986 section
// 6.2.3): the scheme's default port and an empty port are dropped, a port is a plain decimal
// number, and the root label's trailing dot is dropped, so one origin has one pacing clock and one
// robots.txt entry however it was spelled. The query and the fragment are kept as written.
func Parse(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("%s: unsupported URL scheme or host", raw)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%s: URLs with embedded credentials are not permitted", raw)
	}
	u.Scheme = scheme
	host, err := normalAuthority(scheme, u)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", raw, err)
	}
	u.Host = host
	before := u.EscapedPath()
	after := removeDotSegments(robots.NormalizePath(before))
	if after != before {
		decoded, err := url.PathUnescape(after)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", raw, err)
		}
		u.Path, u.RawPath = decoded, after
	}
	return u, nil
}

// normalAuthority returns the host and port of u in the one spelling Parse hands on.
func normalAuthority(scheme string, u *url.URL) (string, error) {
	name := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if name == "" {
		return "", errors.New("unsupported URL scheme or host")
	}
	if strings.Contains(name, ":") {
		name = "[" + name + "]" // an IPv6 literal keeps its brackets
	}
	port := u.Port()
	if port == "" {
		return name, nil
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return "", fmt.Errorf("port %q is not a number from 0 to 65535", port)
	}
	if (scheme == "http" && n == 80) || (scheme == "https" && n == 443) {
		return name, nil
	}
	return name + ":" + strconv.FormatUint(n, 10), nil
}

// ASCIIHost reports whether host is written in ASCII letters, digits, hyphens, dots and
// underscores, or is a bracketless IPv6 literal. A host in another script has more than one
// spelling: clients map it to ASCII before they connect, each by its own table. A program that is
// handed a URL to open, and that the keeper cannot watch connect, is given a host in this form
// only, so the host the keeper checked is the host that program reads.
func ASCIIHost(host string) bool {
	if host == "" {
		return false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '.', c == '_', c == ':':
		default:
			return false
		}
	}
	return true
}

// Check reports why raw is not a web address the keeper fetches, or nil when it is one.
func Check(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return errors.New("empty URL")
	}
	_, err := Parse(raw)
	return err
}

// removeDotSegments applies RFC 3986 section 5.2.4 to an absolute escaped path. Empty segments
// are kept: "//" can be a different resource from "/".
func removeDotSegments(p string) string {
	if !strings.Contains(p, "/.") {
		return p
	}
	segs := strings.Split(p, "/")
	out := make([]string, 0, len(segs))
	for i, seg := range segs {
		last := i == len(segs)-1
		switch seg {
		case ".":
			if last {
				out = append(out, "")
			}
		case "..":
			if len(out) > 1 {
				out = out[:len(out)-1]
			}
			if last {
				out = append(out, "")
			}
		default:
			out = append(out, seg)
		}
	}
	return strings.Join(out, "/")
}
