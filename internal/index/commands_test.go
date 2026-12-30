package index

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseCommands(t *testing.T) {
	cases := []struct {
		name, in string
		want     []Command
	}{
		{"prose and inline code are ignored", "docker ps -a\n`docker ps -a`", nil},
		{"one per line, skipping comments and trivia",
			"```bash\n# list\ndocker ps -a\n\nls\nif true; then\nfi\n```",
			[]Command{{"docker ps -a", 3}, {"if true; then", 6}}},
		{"spacing and trailing comments", "```\ndocker   ps  -a   # all\necho \"a  # b\"  c#d\n```",
			[]Command{{"docker ps -a", 2}, {`echo "a  # b" c#d`, 3}}},
		{"CRLF", "```sh\r\ngit log\r\n```\r\ntext here", []Command{{"git log", 2}}},
		{"continuations", "```sh\ndocker run \\\n  -it \\\n  alpine sh\ncat f |\n  sort\n```",
			[]Command{{"docker run -it alpine sh", 2}, {"cat f | sort", 5}}},
		{"powershell", "```powershell\ncd C:\\my\\\nGet-Item `\n  -Path x\n```",
			[]Command{{`cd C:\my\`, 2}, {"Get-Item -Path x", 3}}},
		{"session output is skipped",
			"```console\n$ git status\nOn branch main\nme@box:~/x$ git pull\n[me@box ~]# yum update\nPS C:\\Users> Get-Date -Format o\n$ \n```",
			[]Command{{"git status", 2}, {"git pull", 4}, {"yum update", 5}, {"Get-Date -Format o", 6}}},
		{"variables aren't prompts", "```sh\n$HOME/bin/x --go\necho $x\n```",
			[]Command{{"$HOME/bin/x --go", 2}, {"echo $x", 3}}},
		{"heredoc stays with its command", "```sh\ncat <<'EOF' > f\nsome text\nEOF\ngrep x <<< \"a b\"\n```",
			[]Command{{"cat <<'EOF' > f\nsome text\nEOF", 2}, {`grep x <<< "a b"`, 5}}},
		{"other languages are whole blocks", "```sql\n\nSELECT a\n  FROM b;\n```",
			[]Command{{"SELECT a\n  FROM b;", 3}}},
		{"info string variants", "```{.bash title=x}\ngit log\n```\n~~~ Bash\ngit pull\n~~~",
			[]Command{{"git log", 2}, {"git pull", 5}}},
		{"longer fence holds shorter one", "````sh\necho a\n```\necho b\n````",
			[]Command{{"echo a", 2}, {"echo b", 4}}},
		{"list items and callouts",
			"1. step\n   ```sql\n   SELECT 1\n     FROM x\n   ```\n> [!tip]\n> ```sh\n> git log\n> ```\ngit pull",
			[]Command{{"SELECT 1\n  FROM x", 3}, {"git log", 8}}},
		{"quote ending closes the block", "> ```sh\n> git log\n```sh\ngit pull\n```",
			[]Command{{"git log", 2}, {"git pull", 4}}},
		{"unclosed", "```sh\ngit log", []Command{{"git log", 2}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ParseCommands(c.in); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

func TestDuplicateCommands(t *testing.T) {
	block := func(s ...string) string { return "```bash\n" + strings.Join(s, "\n") + "\n```\n" }
	ix := testIndex(t, map[string]string{
		"a.md":     block("docker ps -a", "git log", "only here", "only here"),
		"b.md":     "# B\n" + block("$ docker  ps -a", "$ docker ps -a"),
		"c/d.md":   block("docker ps \\", "  -a", "git log"),
		"prose.md": "git log",
	})
	want := []Duplicate{
		{"docker ps -a", 3, []CommandUse{{"a.md", 2}, {"b.md", 3}, {"b.md", 4}, {"c/d.md", 2}}},
		{"git log", 2, []CommandUse{{"a.md", 3}, {"c/d.md", 4}}},
	}
	if got := ix.DuplicateCommands(); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}
