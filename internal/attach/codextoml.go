package attach

import (
	"bytes"
	"reflect"
	"strings"

	"github.com/BurntSushi/toml"
)

// Codex keeps its MCP servers in config.toml, one table per server: [mcp_servers.<name>]. TIDED
// owns the table of its own name and the tables under it, wherever they sit in the file. Codex's
// own `codex mcp add` rewrites the same file and puts new tables where it likes, so the installer
// finds its table by the header, changes those lines alone, and writes only when the file decodes
// to the same values for everyone else before and after.

// codexConfig is the part of config.toml that status reads.
type codexConfig struct {
	Servers map[string]struct {
		Command string   `toml:"command"`
		Args    []string `toml:"args"`
	} `toml:"mcp_servers"`
}

// tomlString writes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c < 0x20 || c == 0x7f:
			b.WriteString(`\u00`)
			b.WriteByte("0123456789ABCDEF"[c>>4])
			b.WriteByte("0123456789ABCDEF"[c&0xf])
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// textLine is one line of a file: its byte range, line end included, and its text without the
// line end and the white space around it.
type textLine struct {
	start, end int
	text       string
}

func linesOf(doc []byte) []textLine {
	var out []textLine
	offset := 0
	for _, raw := range bytes.SplitAfter(doc, []byte("\n")) {
		if len(raw) == 0 {
			continue
		}
		out = append(out, textLine{start: offset, end: offset + len(raw), text: strings.TrimSpace(string(raw))})
		offset += len(raw)
	}
	return out
}

// headerPath returns the keys a line names when the line is a table header, read by the TOML
// decoder itself so that quoted keys, spaces and a trailing comment are its business.
func headerPath(text string) ([]string, bool) {
	if !strings.HasPrefix(text, "[") {
		return nil, false
	}
	var node map[string]any
	if _, err := toml.Decode(text, &node); err != nil {
		return nil, false
	}
	var path []string
	for len(node) == 1 {
		for key, value := range node {
			path = append(path, key)
			switch v := value.(type) {
			case map[string]any:
				node = v
			case []map[string]any:
				node = nil
				if len(v) == 1 {
					node = v[0]
				}
			default:
				node = nil
			}
		}
	}
	return path, len(path) > 0
}

// underOwnTable reports whether a header path names TIDED's table (exact) or a table below it.
func underOwnTable(path []string, exact bool) bool {
	if len(path) < 2 || path[0] != "mcp_servers" || path[1] != ServerName {
		return false
	}
	return (len(path) == 2) == exact
}

// codexTree decodes the file and takes TIDED's table out of the result. rest is what the file
// says for everyone else, own is TIDED's table when present, and servers says whether the file
// has an mcp_servers table at all.
func codexTree(doc []byte) (rest map[string]any, own any, present, servers bool, err error) {
	if _, err := toml.Decode(string(doc), &rest); err != nil {
		return nil, nil, false, false, leftAlone("the file does not parse as TOML")
	}
	if rest == nil {
		rest = map[string]any{}
	}
	switch table := rest["mcp_servers"].(type) {
	case nil:
	case map[string]any:
		servers = true
		own, present = table[ServerName]
		delete(table, ServerName)
		if len(table) == 0 {
			delete(rest, "mcp_servers")
		}
	default:
		return nil, nil, false, false, leftAlone("mcp_servers is not a table")
	}
	return rest, own, present, servers, nil
}

// ownLines finds TIDED's table among the lines: from its header through the last line of the
// table and of the tables under it. Blank lines and comments at its foot stay with the file,
// because they sit in front of whatever follows.
func ownLines(lines []textLine) (first, last int, err error) {
	first = -1
	for i, l := range lines {
		if path, ok := headerPath(l.text); ok && underOwnTable(path, true) {
			if first >= 0 {
				return 0, 0, leftAlone("the file has two [mcp_servers.%s] headers", ServerName)
			}
			first = i
		}
	}
	if first < 0 {
		return 0, 0, leftAlone("mcp_servers.%s is written without a [mcp_servers.%s] header, a form the installer does not edit", ServerName, ServerName)
	}
	last = first
	for i := first + 1; i < len(lines); i++ {
		if path, ok := headerPath(lines[i].text); ok {
			if !underOwnTable(path, false) {
				break
			}
			last = i
			continue
		}
		if lines[i].text != "" && !strings.HasPrefix(lines[i].text, "#") {
			last = i
		}
	}
	return first, last, nil
}

// serversBeforeTables reports whether mcp_servers gets its value in the lines before the first
// table header: as an inline table, or through dotted keys. An inline table is closed, and a
// [mcp_servers.tided] header after it makes a file Codex refuses to load, so the installer adds
// no table to a file written that way.
func serversBeforeTables(doc []byte) (bool, error) {
	end := len(doc)
	for _, l := range linesOf(doc) {
		if _, ok := headerPath(l.text); ok {
			end = l.start
			break
		}
	}
	var top map[string]any
	if _, err := toml.Decode(string(doc[:end]), &top); err != nil {
		return false, leftAlone("the installer cannot tell how mcp_servers is written")
	}
	_, defined := top["mcp_servers"]
	return defined, nil
}

// isCodexEntry reports whether a decoded table is the entry the installer writes: the command,
// the arguments, and no other key.
func isCodexEntry(own any, bin string, args []string) bool {
	table, ok := own.(map[string]any)
	if !ok || len(table) != 2 || table["command"] != bin {
		return false
	}
	list, ok := table["args"].([]any)
	if !ok || len(list) != len(args) {
		return false
	}
	for i, a := range args {
		if list[i] != a {
			return false
		}
	}
	return true
}

// setCodexServer returns the file with TIDED's table holding the command and arguments given. A
// table that already says so is left as it is written; one that says something else is replaced
// where it sits; a file without one gets it at its end, after one blank line.
func setCodexServer(was []byte, bin string, args []string) ([]byte, bool, error) {
	before, own, present, servers, err := codexTree(was)
	if err != nil {
		return nil, false, err
	}
	if present && isCodexEntry(own, bin, args) {
		return was, false, nil
	}
	nl := newlineOf(was)
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = tomlString(a)
	}
	table := "[mcp_servers." + ServerName + "]" + nl + "command = " + tomlString(bin) + nl + "args = [" + strings.Join(quoted, ", ") + "]" + nl
	var out []byte
	if present {
		lines := linesOf(was)
		first, last, err := ownLines(lines)
		if err != nil {
			return nil, false, err
		}
		out = splice(was, lines[first].start, lines[last].end, []byte(table))
	} else {
		if servers {
			closed, err := serversBeforeTables(was)
			if err != nil {
				return nil, false, err
			}
			if closed {
				return nil, false, leftAlone("mcp_servers is written before the file's first table header, as an inline table or dotted keys, and the installer adds a table only to the other form")
			}
		}
		out = append([]byte{}, was...)
		if len(out) > 0 {
			if !bytes.HasSuffix(out, []byte("\n")) {
				out = append(out, nl...)
			}
			out = append(out, nl...)
		}
		out = append(out, table...)
	}
	// The result has to read back as the entry asked for, with every other value as it was.
	after, own, present, _, err := codexTree(out)
	if err != nil {
		return nil, false, leftAlone("the edit would not leave a file that parses as TOML")
	}
	if !present || !isCodexEntry(own, bin, args) {
		return nil, false, leftAlone("the edit would not leave the entry as written")
	}
	if !reflect.DeepEqual(after, before) {
		return nil, false, leftAlone("the edit would change another entry")
	}
	return out, true, nil
}

// deleteCodexServer returns the file without TIDED's table, and without the one blank line beside
// it that would otherwise be left doubled, trailing or leading, so a file that got the table and
// lost it again is the file it was.
func deleteCodexServer(was []byte) ([]byte, bool, error) {
	before, _, present, _, err := codexTree(was)
	if err != nil {
		return nil, false, err
	}
	if !present {
		return was, false, nil
	}
	lines := linesOf(was)
	first, last, err := ownLines(lines)
	if err != nil {
		return nil, false, err
	}
	blank := func(i int) bool { return i >= 0 && i < len(lines) && lines[i].text == "" }
	switch {
	case blank(first-1) && (last == len(lines)-1 || blank(last+1)):
		first--
	case first == 0 && blank(last+1):
		last++ // the table opened the file: the blank line after it would be left leading
	}
	out := splice(was, lines[first].start, lines[last].end, nil)
	after, _, present, _, err := codexTree(out)
	if err != nil {
		return nil, false, leftAlone("the edit would not leave a file that parses as TOML")
	}
	if present {
		return nil, false, leftAlone("the edit would leave part of the entry")
	}
	if !reflect.DeepEqual(after, before) {
		return nil, false, leftAlone("the edit would change another entry")
	}
	return out, true, nil
}
