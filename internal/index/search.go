package index

import (
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

type Query struct {
	Text  string
	Case  bool // case-sensitive
	Regex bool
	Word  bool // whole word
	Code  bool // only inside fenced code blocks
}

type Match struct {
	Line   int      `json:"line"`   // 1-based
	Col    int      `json:"col"`    // UTF-16 offset of the first hit in the full line
	Text   string   `json:"text"`   // the line (trimmed to a window around the hits)
	Ranges [][2]int `json:"ranges"` // byte ranges within Text to highlight
}

type Result struct {
	Path    string  `json:"path"`
	Mtime   int64   `json:"mtime"`
	Count   int     `json:"count"` // total hits in the file
	Matches []Match `json:"matches"`
}

type Results struct {
	Files     []Result `json:"files"`
	Total     int      `json:"total"`
	Truncated bool     `json:"truncated"`
	Error     string   `json:"error,omitempty"`
}

const (
	maxFiles        = 500
	maxLinesPerFile = 30
	maxLinesTotal   = 1500
	snippetWidth    = 160
)

// parsed is a query broken into content terms and filters.
type parsed struct {
	terms []string
	raw   []string // terms as typed, with any quotes
	paths []string // lowercased
	langs []string // canonical (see canonLang)
	code  bool     // only look inside code blocks
}

// filter handles a path:, lang: or code: token, returning what's left of it
// to search for. ok is false if it isn't a filter.
func (p *parsed) filter(t string) (rest string, ok bool) {
	if v, found := strings.CutPrefix(t, "path:"); found && v != "" {
		p.paths = append(p.paths, strings.ToLower(v))
		return "", true
	}
	if v, found := strings.CutPrefix(t, "lang:"); found {
		p.code = true
		if v != "" {
			p.langs = append(p.langs, canonLang(strings.ToLower(v)))
		}
		return "", true
	}
	if v, found := strings.CutPrefix(t, "code:"); found {
		p.code = true
		return v, true
	}
	return "", false
}

// parse splits a query into terms (all must appear) and filters. Terms are
// space-separated; "quoted phrases" stay together. Quotes that are only part
// of a term, as in --format="a b", are searched for literally, so that
// commands can be pasted in as they are.
func parse(q string) parsed {
	var p parsed
	for _, t := range tokens(q) {
		if rest, ok := p.filter(t); ok {
			if rest == "" {
				continue
			}
			t = rest
		}
		term := t
		if t[0] == '"' {
			if end := closingQuote(t, 1); end == len(t)-1 {
				term = t[1:end]
			} else if end < 0 { // still being typed
				term = t[1:]
			}
		}
		if term != "" {
			p.terms = append(p.terms, term)
		}
		p.raw = append(p.raw, t)
	}
	for i := range p.paths {
		p.paths[i] = strings.ReplaceAll(p.paths[i], `"`, "")
	}
	for i := range p.langs {
		p.langs[i] = canonLang(strings.ReplaceAll(p.langs[i], `"`, ""))
	}
	return p
}

// tokens splits on spaces that aren't inside double quotes.
func tokens(q string) []string {
	var out []string
	start := 0
	flush := func(end int) {
		if end > start {
			out = append(out, q[start:end])
		}
		start = end + 1
	}
	for i := 0; i < len(q); i++ {
		switch q[i] {
		case ' ':
			flush(i)
		case '"':
			if end := closingQuote(q, i+1); end >= 0 {
				i = end
			} else if i == start || q[i-1] == ':' {
				i = len(q) // an unfinished phrase runs to the end
			}
		}
	}
	flush(len(q))
	return out
}

// closingQuote finds the quote ending a phrase whose text starts at from, or
// -1. An escaped \" only counts if there is no other, as in "C:\dir\".
func closingQuote(s string, from int) int {
	escaped := -1
	for i := from; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}
		if i == from || s[i-1] != '\\' {
			return i
		}
		if escaped < 0 {
			escaped = i
		}
	}
	return escaped
}

// langGroups are code block languages that lang: treats as the same.
var langGroups = [][]string{
	{"bash", "sh", "shell", "zsh", "fish", "ksh", "console", "shellsession", "shell-session", "sh-session", "terminal"},
	{"powershell", "pwsh", "ps", "ps1", "psm1"},
	{"bat", "batch", "cmd", "dos"},
	{"python", "py", "py3", "python3", "ipython"},
	{"javascript", "js"},
	{"typescript", "ts"},
	{"yaml", "yml"},
	{"dockerfile", "docker"},
	{"csharp", "cs", "c#"},
	{"cpp", "c++"},
	{"go", "golang"},
	{"rust", "rs"},
	{"kotlin", "kt"},
	{"ruby", "rb"},
	{"markdown", "md"},
}

func canonLang(l string) string {
	for _, g := range langGroups {
		if slices.Contains(g, l) {
			return g[0]
		}
	}
	return l
}

// codeSpans returns the byte ranges of a note's code blocks, limited to the
// given languages if there are any.
func codeSpans(content string, langs []string) [][2]int {
	var out [][2]int
	for _, b := range codeBlocks(content) {
		if len(langs) == 0 || slices.Contains(langs, canonLang(b.lang)) {
			out = append(out, [2]int{b.start, b.end})
		}
	}
	return out
}

func matchIn(re *regexp.Regexp, s string, spans [][2]int) bool {
	for _, sp := range spans {
		if re.MatchString(s[sp[0]:sp[1]]) {
			return true
		}
	}
	return false
}

func findIn(re *regexp.Regexp, s string, spans [][2]int) [][]int {
	var out [][]int
	for _, sp := range spans {
		for _, l := range re.FindAllStringIndex(s[sp[0]:sp[1]], -1) {
			out = append(out, []int{l[0] + sp[0], l[1] + sp[0]})
		}
	}
	return out
}

// wholeWord adds word boundaries to the pattern of a literal. An end that
// isn't a word character, like the dashes of --force, has none to match.
func wholeWord(pattern, literal string) string {
	word := func(c byte) bool {
		return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	if word(literal[0]) {
		pattern = `\b` + pattern
	}
	if word(literal[len(literal)-1]) {
		pattern += `\b`
	}
	return pattern
}

// phrasePattern matches the query's terms next to each other and in order,
// either as typed or without the quotes around phrases. Empty if there's
// only one.
func (p *parsed) phrasePattern(word bool) string {
	if len(p.raw) < 2 {
		return ""
	}
	join := func(terms []string) string {
		quoted := make([]string, len(terms))
		for i, t := range terms {
			quoted[i] = regexp.QuoteMeta(t)
		}
		pat := strings.Join(quoted, `[ \t]+`)
		if word {
			pat = wholeWord(pat, terms[0]+terms[len(terms)-1])
		}
		return pat
	}
	pat := join(p.raw)
	if len(p.terms) > 1 && !slices.Equal(p.raw, p.terms) {
		pat += "|" + join(p.terms)
	}
	return pat
}

func (ix *Index) Search(q Query) Results {
	var res Results
	var p parsed
	if q.Regex {
		// Allow filters before a regex, but keep the regex itself intact.
		rest := q.Text
		for {
			tok, after, _ := strings.Cut(rest, " ")
			if v, ok := strings.CutPrefix(rest, "code:"); ok {
				p.code = true
				rest = strings.TrimLeft(v, " ")
			} else if _, ok := p.filter(tok); ok {
				rest = strings.TrimLeft(after, " ")
			} else {
				break
			}
		}
		if rest != "" {
			p.terms = []string{rest}
		}
	} else {
		p = parse(q.Text)
	}
	terms, paths := p.terms, p.paths
	if len(terms) == 0 && len(paths) == 0 && !p.code {
		return res
	}
	p.code = p.code || q.Code

	// One regexp per term, plus a combined one for highlighting. (?m) makes
	// ^ and $ match at line boundaries, as people expect in a note search.
	flags := "(?m)"
	if !q.Case {
		flags = "(?mi)"
	}
	termRes := make([]*regexp.Regexp, len(terms))
	parts := make([]string, len(terms))
	for i, t := range terms {
		pat := t
		if !q.Regex {
			pat = regexp.QuoteMeta(t)
			if q.Word {
				pat = wholeWord(pat, t)
			}
		} else if q.Word {
			pat = `\b(?:` + pat + `)\b`
		}
		re, err := regexp.Compile(flags + pat)
		if err != nil {
			res.Error = strings.TrimPrefix(err.Error(), "error parsing regexp: ")
			return res
		}
		termRes[i] = re
		parts[i] = "(?:" + pat + ")"
	}
	var phrase *regexp.Regexp
	if pat := p.phrasePattern(q.Word); pat != "" {
		phrase = regexp.MustCompile(flags + pat)
		// First, so that it's highlighted (and counted) as one hit.
		parts = append([]string{"(?:" + pat + ")"}, parts...)
	}
	var all *regexp.Regexp
	if len(terms) > 0 {
		all = regexp.MustCompile(flags + strings.Join(parts, "|"))
	}
	lowerTerms := make([]string, len(terms))
	for i, t := range terms {
		lowerTerms[i] = strings.ToLower(t)
	}

	type cand struct {
		Result
		name    bool    // every term matches the file path
		phrase  bool    // the terms appear together, in order
		locs    [][]int // hit offsets in the content
		phrases [][]int // offsets of the whole phrase
		e       *entry
	}
	var cands []cand

	ix.mu.RLock()
	defer ix.mu.RUnlock()

	for path, e := range ix.files {
		lp := strings.ToLower(path)
		ok := true
		for _, pf := range paths {
			if !strings.Contains(lp, pf) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		c := cand{Result: Result{Path: path, Mtime: e.mtime}, e: e}
		if len(terms) == 0 {
			if p.code && len(codeSpans(e.content, p.langs)) == 0 {
				continue
			}
			cands = append(cands, c)
			continue
		}
		spans := [][2]int{{0, len(e.content)}}
		if p.code {
			// Skip parsing notes that can't match anyway.
			if !q.Regex && slices.ContainsFunc(lowerTerms, func(t string) bool {
				return !strings.Contains(e.lower, t) && !strings.Contains(lp, t)
			}) {
				continue
			}
			if spans = codeSpans(e.content, p.langs); len(spans) == 0 {
				continue
			}
		}
		stem := strings.TrimSuffix(path, filepath.Ext(path))
		// Every term must appear in the content or the path.
		c.name = true
		for i, t := range terms {
			var inBody, inName bool
			if !q.Regex && !q.Word && !p.code {
				// Plain substring: no regexp needed.
				if q.Case {
					inBody, inName = strings.Contains(e.content, t), strings.Contains(stem, t)
				} else {
					inBody, inName = strings.Contains(e.lower, lowerTerms[i]), strings.Contains(strings.ToLower(stem), lowerTerms[i])
				}
			} else {
				if !q.Regex && !q.Case && !strings.Contains(e.lower, lowerTerms[i]) {
					inBody = false // cheap reject before the regexp
				} else {
					inBody = matchIn(termRes[i], e.content, spans)
				}
				inName = termRes[i].MatchString(stem)
			}
			if !inName {
				c.name = false
			}
			if !inBody && !inName {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		c.locs = findIn(all, e.content, spans)
		if p.code && len(c.locs) == 0 {
			continue // only the name matched
		}
		if phrase != nil {
			c.phrases = findIn(phrase, e.content, spans)
			c.phrase = len(c.phrases) > 0 || phrase.MatchString(stem)
		}
		c.Count = len(c.locs)
		res.Total += c.Count
		cands = append(cands, c)
	}

	// Exact phrases first, then name matches, then most hits, then most recently modified.
	sort.Slice(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.phrase != b.phrase {
			return a.phrase
		}
		if a.name != b.name {
			return a.name
		}
		if len(a.phrases) != len(b.phrases) {
			return len(a.phrases) > len(b.phrases)
		}
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Mtime != b.Mtime {
			return a.Mtime > b.Mtime
		}
		return a.Path < b.Path
	})
	if len(cands) > maxFiles {
		cands = cands[:maxFiles]
		res.Truncated = true
	}

	// Build snippets in result order, within an overall budget so a query
	// like "e" doesn't produce megabytes of JSON.
	budget := maxLinesTotal
	res.Files = make([]Result, len(cands))
	for i, c := range cands {
		if budget > 0 && len(c.locs) > 0 {
			// Lines with the whole phrase come first.
			limit := min(maxLinesPerFile, budget)
			exact, rest := splitByLine(c.e.content, c.locs, c.phrases)
			c.Matches = lineSnippets(c.e.content, exact, limit)
			c.Matches = append(c.Matches, lineSnippets(c.e.content, rest, limit-len(c.Matches))...)
			budget -= len(c.Matches)
		}
		res.Files[i] = c.Result
	}
	return res
}

// splitByLine separates the hits on lines where a phrase starts from the
// others. Both lists are in order.
func splitByLine(content string, locs, phrases [][]int) (on, off [][]int) {
	if len(phrases) == 0 {
		return nil, locs
	}
	lineStart := func(at int) int { return strings.LastIndexByte(content[:at], '\n') + 1 }
	lines := map[int]bool{}
	for _, l := range phrases {
		lines[lineStart(l[0])] = true
	}
	for _, l := range locs {
		if lines[lineStart(l[0])] {
			on = append(on, l)
		} else {
			off = append(off, l)
		}
	}
	return
}

// lineSnippets groups hit offsets by line and returns up to limit lines.
func lineSnippets(content string, locs [][]int, limit int) []Match {
	var out []Match
	lineNo, lineStart := 1, 0
	for i := 0; i < len(locs) && len(out) < limit; {
		at := locs[i][0]
		lineNo += strings.Count(content[lineStart:at], "\n")
		if nl := strings.LastIndexByte(content[:at], '\n'); nl >= 0 {
			lineStart = nl + 1
		} else {
			lineStart = 0
		}
		lineEnd := len(content)
		if nl := strings.IndexByte(content[at:], '\n'); nl >= 0 {
			lineEnd = at + nl
		}
		// Collect every hit that starts on this line, clamped to it.
		var onLine [][]int
		for ; i < len(locs) && locs[i][0] <= lineEnd; i++ {
			l := []int{locs[i][0] - lineStart, min(locs[i][1], lineEnd) - lineStart}
			if l[1] > l[0] || len(onLine) == 0 {
				onLine = append(onLine, l)
			}
		}
		line := strings.TrimRight(content[lineStart:lineEnd], "\r")
		for _, l := range onLine {
			l[1] = min(l[1], len(line))
			l[0] = min(l[0], l[1])
		}
		out = append(out, snippet(lineNo, line, onLine))
	}
	return out
}

// snippet trims long lines to a window around the first hit.
func snippet(lineNo int, line string, locs [][]int) Match {
	start, end := 0, len(line)
	if len(line) > snippetWidth {
		start = max(0, locs[0][0]-snippetWidth/3)
		end = min(len(line), start+snippetWidth)
		for start > 0 && !utf8.RuneStart(line[start]) {
			start--
		}
		for end < len(line) && !utf8.RuneStart(line[end]) {
			end++
		}
	}
	m := Match{Line: lineNo, Text: line[start:end], Ranges: [][2]int{}}
	for _, l := range locs {
		if l[0] >= start && l[1] <= end && l[1] <= len(line) {
			m.Ranges = append(m.Ranges, [2]int{l[0] - start, l[1] - start})
		}
	}
	if start > 0 {
		m.Text = "…" + m.Text
		for i := range m.Ranges {
			m.Ranges[i][0] += len("…")
			m.Ranges[i][1] += len("…")
		}
	}
	if end < len(line) {
		m.Text += "…"
	}
	// JS strings index by UTF-16 code unit, not byte.
	for i, r := range m.Ranges {
		m.Ranges[i] = [2]int{utf16Len(m.Text[:r[0]]), utf16Len(m.Text[:r[1]])}
	}
	m.Col = utf16Len(line[:locs[0][0]])
	return m
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}
