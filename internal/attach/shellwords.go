package attach

import "strings"

// splitCommand reads a shell command line as one simple command: its words, with quotes and
// backslash escapes resolved the way a POSIX shell resolves them. simple is false when the line
// holds anything a shell would act on beyond that (a pipe, a list, a redirection, a substitution,
// a variable, a glob, a line break), a control character anywhere, quoted ones included, an
// unterminated quote, or a first word that assigns a variable (NAME=value), which makes the
// second word the program. Such a line is more than one program run with fixed arguments, and
// callers leave it alone.
func splitCommand(line string) (words []string, simple bool) {
	for i := 0; i < len(line); i++ {
		if c := line[i]; (c < 0x20 && c != '\t') || c == 0x7f {
			return nil, false
		}
	}
	var cur strings.Builder
	inWord := false
	flush := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch c {
		case ' ', '\t':
			flush()
		case '\'':
			j := strings.IndexByte(line[i+1:], '\'')
			if j < 0 {
				return nil, false
			}
			if strings.IndexByte(line[i+1:i+1+j], '\t') >= 0 {
				return nil, false
			}
			cur.WriteString(line[i+1 : i+1+j])
			inWord = true
			i += j + 1
		case '"':
			inWord = true
			closed := false
			for i++; i < len(line); i++ {
				d := line[i]
				if d == '"' {
					closed = true
					break
				}
				if d == '$' || d == '`' || d == '\t' {
					return nil, false
				}
				if d == '\\' && i+1 < len(line) && strings.IndexByte("\"\\$`", line[i+1]) >= 0 {
					i++
					d = line[i]
				}
				cur.WriteByte(d)
			}
			if !closed {
				return nil, false
			}
		case '\\':
			if i+1 >= len(line) || line[i+1] == '\n' {
				return nil, false
			}
			i++
			cur.WriteByte(line[i])
			inWord = true
		case '|', '&', ';', '<', '>', '(', ')', '$', '`', '\n', '\r', '*', '?', '[', '{', '~', '#', '!':
			return nil, false
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	flush()
	return words, len(words) > 0 && !assigns(words[0])
}

// assigns reports whether a word has the form of a shell variable assignment.
func assigns(word string) bool {
	name, _, found := strings.Cut(word, "=")
	if !found || name == "" || (name[0] >= '0' && name[0] <= '9') {
		return false
	}
	return strings.IndexFunc(name, func(r rune) bool {
		return !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	}) < 0
}

// shellQuote writes s as one word of a POSIX shell command line.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=@%+,", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// joinCommand writes words as a shell command line.
func joinCommand(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = shellQuote(w)
	}
	return strings.Join(quoted, " ")
}
