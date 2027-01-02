package weburl

import "testing"

func TestLinkQuery(t *testing.T) {
	for _, tc := range []struct{ name, link, from, want string }{
		{"letters in the query", "/fare?city=東京&n=2", "shift_jis", "/fare?city=%93%8C%8B%9E&n=2"},
		{"letters that end in an ascii byte", "/fare?for=大人", "shift_jis", "/fare?for=%91%E5%90l"},
		{"letters in the path", "/運賃?city=東京", "gbk", "/運賃?city=%96%7C%BE%A9"},
		{"no query", "/運賃", "shift_jis", "/運賃"},
		{"letters in the fragment", "/fare?n=2#運賃?", "shift_jis", "/fare?n=2#運賃?"},
		{"a fragment alone", "#運賃?", "shift_jis", "#運賃?"},
		{"escaped by the page", "/fare?city=%93%8C%8B%9E", "shift_jis", "/fare?city=%93%8C%8B%9E"},
		{"a letter the encoding does not have", "/fare?sum=2€", "shift_jis", "/fare?sum=2%26%238364%3B"},
		{"a page in UTF-8", "/fare?city=東京", "", "/fare?city=東京"},
		{"a page with a UTF-8 mark", "/fare?city=東京", "utf-8", "/fare?city=東京"},
		{"a page in UTF-16", "/fare?city=東京", "utf-16le", "/fare?city=東京"},
	} {
		if got := LinkQuery(tc.link, tc.from); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
