// Package attach registers TIDED with agent harnesses (docs/design/agent-attach.md, DR-012). It
// edits files that belong to other programs, so every edit changes TIDED's own entry and leaves
// each other byte as it was.
package attach

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// A JSON document is edited by position. The scanner below finds the byte range of one member of
// an object or one element of an array in a document that json.Valid has accepted, and an edit
// replaces, inserts or deletes that range. Nothing else is re-encoded, so key order, indentation,
// number spelling and other programs' entries stay as they were.

// errLeftAlone marks a document the installer does not understand well enough to edit.
var errLeftAlone = errors.New("left alone")

func leftAlone(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errLeftAlone, fmt.Sprintf(format, a...))
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// stringEnd returns the index past the string that starts at b[i] == '"'.
func stringEnd(b []byte, i int) int {
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return len(b)
}

// valueEnd returns the index past the JSON value that starts at b[i].
func valueEnd(b []byte, i int) int {
	if i >= len(b) {
		return len(b)
	}
	switch b[i] {
	case '"':
		return stringEnd(b, i)
	case '{', '[':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				j = stringEnd(b, j) - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return len(b)
	}
	j := i
	for j < len(b) && !strings.ContainsRune(",]} \t\r\n", rune(b[j])) {
		j++
	}
	return j
}

// span is one member of an object or one element of an array.
type span struct {
	key        string // the member's key; empty for an array element
	start, end int    // the member from its key, or the element
	valStart   int    // where the value starts
}

// children lists the members of the object, or the elements of the array, that starts at b[open].
// closeAt is the index of its closing bracket.
func children(b []byte, open int) (out []span, closeAt int, err error) {
	if open >= len(b) || (b[open] != '{' && b[open] != '[') {
		return nil, 0, leftAlone("expected an object or an array")
	}
	object := b[open] == '{'
	closing := byte(']')
	if object {
		closing = '}'
	}
	i := skipSpace(b, open+1)
	for i < len(b) && b[i] != closing {
		s := span{start: i, valStart: i}
		if object {
			if b[i] != '"' {
				return nil, 0, leftAlone("malformed object")
			}
			keyEnd := stringEnd(b, i)
			if err := json.Unmarshal(b[i:keyEnd], &s.key); err != nil {
				return nil, 0, leftAlone("malformed key")
			}
			j := skipSpace(b, keyEnd)
			if j >= len(b) || b[j] != ':' {
				return nil, 0, leftAlone("malformed object")
			}
			s.valStart = skipSpace(b, j+1)
		}
		s.end = valueEnd(b, s.valStart)
		out = append(out, s)
		i = skipSpace(b, s.end)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
	}
	if i >= len(b) {
		return nil, 0, leftAlone("unterminated value")
	}
	return out, i, nil
}

// member finds key among the members of the object at b[open]. A key that occurs twice has no
// one value, so the document is left alone.
func member(b []byte, open int, key string) (s span, found bool, err error) {
	kids, _, err := children(b, open)
	if err != nil {
		return span{}, false, err
	}
	for _, k := range kids {
		if k.key != key {
			continue
		}
		if found {
			return span{}, false, leftAlone("the key %q occurs twice", key)
		}
		s, found = k, true
	}
	return s, found, nil
}

// style is how a document is laid out: its line ending and the whitespace of one indent step.
// A document on one line is compact and gets compact insertions.
type style struct {
	newline, indent string
	compact         bool
}

func styleOf(doc []byte) style {
	st := style{newline: "\n", indent: "  "}
	if bytes.Contains(doc, []byte("\r\n")) {
		st.newline = "\r\n"
	}
	body := bytes.TrimSpace(doc)
	if !bytes.ContainsAny(body, "\n") {
		st.compact = len(body) > 2 // "{}" has no layout of its own
		return st
	}
	for _, line := range bytes.Split(doc, []byte("\n")) {
		trimmed := bytes.TrimLeft(line, " \t")
		if len(trimmed) < len(line) && len(trimmed) > 0 && trimmed[0] == '"' {
			st.indent = string(line[:len(line)-len(trimmed)])
			break
		}
	}
	return st
}

// render encodes v the way the document is laid out, for a value that sits depth levels deep.
func (st style) render(v any, depth int) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if !st.compact {
		enc.SetIndent(strings.Repeat(st.indent, depth), st.indent)
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := bytes.TrimRight(buf.Bytes(), "\n")
	if st.newline != "\n" {
		out = bytes.ReplaceAll(out, []byte("\n"), []byte(st.newline))
	}
	return out, nil
}

func (st style) lineStart(depth int) string {
	if st.compact {
		return ""
	}
	return st.newline + strings.Repeat(st.indent, depth)
}

func splice(doc []byte, start, end int, with []byte) []byte {
	out := make([]byte, 0, len(doc)-(end-start)+len(with))
	out = append(out, doc[:start]...)
	out = append(out, with...)
	return append(out, doc[end:]...)
}

// insertFirst puts a new child first in the container at doc[open], which sits depth levels deep:
// the member key: value of an object, or the element value of an array when key is empty.
// Existing children keep their bytes; the new one goes in front of them, laid out the way the
// container is: on lines of its own, or on the one line the container is written on.
func insertFirst(doc []byte, open int, key string, value any, depth int, st style) ([]byte, error) {
	kids, closeAt, err := children(doc, open)
	if err != nil {
		return nil, err
	}
	inline := len(kids) > 0 && !bytes.Contains(doc[open+1:kids[0].start], []byte("\n"))
	layout := st
	if inline {
		layout.compact = true
	}
	item, err := layout.render(value, depth+1)
	if err != nil {
		return nil, err
	}
	if key != "" {
		k, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		sep := ": "
		if st.compact {
			sep = ":"
		}
		item = append(append(k, sep...), item...)
	}
	var ins []byte
	switch {
	case len(kids) == 0:
		ins = append(ins, st.lineStart(depth+1)...)
		ins = append(ins, item...)
		ins = append(ins, st.lineStart(depth)...)
		return splice(doc, open+1, closeAt, ins), nil
	case inline:
		ins = append(ins, item...)
		ins = append(ins, ',')
		if !st.compact {
			ins = append(ins, ' ')
		}
		return splice(doc, kids[0].start, kids[0].start, ins), nil
	}
	ins = append(ins, st.lineStart(depth+1)...)
	ins = append(ins, item...)
	ins = append(ins, ',')
	return splice(doc, open+1, open+1, ins), nil
}

// removeChild deletes the idx-th child of the container at doc[open] with the one comma that
// separated it from a neighbour. The container stays, empty when that was its only child.
func removeChild(doc []byte, open, idx int) ([]byte, error) {
	kids, closeAt, err := children(doc, open)
	if err != nil {
		return nil, err
	}
	if idx < 0 || idx >= len(kids) {
		return nil, leftAlone("no such entry")
	}
	switch {
	case len(kids) == 1:
		return splice(doc, open+1, closeAt, nil), nil
	case idx == 0 && bytes.Contains(doc[open+1:kids[0].start], []byte("\n")):
		// The inverse of insertFirst for a container laid out on lines: the child goes with the
		// line start in front of it and the comma after it, and the next child keeps its own.
		comma := skipSpace(doc, kids[0].end)
		if comma >= len(doc) || doc[comma] != ',' {
			return nil, leftAlone("no comma after the entry")
		}
		return splice(doc, open+1, comma+1, nil), nil
	case idx < len(kids)-1:
		return splice(doc, kids[idx].start, kids[idx+1].start, nil), nil
	default:
		return splice(doc, kids[idx-1].end, kids[idx].end, nil), nil
	}
}

// checkDocument accepts a document the installer can edit: valid JSON whose root is an object,
// with no byte order mark. Comments make a file something other than JSON, so such a file is
// left alone.
func checkDocument(doc []byte) (root int, err error) {
	if bytes.HasPrefix(doc, []byte("\xef\xbb\xbf")) {
		return 0, leftAlone("the file starts with a byte order mark")
	}
	if !json.Valid(doc) {
		return 0, leftAlone("the file is not plain JSON")
	}
	root = skipSpace(doc, 0)
	if root >= len(doc) || doc[root] != '{' {
		return 0, leftAlone("the file's root is not an object")
	}
	return root, nil
}

// descend walks path from the root object and returns where the last existing object on it
// opens, how many keys of path it consumed, and the value span of the final key when the whole
// path exists.
func descend(doc []byte, root int, path []string) (open, used int, last span, whole bool, err error) {
	open = root
	for i, key := range path {
		s, found, err := member(doc, open, key)
		if err != nil {
			return 0, 0, span{}, false, err
		}
		if !found {
			return open, i, span{}, false, nil
		}
		if i == len(path)-1 {
			return open, i, s, true, nil
		}
		if doc[s.valStart] != '{' {
			return 0, 0, span{}, false, leftAlone("%q is not an object", strings.Join(path[:i+1], "."))
		}
		open = s.valStart
	}
	return open, len(path), span{}, false, nil
}

// SetMember returns doc with the member at path set to value, creating the objects on the way
// that are missing. An empty doc becomes a new document. changed is false when the member
// already holds an equal value.
func SetMember(doc []byte, path []string, value any) (out []byte, changed bool, err error) {
	if len(bytes.TrimSpace(doc)) == 0 {
		doc = []byte("{}\n")
	}
	root, err := checkDocument(doc)
	if err != nil {
		return nil, false, err
	}
	st := styleOf(doc)
	open, used, last, whole, err := descend(doc, root, path)
	if err != nil {
		return nil, false, err
	}
	if whole {
		if sameJSON(doc[last.valStart:last.end], value) {
			return doc, false, nil
		}
		enc, err := st.render(value, len(path))
		if err != nil {
			return nil, false, err
		}
		out = splice(doc, last.valStart, last.end, enc)
	} else {
		// Wrap the value in the objects that are missing, innermost first.
		wrapped := value
		for i := len(path) - 1; i > used; i-- {
			wrapped = orderedObject{{path[i], wrapped}}
		}
		out, err = insertFirst(doc, open, path[used], wrapped, used, st)
		if err != nil {
			return nil, false, err
		}
	}
	if err := verifyEdit(doc, out, path, value); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// DeleteMember returns doc without the member at path. The objects that held it stay.
func DeleteMember(doc []byte, path []string) (out []byte, changed bool, err error) {
	if len(bytes.TrimSpace(doc)) == 0 {
		return doc, false, nil
	}
	root, err := checkDocument(doc)
	if err != nil {
		return nil, false, err
	}
	open, _, _, whole, err := descend(doc, root, path)
	if err != nil {
		return nil, false, err
	}
	if !whole {
		return doc, false, nil
	}
	kids, _, err := children(doc, open)
	if err != nil {
		return nil, false, err
	}
	for i, k := range kids {
		if k.key == path[len(path)-1] {
			out, err = removeChild(doc, open, i)
			if err != nil {
				return nil, false, err
			}
			break
		}
	}
	if err := verifyEdit(doc, out, path, nil); err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// orderedObject encodes as a JSON object with its members in the order given.
type orderedObject []struct {
	Key   string
	Value any
}

func (o orderedObject) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, err := json.Marshal(m.Key)
		if err != nil {
			return nil, err
		}
		buf.Write(k)
		buf.WriteByte(':')
		var vb bytes.Buffer
		enc := json.NewEncoder(&vb)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(m.Value); err != nil {
			return nil, err
		}
		buf.Write(bytes.TrimRight(vb.Bytes(), "\n"))
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func decodeTree(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func sameJSON(encoded []byte, value any) bool {
	want, err := json.Marshal(value)
	if err != nil {
		return false
	}
	a, errA := decodeTree(encoded)
	b, errB := decodeTree(want)
	return errA == nil && errB == nil && reflect.DeepEqual(a, b)
}

// verifyEdit proves an edit did what was asked and nothing else: the result is valid JSON, the
// member at path holds value (or is gone when value is nil), and with that member taken out of
// both documents they hold the same data.
func verifyEdit(before, after []byte, path []string, value any) error {
	if !json.Valid(after) {
		return leftAlone("the edit would not leave valid JSON")
	}
	a, errA := decodeTree(before)
	b, errB := decodeTree(after)
	if errA != nil || errB != nil {
		return leftAlone("the edit could not be checked")
	}
	got, present := lookup(b, path)
	if value == nil {
		if present {
			return leftAlone("the entry is still present after the edit")
		}
	} else {
		enc, err := json.Marshal(got)
		if err != nil || !present || !sameJSON(enc, value) {
			return leftAlone("the entry does not hold the value after the edit")
		}
	}
	if !reflect.DeepEqual(without(a, path), without(b, path)) {
		return leftAlone("the edit would change another entry")
	}
	return nil
}

func lookup(tree any, path []string) (any, bool) {
	for _, key := range path {
		m, ok := tree.(map[string]any)
		if !ok {
			return nil, false
		}
		tree, ok = m[key]
		if !ok {
			return nil, false
		}
	}
	return tree, true
}

// without returns tree with the member at path removed, and with the objects on the way dropped
// when that leaves them empty, so a document that never had them compares equal to one where the
// installer created them.
func without(tree any, path []string) any {
	m, ok := tree.(map[string]any)
	if !ok || len(path) == 0 {
		return tree
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	if len(path) == 1 {
		delete(out, path[0])
		return out
	}
	child, ok := out[path[0]]
	if !ok {
		return out
	}
	pruned := without(child, path[1:])
	if pm, isMap := pruned.(map[string]any); isMap && len(pm) == 0 {
		delete(out, path[0])
	} else {
		out[path[0]] = pruned
	}
	return out
}
