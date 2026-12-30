package index

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"mdv/internal/vault"
)

func testIndex(t *testing.T, files map[string]string) *Index {
	t.Helper()
	dir := t.TempDir()
	for p, c := range files {
		abs := filepath.Join(dir, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(abs), 0o755)
		if err := os.WriteFile(abs, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	v, err := vault.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return New(v)
}

func paths(r Results) []string {
	var out []string
	for _, f := range r.Files {
		out = append(out, f.Path)
	}
	sort.Strings(out)
	return out
}

func TestSearch(t *testing.T) {
	ix := testIndex(t, map[string]string{
		"a.md":           "Meeting with Bob\nabout the budget",
		"work/b.md":      "meeting notes\nnothing else",
		"work/c.md":      "Bob's birthday",
		"personal/d.md":  "the cat sat on the mat\ncatalogue",
		".obsidian/x.md": "meeting",
		"notes.txt":      "meeting",
		"unicode/e.md":   "😀 café meeting",
	})

	cases := []struct {
		name string
		q    Query
		want []string
	}{
		{"single term, case-insensitive", Query{Text: "meeting"}, []string{"a.md", "unicode/e.md", "work/b.md"}},
		{"all terms must appear", Query{Text: "meeting bob"}, []string{"a.md"}},
		{"case-sensitive", Query{Text: "Meeting", Case: true}, []string{"a.md"}},
		{"quoted phrase", Query{Text: `"with bob"`}, []string{"a.md"}},
		{"path filter", Query{Text: "path:work bob"}, []string{"work/c.md"}},
		{"path filter only", Query{Text: "path:personal"}, []string{"personal/d.md"}},
		{"whole word", Query{Text: "cat", Word: true}, []string{"personal/d.md"}},
		{"regex", Query{Text: `b.dget`, Regex: true}, []string{"a.md"}},
		{"regex with path", Query{Text: `path:work ^meet`, Regex: true}, []string{"work/b.md"}},
		{"no match", Query{Text: "zebra"}, nil},
		{"empty", Query{Text: "  "}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := paths(ix.Search(c.q))
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestSearchBadRegex(t *testing.T) {
	ix := testIndex(t, map[string]string{"a.md": "x"})
	if r := ix.Search(Query{Text: "(", Regex: true}); r.Error == "" {
		t.Error("expected error for invalid regex")
	}
}

func TestSearchMatchDetails(t *testing.T) {
	ix := testIndex(t, map[string]string{"e.md": "intro\n😀 café cat and cat"})
	r := ix.Search(Query{Text: "cat"})
	if len(r.Files) != 1 || r.Files[0].Count != 2 {
		t.Fatalf("unexpected result %+v", r)
	}
	m := r.Files[0].Matches[0]
	if m.Line != 2 {
		t.Errorf("line = %d, want 2", m.Line)
	}
	// "😀 café " is 2 + 1 + 4 + 1 = 8 UTF-16 code units.
	if m.Col != 8 || m.Ranges[0] != [2]int{8, 11} || m.Ranges[1] != [2]int{16, 19} {
		t.Errorf("col=%d ranges=%v", m.Col, m.Ranges)
	}
}

func TestRefresh(t *testing.T) {
	ix := testIndex(t, map[string]string{"a.md": "old"})
	os.WriteFile(filepath.Join(ix.v.Root, "a.md"), []byte("brand new"), 0o644)
	// Force a different mtime so load() doesn't treat it as unchanged.
	future := filepath.Join(ix.v.Root, "a.md")
	os.Chtimes(future, nowPlus(), nowPlus())
	ix.Refresh("a.md")
	if got := paths(ix.Search(Query{Text: "brand"})); len(got) != 1 {
		t.Errorf("refresh not picked up: %v", got)
	}
	os.Remove(future)
	ix.Refresh("a.md")
	if got := ix.Paths(); len(got) != 0 {
		t.Errorf("removed file still indexed: %v", got)
	}
}

func nowPlus() time.Time { return time.Now().Add(time.Hour) }

func TestSearchNamesAndRanking(t *testing.T) {
	ix := testIndex(t, map[string]string{
		"Kitchen reno/plan.md": "tiles and paint",
		"other.md":             "kitchen kitchen kitchen",
		"kitchen.md":           "nothing here",
	})
	r := ix.Search(Query{Text: "kitchen"})
	got := []string{}
	for _, f := range r.Files {
		got = append(got, f.Path)
	}
	// Both name matches come before the content-only match.
	if len(got) != 3 || got[2] != "other.md" {
		t.Errorf("ranking = %v", got)
	}
	if got := paths(ix.Search(Query{Text: "kitchen tiles"})); !reflect.DeepEqual(got, []string{"Kitchen reno/plan.md"}) {
		t.Errorf("folder + content terms: %v", got)
	}
}

func TestSearchLineNumbers(t *testing.T) {
	ix := testIndex(t, map[string]string{"a.md": "x\r\nfoo foo\r\ny\r\nz foo"})
	f := ix.Search(Query{Text: "foo"}).Files[0]
	if f.Count != 3 || len(f.Matches) != 2 {
		t.Fatalf("count=%d lines=%d", f.Count, len(f.Matches))
	}
	if f.Matches[0].Line != 2 || len(f.Matches[0].Ranges) != 2 || f.Matches[0].Text != "foo foo" {
		t.Errorf("first match %+v", f.Matches[0])
	}
	if f.Matches[1].Line != 4 || f.Matches[1].Col != 2 {
		t.Errorf("second match %+v", f.Matches[1])
	}
}

func TestSearchBudget(t *testing.T) {
	files := map[string]string{}
	body := strings.Repeat("e\n", 100)
	for i := 0; i < 200; i++ {
		files[fmt.Sprintf("n%03d.md", i)] = body
	}
	ix := testIndex(t, files)
	r := ix.Search(Query{Text: "e"})
	lines := 0
	for _, f := range r.Files {
		lines += len(f.Matches)
	}
	if lines > maxLinesTotal || r.Total != 200*100 {
		t.Errorf("lines=%d total=%d", lines, r.Total)
	}
}

func order(r Results) []string {
	var out []string
	for _, f := range r.Files {
		out = append(out, f.Path)
	}
	return out
}

func TestParseQuery(t *testing.T) {
	cases := []struct {
		q    string
		want []string
	}{
		{`a "b c" d`, []string{"a", "b c", "d"}},
		{`"still typ`, []string{"still typ"}},
		{`--format="a b" x`, []string{`--format="a b"`, "x"}},
		{`curl -d "{\"a\": 1}" u`, []string{"curl", "-d", `{\"a\": 1}`, "u"}},
		{`"C:\my dir\" x`, []string{`C:\my dir\`, "x"}},
		{`19" rack`, []string{`19"`, "rack"}},
		{`grep "" f`, []string{"grep", "f"}},
		{`"path:x" "code:y"`, []string{"path:x", "code:y"}},
		{`code:A="b c" code:"d e"`, []string{`A="b c"`, "d e"}},
		{`code:git path:"a b" lang:sh push`, []string{"git", "push"}},
	}
	for _, c := range cases {
		if got := parse(c.q).terms; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.q, got, c.want)
		}
	}
	p := parse(`code:git path:"A b" lang:sh`)
	if !p.code || !reflect.DeepEqual(p.paths, []string{"a b"}) || !reflect.DeepEqual(p.langs, []string{"bash"}) {
		t.Errorf("filters = %+v", p)
	}
}

func TestSearchWholeWordFlags(t *testing.T) {
	ix := testIndex(t, map[string]string{
		"a.md": "git push --force", "b.md": "use --forceful", "c.md": "$HOME/bin", "d.md": "un café noir",
	})
	for q, want := range map[string][]string{
		"--force": {"a.md"}, "$HOME": {"c.md"}, "push --force": {"a.md"}, "café": {"d.md"}, "orce": nil,
	} {
		if got := paths(ix.Search(Query{Text: q, Word: true})); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", q, got, want)
		}
	}
}

func TestSearchPhraseFirst(t *testing.T) {
	ix := testIndex(t, map[string]string{
		"scattered.md": "push git\npush\ngit git git push push",
		"git/push.md":  "names only",
		"exact.md":     "git\npush\nthen Git  push origin",
	})
	r := ix.Search(Query{Text: "git push"})
	// "git git git push push" contains the phrase too, once.
	if got := order(r); got[2] != "git/push.md" {
		t.Errorf("order = %v", got)
	}
	for _, f := range r.Files {
		if f.Path != "exact.md" {
			continue
		}
		// The phrase's line leads and is one highlight.
		if m := f.Matches[0]; f.Count != 3 || m.Line != 3 || !reflect.DeepEqual(m.Ranges, [][2]int{{5, 14}}) {
			t.Errorf("exact.md = %+v", f)
		}
		if len(f.Matches) != 3 || f.Matches[1].Line != 1 || f.Matches[2].Line != 2 {
			t.Errorf("other lines = %+v", f.Matches)
		}
	}

	ix = testIndex(t, map[string]string{
		"many.md":     "foo bar foo bar foo bar\ngrep grep",
		"unquoted.md": "grep foo bar",
		"quoted.md":   `grep "foo bar" x`,
	})
	if got := order(ix.Search(Query{Text: `grep "foo bar" x`})); !reflect.DeepEqual(got, []string{"quoted.md"}) {
		t.Errorf("pasted command: %v", got)
	}
	if got := order(ix.Search(Query{Text: `grep "foo bar"`})); len(got) != 3 || got[2] != "many.md" {
		t.Errorf("quoted phrase: %v", got)
	}
}

func TestSearchCode(t *testing.T) {
	ix := testIndex(t, map[string]string{
		"prose.md":  "docker prune\n```sh\nls\n```",
		"docker.md": "x\r\n```bash\r\nsystem prune\r\n```\r\nprune",
		"py.md":     "```py\nprune = 1\n```\n",
		"none.md":   "docker prune",
	})
	cases := []struct {
		name string
		q    Query
		want []string
	}{
		{"toggle", Query{Text: "prune", Code: true}, []string{"docker.md", "py.md"}},
		{"code:", Query{Text: "code: prune"}, []string{"docker.md", "py.md"}},
		{"code:term", Query{Text: "code:prune"}, []string{"docker.md", "py.md"}},
		{"lang alias", Query{Text: "lang:sh prune"}, []string{"docker.md"}},
		{"lang only", Query{Text: "lang:python"}, []string{"py.md"}},
		{"code only", Query{Text: "code:"}, []string{"docker.md", "prose.md", "py.md"}},
		{"path terms still count", Query{Text: "docker prune", Code: true}, []string{"docker.md"}},
		{"name alone isn't enough", Query{Text: "docker", Code: true}, nil},
		{"word", Query{Text: "prune", Code: true, Word: true}, []string{"docker.md", "py.md"}},
		{"regex", Query{Text: "lang:bash code:^sys.*e$|zzz", Regex: true}, nil},
		{"regex anchors", Query{Text: "lang:py ^prune", Regex: true}, []string{"py.md"}},
		{"toggle with empty query", Query{Text: " ", Code: true}, nil},
	}
	for _, c := range cases {
		if got := paths(ix.Search(c.q)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	f := ix.Search(Query{Text: "code:prune path:docker"}).Files[0]
	if f.Count != 1 || f.Matches[0].Line != 3 || f.Matches[0].Text != "system prune" {
		t.Errorf("match = %+v", f)
	}
}
