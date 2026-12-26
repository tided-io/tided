package robots

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCompiledPolicySemanticsAndRuleCap(t *testing.T) {
	txt := `
User-agent: *
Disallow: /private/
Allow: /private/public.html$
Disallow: /search/*.pdf$
Crawl-delay: 2.5

User-agent: TIDED
Disallow: /secret/
Allow: /secret/open
Crawl-delay: 1
`
	c := Compile(txt)
	if c.Delay() != time.Second {
		t.Fatalf("delay = %v, want 1s", c.Delay())
	}
	if ok, _ := c.Match("/secret/foo", ""); ok {
		t.Fatalf("expected /secret/foo disallowed")
	}
	if ok, _ := c.Match("/secret/open/page", ""); !ok {
		t.Fatalf("expected /secret/open/page allowed")
	}
	if ok, _ := c.Match("/private/foo", ""); !ok {
		t.Fatalf("expected more-specific TIDED group to override * group")
	}

	// Wildcard + exact end-anchor in * group.
	cWild := Compile("User-agent: *\nDisallow: /docs/*.pdf$\nAllow: /docs/public.pdf$\n")
	if ok, _ := cWild.Match("/docs/secret.pdf", ""); ok {
		t.Fatalf("expected /docs/secret.pdf disallowed")
	}
	if ok, _ := cWild.Match("/docs/secret.pdf.html", ""); !ok {
		t.Fatalf("expected /docs/secret.pdf.html allowed because of $ anchor")
	}
	if ok, _ := cWild.Match("/docs/public.pdf", ""); !ok {
		t.Fatalf("expected /docs/public.pdf allowed by longer Allow rule")
	}

	// Adversarial large robots.txt is bounded at MaxRules.
	var sb strings.Builder
	sb.WriteString("User-agent: *\n")
	for i := 0; i < MaxRules+500; i++ {
		fmt.Fprintf(&sb, "Disallow: /p%d/*\n", i)
	}
	big := Compile(sb.String())
	if len(big.rules) != MaxRules {
		t.Fatalf("compiled %d rules, want cap %d", len(big.rules), MaxRules)
	}
}

func TestMatchComparesOneSpellingOfAPath(t *testing.T) {
	c := Compile("User-agent: *\nDisallow: /private/\nDisallow: /%63af%c3%a9\nDisallow: /search?q=a\nDisallow: /menü\nAllow: /private/%2Fopen\n")
	for _, tc := range []struct {
		path, query string
		allowed     bool
	}{
		{"/private/x", "", false},
		{"/%70rivate/x", "", false},
		{"/%70%72%69%76%61%74%65/x", "", false},
		{"/private%2Fx", "", true},     // an escaped slash is data inside one segment
		{"/private/%2fopen", "", true}, // hex digits compare without case
		{"/caf%C3%A9", "", false},
		{"/caf%c3%a9/menu", "", false},
		{"/search", "q=%61", false},
		{"/search", "q=b", true},
		{"/men%C3%BC", "", false},
		{"/open", "", true},
	} {
		if got, _ := c.Match(tc.path, tc.query); got != tc.allowed {
			t.Errorf("Match(%q, %q) = %v, want %v", tc.path, tc.query, got, tc.allowed)
		}
	}
	for in, want := range map[string]string{
		"":                 "",
		"/plain/path":      "/plain/path",
		"/%7Euser/%2e%2E/": "/~user/../",
		"/a%2fb%3fc":       "/a%2Fb%3Fc",
		"/bad%zz%4":        "/bad%zz%4",
		"/é":               "/%C3%A9",
	} {
		if got := NormalizePath(in); got != want {
			t.Errorf("NormalizePath(%q) = %q, want %q", in, got, want)
		}
		if again := NormalizePath(want); again != want {
			t.Errorf("NormalizePath is not stable on %q: %q", want, again)
		}
	}
}

// A path with doubled slashes is allowed only when the merged spelling is allowed too: a server
// that merges slashes serves the same resource for both.
func TestMatchChecksTheMergedSpellingOfDoubledSlashes(t *testing.T) {
	c := Compile("User-agent: *\nDisallow: /private/\nDisallow: /a/b\nAllow: /a/b/open\n")
	for path, want := range map[string]bool{
		"/private/x":              false,
		"//private/x":             false,
		"///private//x":           false,
		"/open//private/x":        true, // merged: /open/private/x, which no rule covers
		"/a//b":                   false,
		"/a//b/open":              true,
		"//a/b//open":             true,
		"/open/x":                 true,
		"//open//x":               true,
		"/web/2020/http://e.test": true, // doubled slashes are kept in the request; only the check merges
		"/private%2Fx":            true, // an escaped slash is another path (RFC 3986, RFC 9309)
	} {
		if got, _ := c.Match(path, ""); got != want {
			t.Errorf("Match(%q) = %v, want %v", path, got, want)
		}
	}
	// A rule the site wrote with doubled slashes still applies to that spelling alone.
	d := Compile("User-agent: *\nDisallow: //cdn/\n")
	if got, _ := d.Match("//cdn/x", ""); got {
		t.Error("a rule written with doubled slashes did not match its own spelling")
	}
	if got, _ := d.Match("/cdn/x", ""); !got {
		t.Error("a rule written with doubled slashes matched the single-slash path")
	}
	// The query is compared as written.
	q := Compile("User-agent: *\nDisallow: /search?q=\n")
	if got, _ := q.Match("//search", "q=a//b"); got {
		t.Error("the merged spelling of the path was not checked with its query")
	}
}
