package attach

import (
	"bytes"
	"strings"
)

// An instruction file is edited between two marker lines. Everything outside the markers is the
// file's own and stays as it was. The markers suit a file people write by hand; a file another
// program rewrites (Codex's config.toml) is edited by its structure instead, in codextoml.go.

// Markers are the two lines that fence TIDED's block in a text file.
type Markers struct{ Begin, End string }

// MarkdownMarkers fence the block in a Markdown instruction file.
var MarkdownMarkers = Markers{Begin: "<!-- tided:begin -->", End: "<!-- tided:end -->"}

// blockRange finds the marker block in doc: the offsets of the begin line's first byte and of the
// byte after the end line. A begin marker with no end after it, or two blocks, is a file the
// installer does not understand.
func blockRange(doc []byte, m Markers) (start, end int, found bool, err error) {
	start, end = -1, -1
	offset := 0
	for _, line := range bytes.SplitAfter(doc, []byte("\n")) {
		text := strings.TrimRight(string(line), "\r\n")
		switch strings.TrimSpace(text) {
		case m.Begin:
			if start >= 0 {
				return 0, 0, false, leftAlone("the marker %q occurs twice", m.Begin)
			}
			start = offset
		case m.End:
			if start < 0 || end >= 0 {
				return 0, 0, false, leftAlone("the marker %q has no %q before it", m.End, m.Begin)
			}
			end = offset + len(line)
		}
		offset += len(line)
	}
	if start >= 0 && end < 0 {
		return 0, 0, false, leftAlone("the marker %q has no %q after it", m.Begin, m.End)
	}
	return start, end, start >= 0, nil
}

func newlineOf(doc []byte) string {
	if bytes.Contains(doc, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}

// SetBlock returns doc with body between the markers: the block that is there is replaced, and a
// file without one gets it at its end, after one blank line.
func SetBlock(doc []byte, m Markers, body string) (out []byte, changed bool, err error) {
	start, end, found, err := blockRange(doc, m)
	if err != nil {
		return nil, false, err
	}
	nl := newlineOf(doc)
	block := m.Begin + nl + strings.ReplaceAll(strings.TrimRight(body, "\n"), "\n", nl) + nl + m.End + nl
	if found {
		out = splice(doc, start, end, []byte(block))
		return out, !bytes.Equal(out, doc), nil
	}
	out = append([]byte{}, doc...)
	if len(out) > 0 {
		if !bytes.HasSuffix(out, []byte("\n")) {
			out = append(out, nl...)
		}
		out = append(out, nl...)
	}
	return append(out, block...), true, nil
}

// DeleteBlock returns doc without the marker block and without the one blank line SetBlock put
// in front of it, so a file that got the block and lost it again is the file it was.
func DeleteBlock(doc []byte, m Markers) (out []byte, changed bool, err error) {
	start, end, found, err := blockRange(doc, m)
	if err != nil || !found {
		return doc, false, err
	}
	nl := newlineOf(doc)
	if end == len(doc) && bytes.HasSuffix(doc[:start], []byte(nl+nl)) {
		start -= len(nl)
	}
	return splice(doc, start, end, nil), true, nil
}
