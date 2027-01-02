package charset

import (
	"strings"
	"testing"
)

// The same sentence, a fare, as another program wrote it in the encodings of the older web.
const (
	japanese = "大人の運賃は二百円です。"
	sjis     = "\x91\xe5\x90l\x82\xcc\x89^\x92\xc0\x82\xcd\x93\xf1\x95S\x89~\x82\xc5\x82\xb7\x81B"
	eucjp    = "\xc2\xe7\xbf\xcd\xa4\xce\xb1\xbf\xc4\xc2\xa4\xcf\xc6\xf3\xc9\xb4\xb1\xdf\xa4\xc7\xa4\xb9\xa1\xa3"
	chinese  = "成人票价两百元。"
	gbk      = "\xb3\xc9\xc8\xcb\xc6\xb1\xbc\xdb\xc1\xbd\xb0\xd9\xd4\xaa\xa1\xa3"
	french   = "Prix réduit à l’étudiant : 2 €"
	western  = "Prix r\xe9duit \xe0 l\x92\xe9tudiant : 2 \x80"
	polish   = "Bilet dla dorosłych: dwieście złotych"
	latin2   = "Bilet dla doros\xb3ych: dwie\xb6cie z\xb3otych"
	russian  = "Взрослый билет"
	koi8     = "\xf7\xda\xd2\xcf\xd3\xcc\xd9\xca \xc2\xc9\xcc\xc5\xd4"
)

func page(head, text string) string {
	return "<!doctype html><html><head>" + head + "</head><body><p>" + text + "</p></body></html>"
}

// wide writes s in UTF-16, the low byte of each letter first.
func wide(s string) string {
	var b strings.Builder
	for _, r := range s {
		b.WriteByte(byte(r))
		b.WriteByte(byte(r >> 8))
	}
	return b.String()
}

func TestToUTF8(t *testing.T) {
	late := "<script>" + strings.Repeat("var fare = 200;\n", 200) + "</script>"
	for _, tc := range []struct{ name, contentType, doc, want, from string }{
		{"ascii", "text/html", page("", "Adult fare"), page("", "Adult fare"), ""},
		{"utf-8", "text/html; charset=utf-8", page("", french), page("", french), ""},
		{"utf-8 under the default label of a server", "text/html; charset=ISO-8859-1", page("", french), page("", french), ""},
		{"utf-8 under the label of another encoding", "text/plain; charset=GBK", french, french, ""},
		{"ascii with an escape in it", "text/plain", "\x1b[1mfare\x1b[0m", "\x1b[1mfare\x1b[0m", ""},

		{"label of the response", "text/html; charset=Shift_JIS", page("", sjis), page("", japanese), "shift_jis"},
		{"quoted label, other parameters", `text/html; x=1; Charset = "Shift_JIS"; y=2`, page("", sjis), page("", japanese), "shift_jis"},
		{"label of the response before that of the page", "text/html; charset=gbk", page(`<meta charset="shift_jis">`, gbk), page(`<meta charset="shift_jis">`, chinese), "gbk"},
		{"label no encoding has", "text/html; charset=none", page(`<meta charset="gbk">`, gbk), page(`<meta charset="gbk">`, chinese), "gbk"},
		{"label the bytes refute", "text/html; charset=utf-8", page(`<meta charset="gbk">`, gbk), page(`<meta charset="gbk">`, chinese), "gbk"},
		{"meta charset", "text/html", page("<META CHARSET='KOI8-R'>", koi8), page("<META CHARSET='KOI8-R'>", russian), "koi8-r"},
		{"meta http-equiv", "text/html", page(`<meta http-equiv="Content-Type" content="text/html; charset=euc-jp">`, eucjp), page(`<meta http-equiv="Content-Type" content="text/html; charset=euc-jp">`, japanese), "euc-jp"},
		{"meta that describes and does not declare", "text/html", page(`<meta name="description" content="charset=gbk">`, western), page(`<meta name="description" content="charset=gbk">`, french), "windows-1252"},
		{"meta far down the head", "text/html", page(late+`<meta charset="iso-8859-2">`, latin2), page(late+`<meta charset="iso-8859-2">`, polish), "iso-8859-2"},
		{"xml declaration", "application/rss+xml", `<?xml version="1.0" encoding="ISO-8859-2"?><t>` + latin2 + `</t>`, `<?xml version="1.0" encoding="ISO-8859-2"?><t>` + polish + `</t>`, "iso-8859-2"},
		{"meta of a text that is no page", "text/plain", `Write <meta charset="gbk">. ` + western, `Write <meta charset="gbk">. ` + french, "windows-1252"},

		{"no label", "text/html", page("", western), page("", french), "windows-1252"},
		{"no type", "", page("", western), page("", french), "windows-1252"},
		{"utf-8 by its label only", "text/csv; charset=utf-8", "fare\n" + western, "fare\n" + french, "windows-1252"},
		{"one damaged letter", "text/html; charset=utf-8", page("", french+" caf\xe9"), page("", french+" caf\ufffd"), "utf-8"},
		{"one damaged letter beside a name of old", "text/html; charset=utf-8", page(`<meta charset="gb2312">`, chinese+"\xb3"), page(`<meta charset="gb2312">`, chinese+"\ufffd"), "utf-8"},
		{"one damaged letter in a page that names two", "text/html", page(`<meta charset="utf-8"><meta charset="gb2312">`, chinese+"\xb3"), page(`<meta charset="utf-8"><meta charset="gb2312">`, chinese+"\ufffd"), "utf-8"},
		{"one damaged letter in a page that says utf-8 under a name of old", "text/html; charset=gbk", page(`<meta charset="utf-8">`, chinese+"\xb3"), page(`<meta charset="utf-8">`, chinese+"\ufffd"), "utf-8"},
		{"another encoding under the page's own utf-8", "text/html; charset=gbk", page(`<meta charset="utf-8">`, gbk), page(`<meta charset="utf-8">`, chinese), "gbk"},
		{"one damaged letter under the default label of a server", "text/html; charset=iso-8859-1", page("", french+" caf\xe9"), page("", french+" caf\ufffd"), "utf-8"},

		{"utf-8 mark", "application/json", "\xef\xbb\xbf{\"fare\":2}", "{\"fare\":2}", "utf-8"},
		{"utf-16 mark", "text/plain; charset=utf-8", "\xff\xfe" + wide(japanese), japanese, "utf-16le"},
		{"utf-16 label", "text/html; charset=utf-16le", wide(page("", japanese)), page("", japanese), "utf-16le"},
		{"utf-16 label on ascii", "text/html; charset=utf-16", page("", "Adult fare"), page("", "Adult fare"), ""},
		{"utf-16 label on another encoding", "text/html; charset=utf-16", page("", western), page("", french), "windows-1252"},
		{"utf-16 named by a page that can be read", "text/html", page(`<meta charset="utf-16">`, western), page(`<meta charset="utf-16">`, french), "windows-1252"},
		{"letters written in ascii", "text/html; charset=iso-2022-jp", page("", "\x1b$BBg?M$N1?DB\x1b(B"), page("", "大人の運賃"), "iso-2022-jp"},

		{"pdf", "text/html; charset=iso-8859-1", "%PDF-1.7\n\xe2\xe3\xcf\xd3\n", "%PDF-1.7\n\xe2\xe3\xcf\xd3\n", ""},
		{"text with a payload", "text/plain", "#!/bin/sh\n" + strings.Repeat("# fare\n", 100) + "\xff\x00\xfe", "#!/bin/sh\n" + strings.Repeat("# fare\n", 100) + "\xff\x00\xfe", ""},
		{"page with a stray NUL", "text/html", page("", western+"\x00"), page("", french+"\x00"), "windows-1252"},
		{"page with a stray NUL that opens with any tag", "text/html", "<center>" + western + "\x00</center>", "<center>" + french + "\x00</center>", "windows-1252"},
		{"picture sent as a page", "text/html", "\x89PNG\r\n\x1a\n\x00\xe9", "\x89PNG\r\n\x1a\n\x00\xe9", ""},
		{"empty", "text/html; charset=gbk", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, from := ToUTF8([]byte(tc.doc), tc.contentType)
			if string(text) != tc.want || from != tc.from {
				t.Fatalf("ToUTF8 = %q from %q, want %q from %q", text, from, tc.want, tc.from)
			}
		})
	}
}

// A document that is UTF-8 is not copied: every page that is read passes through here.
func TestToUTF8KeepsUTF8(t *testing.T) {
	doc := []byte(page("", french))
	if text, _ := ToUTF8(doc, "text/html"); &text[0] != &doc[0] {
		t.Error("a UTF-8 document was copied")
	}
}

func TestNewXMLDecoder(t *testing.T) {
	text, from := ToUTF8([]byte(`<?xml version="1.0" encoding="iso-8859-2"?><fare>`+latin2+`</fare>`), "text/xml")
	var fare string
	if err := NewXMLDecoder(text).Decode(&fare); err != nil || fare != polish || from != "iso-8859-2" {
		t.Fatalf("decoded %q from %q, error %v", fare, from, err)
	}
}
