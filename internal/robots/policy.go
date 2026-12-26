// Package robots evaluates the keeper's supported robots.txt directives.
package robots

import (
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MaxRules caps the number of Allow/Disallow rules compiled from a single robots.txt document
// to prevent CPU/memory amplification from adversarial 512 KiB wildcard files.
const MaxRules = 4096

type robotGroup struct {
	agents []string
	rules  [][2]string
	delay  time.Duration
}

type compiledRule struct {
	allow  bool
	length int
	exact  bool
	prefix string
	re     *regexp.Regexp
}

// Compiled holds a pre-parsed, pre-compiled robots.txt policy for TIDED's user-agent so repeated
// URL checks against the same origin perform zero re-parsing and zero regex recompilation.
type Compiled struct {
	rules []compiledRule
	delay time.Duration
}

// lines splits a robots.txt file into its lines. A line ends at CR LF, LF or a lone CR (RFC 9309
// section 2.2), and a byte order mark before the first line is not part of it: a file saved by an
// editor that writes one, or with classic Mac line ends, holds the same rules as any other.
func lines(text string) []string {
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.Split(text, "\n")
}

// productToken reads the value of a User-agent line as the product token it names, in lower case:
// "*", or the letters, hyphens and underscores it starts with (RFC 9309 section 2.2.1). A site that
// writes the token the way a User-Agent header spells it, "TIDED/0.1", names "tided".
func productToken(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "*" {
		return value
	}
	end := 0
	for end < len(value) {
		c := value[end]
		if !(c >= 'a' && c <= 'z') && c != '-' && c != '_' {
			break
		}
		end++
	}
	return value[:end]
}

// Compile parses text once and compiles the matching Allow/Disallow rules and Crawl-delay for TIDED.
func Compile(text string) *Compiled {
	var groups []robotGroup
	var group robotGroup
	directives := false
	for _, line := range lines(text) {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if key == "user-agent" {
			if directives {
				groups = append(groups, group)
				group = robotGroup{}
				directives = false
			}
			group.agents = append(group.agents, productToken(value))
			continue
		}
		if len(group.agents) == 0 {
			continue
		}
		switch key {
		case "allow", "disallow":
			directives = true
			group.rules = append(group.rules, [2]string{key, value})
		case "crawl-delay":
			directives = true
			n, e := strconv.ParseFloat(value, 64)
			if e == nil && n > 0 {
				if n > 3600 {
					n = 3600
				}
				group.delay = time.Duration(n * float64(time.Second))
			}
		}
	}
	groups = append(groups, group)

	best := -1
	for _, g := range groups {
		for _, a := range g.agents {
			if a == "*" && best < 0 {
				best = 0
			}
			if a != "" && a != "*" && strings.HasPrefix("tided", a) && len(a) > best {
				best = len(a)
			}
		}
	}

	c := &Compiled{}
	for _, g := range groups {
		match := false
		for _, a := range g.agents {
			if (best == 0 && a == "*") || (best > 0 && len(a) == best && strings.HasPrefix("tided", a)) {
				match = true
				break
			}
		}
		if !match {
			continue
		}
		if g.delay > c.delay {
			c.delay = g.delay
		}
		for _, rule := range g.rules {
			if len(c.rules) >= MaxRules {
				break
			}
			if rule[1] == "" {
				continue
			}
			pat := NormalizePath(rule[1])
			end := strings.HasSuffix(pat, "$")
			if end {
				pat = strings.TrimSuffix(pat, "$")
			}
			cr := compiledRule{
				allow:  rule[0] == "allow",
				length: len(strings.ReplaceAll(pat, "*", "")),
				exact:  end,
				prefix: pat,
			}
			if strings.Contains(pat, "*") {
				expr := "^" + strings.ReplaceAll(regexp.QuoteMeta(pat), `\*`, ".*")
				if end {
					expr += "$"
				}
				re, err := regexp.Compile(expr)
				if err != nil {
					continue
				}
				cr.re = re
			}
			c.rules = append(c.rules, cr)
		}
	}
	return c
}

// Delay returns the highest Crawl-delay directive in the compiled policy.
func (c *Compiled) Delay() time.Duration {
	if c == nil {
		return 0
	}
	return c.delay
}

// Match evaluates path and query against the pre-compiled policy. The path is compared in the one
// spelling RFC 9309 asks for. When it holds doubled slashes it is compared a second time with
// them merged, and the answer is allow only when both spellings are allowed: many servers route
// "//private/x" to "/private/x", and a rule a site wrote for one must hold for the other.
func (c *Compiled) Match(path, query string) (bool, time.Duration) {
	if c == nil {
		return true, 0
	}
	if path == "" {
		path = "/"
	}
	norm := NormalizePath(path)
	suffix := ""
	if query != "" {
		suffix = "?" + NormalizePath(query)
	}
	allow := c.allows(norm + suffix)
	if allow && strings.Contains(norm, "//") {
		allow = c.allows(mergeSlashes(norm) + suffix)
	}
	return allow, c.delay
}

// allows applies the longest-match rule of RFC 9309 to one normalised target.
func (c *Compiled) allows(target string) bool {
	allow, longest := true, -1
	for _, r := range c.rules {
		var matched bool
		switch {
		case r.re != nil:
			matched = r.re.MatchString(target)
		case r.exact:
			matched = target == r.prefix
		default:
			matched = strings.HasPrefix(target, r.prefix)
		}
		if matched {
			if r.length > longest || (r.length == longest && r.allow) {
				longest = r.length
				allow = r.allow
			}
		}
	}
	return allow
}

// mergeSlashes collapses each run of slashes in a path to one.
func mergeSlashes(path string) string {
	var b strings.Builder
	b.Grow(len(path))
	prev := byte(0)
	for i := 0; i < len(path); i++ {
		if path[i] == '/' && prev == '/' {
			continue
		}
		b.WriteByte(path[i])
		prev = path[i]
	}
	return b.String()
}

// NormalizePath puts a URL path, a query or a robots.txt rule into the one spelling RFC 9309
// section 2.2.2 compares: a percent-escape of an unreserved character (a letter, a digit, "-",
// ".", "_" or "~") becomes the character, every other escape keeps its meaning with upper-case
// hex digits, and a byte outside ASCII is escaped. Two spellings a server reads as the same path
// then compare equal, so "/%70rivate/" is matched by a rule for "/private/".
func NormalizePath(s string) string {
	clean := true
	for i := 0; i < len(s); i++ {
		if s[i] == '%' || s[i] >= 0x80 {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	const upper = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			v := unhex(s[i+1])<<4 | unhex(s[i+2])
			if isUnreserved(v) {
				b.WriteByte(v)
			} else {
				b.WriteByte('%')
				b.WriteByte(upper[v>>4])
				b.WriteByte(upper[v&0x0f])
			}
			i += 2
		case c >= 0x80:
			b.WriteByte('%')
			b.WriteByte(upper[c>>4])
			b.WriteByte(upper[c&0x0f])
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

func isUnreserved(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// Policy parses text and evaluates path and query in one call. For repeated checks against the same
// origin, prefer Compile(text).Match(path, query).
func Policy(text, path, query string) (bool, time.Duration) {
	return Compile(text).Match(path, query)
}

// Sitemaps extracts deduplicated, sorted HTTP(S) Sitemap URLs from a robots.txt document (RFC 9309).
// Sitemap directives apply outside User-agent groups; URLs with non-HTTP(S) schemes or embedded
// credentials are ignored.
func Sitemaps(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, line := range lines(text) {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(key), "sitemap") {
			continue
		}
		raw := strings.TrimSpace(value)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		scheme := strings.ToLower(u.Scheme)
		if (scheme != "http" && scheme != "https") || u.Host == "" || u.User != nil {
			continue
		}
		u.Scheme = scheme
		u.Host = strings.ToLower(u.Host)
		norm := u.String()
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	return out
}
