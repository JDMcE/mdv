package index

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Command is one command found in a note's fenced code blocks.
type Command struct {
	Text string // normalised, so the same command compares equal
	Line int    // 1-based line it starts on
}

// Duplicate is a command that appears in more than one note.
type Duplicate struct {
	Text  string       `json:"text"`
	Notes int          `json:"notes"` // number of different notes
	Uses  []CommandUse `json:"uses"`
}

type CommandUse struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// DuplicateCommands lists commands that appear in code blocks of at least two
// different notes, most widespread first.
func (ix *Index) DuplicateCommands() []Duplicate {
	// Contents are immutable, so parse outside the lock.
	ix.mu.RLock()
	contents := make(map[string]string, len(ix.files))
	for p, e := range ix.files {
		contents[p] = e.content
	}
	ix.mu.RUnlock()

	groups := map[string]*Duplicate{}
	for p, content := range contents {
		inNote := map[string]bool{}
		for _, c := range ParseCommands(content) {
			d := groups[c.Text]
			if d == nil {
				d = &Duplicate{Text: c.Text}
				groups[c.Text] = d
			}
			if !inNote[c.Text] {
				inNote[c.Text] = true
				d.Notes++
			}
			d.Uses = append(d.Uses, CommandUse{Path: p, Line: c.Line})
		}
	}

	out := []Duplicate{}
	for _, d := range groups {
		if d.Notes < 2 {
			continue
		}
		sort.Slice(d.Uses, func(i, j int) bool {
			a, b := d.Uses[i], d.Uses[j]
			if a.Path != b.Path {
				return a.Path < b.Path
			}
			return a.Line < b.Line
		})
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Notes != out[j].Notes {
			return out[i].Notes > out[j].Notes
		}
		return out[i].Text < out[j].Text
	})
	return out
}

// Shell-like languages, whose blocks hold one command per line. Blocks with
// no language count too, as commands are often pasted without one. In any
// other language a line means little by itself, so the block is one unit.
var shellLangs = map[string]bool{
	"": true, "bash": true, "sh": true, "shell": true, "zsh": true, "fish": true, "ksh": true,
	"console": true, "shellsession": true, "shell-session": true, "sh-session": true, "terminal": true,
	"powershell": true, "pwsh": true, "ps": true, "ps1": true, "psm1": true,
	"bat": true, "batch": true, "cmd": true, "dos": true,
}

// windowsLangs use \ as a path separator rather than to continue a line.
var windowsLangs = map[string]bool{
	"powershell": true, "pwsh": true, "ps": true, "ps1": true, "psm1": true,
	"bat": true, "batch": true, "cmd": true, "dos": true,
}

var (
	// An opening fence, optionally inside a blockquote/callout or list item.
	fenceRe = regexp.MustCompile("^((?:[ \t]*>)*)([ \t]*(?:(?:[-*+]|\\d+[.)])[ \t]+)*)(`{3,}|~{3,})(.*)$")
	// $ cmd, % cmd, user@host:~$ cmd, [user@host ~]# cmd, PS C:\> cmd, C:\> cmd.
	// A bare "# " is left out: it's far more often a comment.
	promptRe  = regexp.MustCompile(`^(?:[$%]|[\w.-]+@[\w.-]+(?::[^\s$#%]*)?\s?[$#%]|\[[^\]\s]+@[^\]]+\][$#%]|PS(?: [^>]*)?>|[A-Za-z]:\\[^>|]*>)\s+`)
	heredocRe = regexp.MustCompile(`(?:^|[^<])<<-?\s*(?:'([^']+)'|"([^"]+)"|\\?([A-Za-z_]\w*))`)
)

// codeBlock is a fenced code block.
type codeBlock struct {
	lang       string   // lowercased first word of the info string
	body       []string // lines, without any blockquote or list indentation
	line       int      // 1-based line the body starts on
	start, end int      // byte offsets of the body in the note
}

// codeBlocks finds the non-empty fenced code blocks in a note.
func codeBlocks(s string) []codeBlock {
	if !strings.Contains(s, "```") && !strings.Contains(s, "~~~") {
		return nil
	}
	lines := strings.Split(s, "\n")
	offs := make([]int, len(lines)+1) // where each line starts
	for i, l := range lines {
		offs[i+1] = offs[i] + len(l) + 1
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	var out []codeBlock
	for i := 0; i < len(lines); i++ {
		if !strings.Contains(lines[i], "```") && !strings.Contains(lines[i], "~~~") {
			continue // cheap reject before the regexp
		}
		m := fenceRe.FindStringSubmatch(lines[i])
		if m == nil || (m[3][0] == '`' && strings.Contains(m[4], "`")) {
			continue
		}
		quotes, indent, fence := strings.Count(m[1], ">"), len(m[2]), m[3]
		first := i + 1
		var body []string
		for i++; i < len(lines); i++ {
			l, ok := unquote(lines[i], quotes)
			if !ok { // the blockquote ended, and the block with it
				i--
				break
			}
			t := strings.TrimSpace(l)
			if len(t) >= len(fence) && strings.Trim(t, fence[:1]) == "" {
				break
			}
			body = append(body, dedent(l, indent))
		}
		if len(body) == 0 {
			continue
		}
		lang := ""
		if f := strings.FieldsFunc(m[4], func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("{},", r) }); len(f) > 0 {
			lang = strings.ToLower(strings.TrimPrefix(f[0], "."))
		}
		out = append(out, codeBlock{
			lang: lang, body: body, line: first + 1,
			start: offs[first], end: offs[first+len(body)] - 1,
		})
	}
	return out
}

// ParseCommands extracts the commands in a note's fenced code blocks.
func ParseCommands(s string) []Command {
	var out []Command
	for _, b := range codeBlocks(s) {
		if shellLangs[b.lang] {
			out = append(out, shellCommands(b.body, b.line, b.lang)...)
		} else if c, ok := wholeBlock(b.body, b.line); ok {
			out = append(out, c)
		}
	}
	return out
}

// unquote removes n blockquote markers, or reports false if there are fewer.
func unquote(l string, n int) (string, bool) {
	for range n {
		t := strings.TrimLeft(l, " \t")
		if !strings.HasPrefix(t, ">") {
			return "", false
		}
		l = t[1:]
	}
	return l, true
}

// dedent removes up to n characters of leading whitespace.
func dedent(l string, n int) string {
	for n > 0 && l != "" && (l[0] == ' ' || l[0] == '\t') {
		l = l[1:]
		n--
	}
	return l
}

func wholeBlock(body []string, line int) (Command, bool) {
	for len(body) > 0 && strings.TrimSpace(body[0]) == "" {
		body = body[1:]
		line++
	}
	trimmed := make([]string, len(body))
	for i, l := range body {
		trimmed[i] = strings.TrimRight(l, " \t")
	}
	text := strings.TrimSpace(strings.Join(trimmed, "\n"))
	return Command{Text: text, Line: line}, significant(text)
}

func shellCommands(body []string, firstLine int, lang string) []Command {
	// If any line has a prompt it's a session: the rest is output.
	session := false
	for _, l := range body {
		if promptRe.MatchString(strings.TrimSpace(l)) {
			session = true
			break
		}
	}
	var out []Command
	for i := 0; i < len(body); i++ {
		l := strings.TrimSpace(body[i])
		start := i
		if session {
			p := promptRe.FindString(l + " ")
			if p == "" {
				continue
			}
			l = strings.TrimSpace((l + " ")[len(p):])
		}
		if l == "" || isComment(l) {
			continue
		}
		// Join lines that continue onto the next.
		text := normalize(l)
		for i+1 < len(body) {
			head, more := continued(text, lang)
			if !more {
				break
			}
			i++
			next := strings.TrimSpace(body[i])
			if session {
				next = strings.TrimPrefix(next, "> ")
			}
			text = strings.TrimSpace(head + " " + normalize(next))
		}
		// A here-document is part of its command.
		if m := heredocRe.FindStringSubmatch(text); m != nil {
			end := m[1] + m[2] + m[3]
			for j := i + 1; j < len(body); j++ {
				if strings.TrimSpace(body[j]) == end {
					for _, b := range body[i+1 : j+1] {
						text += "\n" + strings.TrimRight(b, " \t")
					}
					i = j
					break
				}
			}
		}
		if significant(text) {
			out = append(out, Command{Text: text, Line: firstLine + start})
		}
	}
	return out
}

func isComment(l string) bool {
	return l[0] == '#' || strings.HasPrefix(l, "::") ||
		(len(l) >= 4 && strings.EqualFold(l[:4], "rem "))
}

// continued reports whether a command carries on to the next line, returning
// it without the continuation character.
func continued(l, lang string) (string, bool) {
	switch {
	case strings.HasSuffix(l, `\`) && !windowsLangs[lang],
		strings.HasSuffix(l, " `"), strings.HasSuffix(l, " ^"):
		return strings.TrimSpace(l[:len(l)-1]), true
	case strings.HasSuffix(l, "|"), strings.HasSuffix(l, "&&"):
		return l, true
	}
	return l, false
}

// normalize collapses runs of whitespace and drops a trailing # comment,
// leaving quoted text alone.
func normalize(l string) string {
	var b strings.Builder
	var quote rune
	escaped, space := false, false
	for _, r := range l {
		if quote == 0 && !escaped && unicode.IsSpace(r) {
			space = true
			continue
		}
		if space {
			if r == '#' {
				break
			}
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
		switch {
		case escaped:
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '"' || r == '\'':
			quote = r
		}
	}
	return b.String()
}

// significant rejects text too slight to be worth reporting, such as "ls",
// "fi" or "} else {": it needs at least two words.
func significant(text string) bool {
	n := 0
	for _, f := range strings.Fields(text) {
		if strings.IndexFunc(f, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0 {
			if n++; n == 2 {
				return true
			}
		}
	}
	return false
}
