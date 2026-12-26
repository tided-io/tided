package attach

import (
	"bytes"
	"fmt"
	"strings"
)

// Diff describes an edit by the text it removes and adds, with the line of the original file each
// part starts on. docs is the file as it was, then the file after each single replacement, so an
// edit made in several places prints several parts.
//
// Text around an edit is never printed: a neighbouring entry can hold a token, and a file on one
// line is all neighbours. Where a changed line also holds unchanged text, that text is shown as
// an ellipsis.
func Diff(docs ...[]byte) string {
	var b strings.Builder
	var past []window
	for i := 1; i < len(docs); i++ {
		w, ok := windowOf(docs[i-1], docs[i])
		if !ok {
			continue
		}
		at := w.at
		for j := len(past) - 1; j >= 0; j-- {
			at = past[j].before(at)
		}
		writeWindow(&b, docs[0], at, docs[i-1], docs[i], w)
		past = append(past, w)
	}
	return b.String()
}

// window is the one place two documents differ: removed bytes of the first and added bytes of the
// second, both starting at offset at.
type window struct {
	at             int
	removed, added []byte
}

// before maps an offset in the document after this window's edit to the document before it.
func (w window) before(offset int) int {
	switch {
	case offset >= w.at+len(w.added):
		return offset - len(w.added) + len(w.removed)
	case offset > w.at:
		return w.at
	}
	return offset
}

func windowOf(before, after []byte) (window, bool) {
	if bytes.Equal(before, after) {
		return window{}, false
	}
	p := 0
	for p < len(before) && p < len(after) && before[p] == after[p] {
		p++
	}
	s := 0
	for s < len(before)-p && s < len(after)-p && before[len(before)-1-s] == after[len(after)-1-s] {
		s++
	}
	removed, added := len(before)-s-p, len(after)-s-p
	// An insertion or a deletion of text that repeats its surroundings can be placed in more than
	// one position. Take the leftmost, which is where an entry starts and not the middle of one.
	if removed == 0 {
		for p > 0 && after[p-1] == after[p+added-1] {
			p--
		}
	} else if added == 0 {
		for p > 0 && before[p-1] == before[p+removed-1] {
			p--
		}
	}
	return window{at: p, removed: before[p : p+removed], added: after[p : p+added]}, true
}

func startsWithLineEnd(text []byte) int {
	switch {
	case bytes.HasPrefix(text, []byte("\r\n")):
		return 2
	case bytes.HasPrefix(text, []byte("\n")):
		return 1
	}
	return 0
}

func writeWindow(b *strings.Builder, original []byte, originalAt int, before, after []byte, w window) {
	if originalAt > len(original) {
		originalAt = len(original)
	}
	line := 1 + bytes.Count(original[:originalAt], []byte("\n"))
	midLine := w.at > 0 && before[w.at-1] != '\n'
	// When every part starts with a line end, the text shown starts on the next line.
	nextLine := midLine
	for _, text := range [][]byte{w.removed, w.added} {
		if len(text) > 0 && startsWithLineEnd(text) == 0 {
			nextLine = false
		}
	}
	if nextLine {
		line++
	}
	fmt.Fprintf(b, "@@ line %d\n", line)
	part := func(sign string, doc, text []byte) {
		if len(text) == 0 {
			return
		}
		end := w.at + len(text)
		lead := midLine
		if n := startsWithLineEnd(text); lead && n > 0 {
			text, lead = text[n:], false
		}
		trail := end < len(doc) && doc[end] != '\n' && !bytes.HasPrefix(doc[end:], []byte("\r\n"))
		if bytes.HasSuffix(text, []byte("\n")) {
			text, trail = bytes.TrimSuffix(bytes.TrimSuffix(text, []byte("\n")), []byte("\r")), false
		}
		lines := strings.Split(strings.ReplaceAll(string(text), "\r\n", "\n"), "\n")
		for i, l := range lines {
			open, cut := i == 0 && lead, i == len(lines)-1 && trail
			if (open || cut) && strings.TrimSpace(l) == "" {
				continue // indentation next to unchanged text
			}
			if open {
				l = "…" + l
			}
			if cut {
				l += "…"
			}
			b.WriteString(sign + " " + l + "\n")
		}
	}
	part("-", before, w.removed)
	part("+", after, w.added)
}
