// Package weburl holds the one definition of a web address the keeper fetches: an absolute http
// or https URL with a host and without embedded credentials, in normalised spelling. The store
// uses it to refuse a module whose source it could not check, and the fetcher uses it for every
// request, so a URL is read the same way where it is declared and where it is fetched.
package weburl

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/tided-io/tided/internal/robots"
)

// Parse reads raw as a web address. It lower-cases the scheme and host, decodes escapes of
// unreserved characters in the path and removes "." and ".." segments (RFC 3986 sections 6.2.2
// and 5.2.4), so the robots.txt check and the request see the path a server would route:
// "/public/../private/x" is "/private/x". The query and the fragment are kept as written.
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
	u.Host = strings.ToLower(u.Host)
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
