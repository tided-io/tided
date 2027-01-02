// Package charset reads text documents in the encoding they were written in.
package charset

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/text/encoding/htmlindex"
)

const (
	utf8Name    = "utf-8"
	westernName = "windows-1252" // also what the labels iso-8859-1, latin1 and us-ascii mean
	escapedName = "iso-2022-jp"  // writes every letter in ASCII bytes, after an escape
	utf16Prefix = "utf-16"
)

// marks are the byte order marks a browser obeys.
var marks = []struct{ name, mark string }{
	{utf8Name, "\xef\xbb\xbf"},
	{"utf-16be", "\xfe\xff"},
	{"utf-16le", "\xff\xfe"},
}

// ToUTF8 returns a text document in UTF-8, and the name of the encoding it was read in, which is
// "" when doc is returned byte for byte. contentType is the document's Content-Type with its
// parameters.
//
// A byte order mark names the encoding and is no part of the text. Without one the bytes speak
// before any label does, because a label is often no more than the default of a server: a document
// that is valid UTF-8 is UTF-8, for text in another encoding is that only by a rare chance. Any
// other is read by the charset of its Content-Type, then by the encoding it names itself. When
// neither names one, the name is windows-1252, or one of the two says UTF-8 and the other does not,
// it is UTF-8 with some damaged letters if most of its letters read as UTF-8. If not, the other
// name counts, and without one windows-1252, the encoding browsers fall back to. What does not look
// like text is returned as it came.
func ToUTF8(doc []byte, contentType string) (text []byte, from string) {
	for _, m := range marks {
		if rest, ok := bytes.CutPrefix(doc, []byte(m.mark)); ok {
			return decode(rest, m.name)
		}
	}
	valid := utf8.Valid(doc)
	hasNUL, hasEscape := bytes.IndexByte(doc, 0) >= 0, bytes.IndexByte(doc, 0x1b) >= 0
	if valid && !hasNUL && !hasEscape {
		return doc, ""
	}
	name := nameOf(assigned(contentType, "charset"))
	own, saysUTF8 := named(doc, contentType)
	if name == "" || name == utf8Name {
		name, saysUTF8 = own, saysUTF8 || name == utf8Name
	}
	wide := strings.HasPrefix(name, utf16Prefix)
	switch {
	case wide && hasNUL, name == escapedName && hasEscape:
		// Text in these two passes for UTF-8, so the label alone tells.
	case valid, !isText(doc, contentType):
		return doc, ""
	case (name == "" || name == westernName || saysUTF8) && mostlyUTF8(doc):
		name = utf8Name
	case name == "" || wide:
		name = westernName
	}
	return decode(doc, name)
}

// NewXMLDecoder returns a decoder for an XML document that ToUTF8 has returned. Its first line
// still names the encoding it was written in, and the decoder of the standard library refuses any
// name but UTF-8.
func NewXMLDecoder(text []byte) *xml.Decoder {
	dec := xml.NewDecoder(bytes.NewReader(text))
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	return dec
}

func decode(doc []byte, name string) (text []byte, from string) {
	enc, err := htmlindex.Get(name)
	if err != nil {
		return doc, ""
	}
	// A byte that stands for no letter becomes U+FFFD.
	text, err = enc.NewDecoder().Bytes(doc)
	if err != nil {
		return doc, ""
	}
	return text, name
}

// nameOf returns the standard name of the encoding a label stands for. A label the standard does
// not know, or knows and gives no letters to, names none.
func nameOf(label string) string {
	enc, err := htmlindex.Get(label)
	if err != nil {
		return ""
	}
	name, err := htmlindex.Name(enc)
	if err != nil || name == "replacement" || name == "x-user-defined" {
		return ""
	}
	return name
}

// named returns the encoding a document names itself, in its XML declaration or, when it is a
// page, in the first <meta> that does, and "" when it names none. Its bytes have shown by now that
// it is not plain UTF-8, and a name that could be read is not written in UTF-16, so these two are
// passed over. saysUTF8 reports whether UTF-8 was named on the way.
func named(doc []byte, contentType string) (name string, saysUTF8 bool) {
	other := func(label string) string {
		switch name := nameOf(label); {
		case name == utf8Name:
			saysUTF8 = true
			return ""
		case strings.HasPrefix(name, utf16Prefix):
			return ""
		default:
			return name
		}
	}
	if rest, ok := bytes.CutPrefix(bytes.TrimLeft(doc, " \t\r\n"), []byte("<?xml")); ok {
		if decl, _, ok := bytes.Cut(rest, []byte("?>")); ok {
			if name := other(assigned(string(decl), "encoding")); name != "" {
				return name, saysUTF8
			}
		}
	}
	if media := mediaType(contentType); media != "" && !isPage(media) {
		return "", saysUTF8
	}
	z := html.NewTokenizer(bytes.NewReader(doc))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return "", saysUTF8
		case html.StartTagToken, html.SelfClosingTagToken:
			tag, more := z.TagName()
			if string(tag) != "meta" {
				continue
			}
			label, content, declares := "", "", false
			for more {
				var key, val []byte
				key, val, more = z.TagAttr()
				switch string(key) {
				case "charset":
					label = string(val)
				case "content":
					content = string(val)
				case "http-equiv":
					declares = strings.EqualFold(string(val), "content-type")
				}
			}
			if label == "" && declares {
				label = assigned(content, "charset")
			}
			if name := other(label); name != "" {
				return name, saysUTF8
			}
		}
	}
}

// assigned returns the value s gives to key, with or without quotes, in lower case: "gbk" for
// `text/html; charset="GBK"`.
func assigned(s, key string) string {
	const space = " \t\r\n\f"
	s = strings.ToLower(s)
	for {
		_, rest, ok := strings.Cut(s, key)
		if !ok {
			return ""
		}
		s = strings.TrimLeft(rest, space)
		value, ok := strings.CutPrefix(s, "=")
		if !ok {
			continue
		}
		value = strings.TrimLeft(value, space)
		if value != "" && (value[0] == '"' || value[0] == '\'') {
			value, _, _ = strings.Cut(value[1:], value[:1])
			return value
		}
		if end := strings.IndexAny(value, ";"+space); end >= 0 {
			value = value[:end]
		}
		return value
	}
}

// mostlyUTF8 reports whether more of the letters outside ASCII read as UTF-8 than do not.
func mostlyUTF8(doc []byte) bool {
	letters, damaged := 0, 0
	for len(doc) > 0 {
		r, size := utf8.DecodeRune(doc)
		switch {
		case size > 1:
			letters++
		case r == utf8.RuneError:
			damaged++
		}
		doc = doc[size:]
	}
	return letters > damaged
}

// isText reports whether a document that is not UTF-8 can be text in another encoding. It opens
// like text, and holds no NUL, which only a page may have by accident.
func isText(doc []byte, contentType string) bool {
	kind := http.DetectContentType(doc)
	if strings.HasPrefix(kind, "text/html") {
		return true
	}
	if isPage(mediaType(contentType)) && bytes.HasPrefix(bytes.TrimLeft(doc, " \t\r\n"), []byte("<")) {
		return true
	}
	return strings.HasPrefix(kind, "text/") && bytes.IndexByte(doc, 0) < 0
}

func mediaType(contentType string) string {
	media, _, _ := strings.Cut(contentType, ";")
	return strings.ToLower(strings.TrimSpace(media))
}

func isPage(media string) bool {
	return media == "text/html" || media == "application/xhtml+xml"
}
