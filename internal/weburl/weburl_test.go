package weburl

import "testing"

func TestParseRefusesWhatTheKeeperCannotCheck(t *testing.T) {
	for _, raw := range []string{
		"",
		"   ",
		"example.org/x",
		"//example.org/x",
		"ftp://example.org/x",
		"file:///etc/hosts",
		"custom://catalog/items",
		"http:example.org/x",
		"https:///x",
		"https://:443/x",
		"https://@example.org/private/x",
		"https://user@example.org/private/x",
		"https://user:pw@example.org/private/x",
		"https://exa%6dple.org/private/x",
		`https://example.org\private\x`,
		"https://example.org/private/x#%zz",
		"https://example.org/%zz",
		"https://example.org/a\tb",
		"https://example.org/a\nb",
		"http://@169.254.169.254/latest/meta-data",
	} {
		if u, err := Parse(raw); err == nil {
			t.Errorf("Parse(%q) = %q, want an error", raw, u)
		}
		if err := Check(raw); err == nil {
			t.Errorf("Check(%q) = nil, want an error", raw)
		}
	}
}

func TestParseNormalises(t *testing.T) {
	for in, want := range map[string]string{
		"  https://Example.ORG/Path  ":                "https://example.org/Path",
		"HTTP://example.org:8080":                     "http://example.org:8080",
		"https://example.org/public/../private/x":     "https://example.org/private/x",
		"https://example.org/public/%2E%2e/private/x": "https://example.org/private/x",
		"https://example.org/%7Euser/?q=%7E#%7E":      "https://example.org/~user/?q=%7E#%7E",
		"https://[2001:DB8::1]/a/./b":                 "https://[2001:db8::1]/a/b",
		"https://example.org/a//b/":                   "https://example.org/a//b/",
	} {
		u, err := Parse(in)
		if err != nil {
			t.Errorf("Parse(%q): %v", in, err)
			continue
		}
		if got := u.String(); got != want {
			t.Errorf("Parse(%q) = %q, want %q", in, got, want)
		}
		if err := Check(in); err != nil {
			t.Errorf("Check(%q) = %v", in, err)
		}
	}
}
