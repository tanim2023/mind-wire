package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The test program stands in for mindwire itself when the agent's shell calls `mw`: see mwInstall.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "tool" {
		os.Exit(mwMain(os.Args[2:], os.Stdin, os.Stdout))
	}
	os.Exit(m.Run())
}

// mw runs one command in the current folder and returns what it printed and whether it succeeded.
func mw(stdin string, args ...string) (string, bool) {
	var out bytes.Buffer
	code := mwMain(args, strings.NewReader(stdin), &out)
	return out.String(), code == 0
}

func block(old, repl string) string {
	return "<<<<<<< SEARCH\n" + old + "\n=======\n" + repl + "\n>>>>>>> REPLACE\n"
}

func fileText(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const sample = "package demo\n\nfunc add(a, b int) int {\n\treturn a + b\n}\n\nfunc sub(a, b int) int {\n\treturn a - b\n}\n"

func TestMwWriteAndRead(t *testing.T) {
	t.Chdir(t.TempDir())
	if out, ok := mw(sample, "write", "src/demo.go"); !ok || !strings.Contains(out, "wrote src/demo.go: 9 lines") {
		t.Fatalf("write: %s", out)
	}
	if out, ok := mw("other", "write", "src/demo.go"); ok || !strings.Contains(out, "exists already") || fileText(t, "src/demo.go") != sample {
		t.Fatalf("a file that exists must not be overwritten without --replace: %s", out)
	}
	if out, ok := mw("", "write", "--replace", "src/demo.go"); ok || fileText(t, "src/demo.go") != sample {
		t.Fatalf("empty input must not empty a file: %s", out)
	}
	if out, ok := mw("x\n", "write", "--replace", "src/demo.go"); !ok || !strings.Contains(out, "replacing 9 lines") {
		t.Fatalf("write --replace: %s", out)
	}
	mw(sample, "write", "--replace", "src/demo.go")

	out, ok := mw("", "read", "src/demo.go")
	if !ok || !strings.Contains(out, "(lines 1-9 of 9)") || !strings.Contains(out, "     4\t\treturn a + b\n") {
		t.Fatalf("read: %s", out)
	}
	if out, _ := mw("", "read", "src/demo.go", "7", "8"); !strings.Contains(out, "(lines 7-8 of 9)") || strings.Contains(out, "add") || !strings.Contains(out, "     8\t\treturn a - b") {
		t.Fatalf("read a range: %s", out)
	}
	if out, _ := mw("", "read", "src/demo.go", "3-4"); !strings.Contains(out, "(lines 3-4 of 9)") {
		t.Fatalf("read FROM-TO: %s", out)
	}
	if out, ok := mw("", "read", "src/nothing.go"); ok || !strings.Contains(out, "does not exist") {
		t.Fatalf("read a missing file: %s", out)
	}
	if out, ok := mw("", "read", "src/demo.go", "50"); ok || !strings.Contains(out, "only 9 lines") {
		t.Fatalf("read past the end: %s", out)
	}

	// a long file comes a page at a time, and says how to go on
	os.WriteFile("long.txt", []byte(strings.Repeat("line\n", 700)), 0o644)
	if out, _ := mw("", "read", "long.txt"); !strings.Contains(out, "(lines 1-300 of 700)") || !strings.Contains(out, "Next: mw read long.txt 301 600") {
		t.Fatalf("read a long file: %s", out[len(out)-200:])
	}
	os.WriteFile("pic.bin", []byte{1, 2, 0, 3}, 0o644)
	if out, ok := mw("", "read", "pic.bin"); ok || !strings.Contains(out, "binary") {
		t.Fatalf("read a binary file: %s", out)
	}
}

func TestMwEdit(t *testing.T) {
	t.Chdir(t.TempDir())
	reset := func() { os.WriteFile("demo.go", []byte(sample), 0o644) }
	reset()

	out, ok := mw(block("\treturn a + b", "\treturn b + a // swapped"), "edit", "demo.go")
	if !ok || !strings.Contains(fileText(t, "demo.go"), "return b + a // swapped") || !strings.Contains(out, "1 place changed") || !strings.Contains(out, "     4\t\treturn b + a // swapped") {
		t.Fatalf("a simple edit: %s", out)
	}

	// two blocks in one call; if one does not fit, nothing is written
	reset()
	out, ok = mw(block("func add(", "func plus(")+block("func nothing(", "func x("), "edit", "demo.go")
	if ok || fileText(t, "demo.go") != sample || !strings.Contains(out, "block 2") || !strings.Contains(out, "was not changed") {
		t.Fatalf("half an edit was written, or the error is unclear: %s", out)
	}
	if out, ok = mw(block("func add(", "func plus(")+"\n"+block("func sub(", "func minus("), "edit", "demo.go"); !ok || !strings.Contains(fileText(t, "demo.go"), "func plus(a") || !strings.Contains(fileText(t, "demo.go"), "func minus(a") {
		t.Fatalf("two blocks: %s", out)
	}

	// text that is there twice is refused, with the lines; more context or --all settles it
	reset()
	if out, ok = mw(block("(a, b int) int {", "(x, y int) int {"), "edit", "demo.go"); ok || !strings.Contains(out, "2 times (at lines 3, 7)") || fileText(t, "demo.go") != sample {
		t.Fatalf("an ambiguous edit: %s", out)
	}
	if out, ok = mw(block("(a, b int) int {", "(a, b int) (n int) {"), "edit", "--all", "demo.go"); !ok || strings.Count(fileText(t, "demo.go"), "(n int)") != 2 || !strings.Contains(out, "2 places changed") {
		t.Fatalf("edit --all: %s", out)
	}

	// spaces at the end of a line do not make an edit fail
	os.WriteFile("demo.go", []byte("a := 1  \nb := 2\n"), 0o644)
	if out, ok = mw(block("a := 1\nb := 2", "a := 10\nb := 2"), "edit", "demo.go"); !ok || fileText(t, "demo.go") != "a := 10\nb := 2\n" {
		t.Fatalf("trailing spaces: %s / %q", out, fileText(t, "demo.go"))
	}

	// an empty REPLACE takes the lines out, without leaving an empty line
	reset()
	if out, ok = mw(block("func sub(a, b int) int {\n\treturn a - b\n}", ""), "edit", "demo.go"); !ok || fileText(t, "demo.go") != "package demo\n\nfunc add(a, b int) int {\n\treturn a + b\n}\n\n" {
		t.Fatalf("deleting lines: %s / %q", out, fileText(t, "demo.go"))
	}

	// Windows line ends stay Windows line ends
	os.WriteFile("win.txt", []byte("one\r\ntwo\r\nthree\r\n"), 0o644)
	if out, ok = mw(block("two", "2\nand a half"), "edit", "win.txt"); !ok || fileText(t, "win.txt") != "one\r\n2\r\nand a half\r\nthree\r\n" {
		t.Fatalf("CRLF file: %s / %q", out, fileText(t, "win.txt"))
	}

	// a miss says where the text stops fitting
	reset()
	out, ok = mw(block("func add(a, b int) int {\n\treturn a * b", "x"), "edit", "demo.go")
	if ok || !strings.Contains(out, "fits from line 3, but line 4 differs") || !strings.Contains(out, `return a + b`) {
		t.Fatalf("the reason for a miss: %s", out)
	}
	if out, _ = mw(block("func add(a, b int) int {\n    return a + b", "x"), "edit", "demo.go"); !strings.Contains(out, "spaces at the start of the lines differ") {
		t.Fatalf("a miss because of indentation: %s", out)
	}
	if out, _ = mw(block("func mul(", "x"), "edit", "demo.go"); !strings.Contains(out, "first line is nowhere in the file") {
		t.Fatalf("a miss with nothing alike: %s", out)
	}
	if out, ok = mw("just some words", "edit", "demo.go"); ok || !strings.Contains(out, "<<<<<<< SEARCH") {
		t.Fatalf("input without blocks must show the format: %s", out)
	}
	if out, ok = mw("<<<<<<< SEARCH\nfunc add(\n=======\nfunc x(\n", "edit", "demo.go"); ok || !strings.Contains(out, "not closed") {
		t.Fatalf("an open block: %s", out)
	}
	if fileText(t, "demo.go") != sample {
		t.Fatal("a refused edit changed the file")
	}
	if left, _ := filepath.Glob(".mw-*"); len(left) != 0 {
		t.Fatalf("temporary files were left behind: %v", left)
	}
}

func TestMwSearchAndFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	for name, text := range map[string]string{
		"main.go":                 "package main\n\n// see /api/config\nfunc main() {\n\tserve()\n}\n",
		"web/app.js":              "function serve() {}\nconst Path = '/api/config';\n",
		"web/deep/more/util.ts":   "export const serve = 1;\n",
		"node_modules/x/index.js": "function serve() {}\n",
		".git/config":             "serve\n",
		"notes.md":                "Price is 3.50 (approx.)\n",
		"data.bin":                "serve\x00serve",
	} {
		os.MkdirAll(filepath.Dir(name), 0o755)
		os.WriteFile(name, []byte(text), 0o644)
	}
	out, ok := mw("", "search", "serve")
	if !ok || !strings.Contains(out, "main.go:5: \tserve()") || !strings.Contains(out, "web/app.js:1: function serve() {}") || !strings.Contains(out, "web/deep/more/util.ts:1:") {
		t.Fatalf("search: %s", out)
	}
	if strings.Contains(out, "node_modules") || strings.Contains(out, ".git") || strings.Contains(out, "data.bin") {
		t.Fatalf("search went into folders or files it should skip: %s", out)
	}
	if out, _ = mw("", "search", "/api/config"); !strings.Contains(out, "main.go:3:") || !strings.Contains(out, "web/app.js:2:") {
		t.Fatalf("a pattern that starts with a slash: %s", out)
	}
	if out, _ = mw("", "search", "-g", "*.js", "serve"); strings.Contains(out, "main.go") || !strings.Contains(out, "web/app.js") {
		t.Fatalf("search -g: %s", out)
	}
	if out, _ = mw("", "search", "-i", "path", "web"); !strings.Contains(out, "web/app.js:2:") {
		t.Fatalf("search -i in a folder: %s", out)
	}
	if out, _ = mw("", "search", "-F", "3.50 (approx.)"); !strings.Contains(out, "notes.md:1:") {
		t.Fatalf("search -F: %s", out)
	}
	if out, ok = mw("", "search", "3.50 (approx"); ok || !strings.Contains(out, "add -F") {
		t.Fatalf("a broken regular expression must point at -F: %s", out)
	}
	if out, _ = mw("", "search", "-l", "serve"); !strings.Contains(out, "main.go  (1)") || strings.Contains(out, "serve()") {
		t.Fatalf("search -l: %s", out)
	}
	if out, _ = mw("", "search", "-C", "1", "serve\\(\\)$", "main.go"); !strings.Contains(out, "main.go-4- func main() {") || !strings.Contains(out, "main.go:5: \tserve()") || !strings.Contains(out, "main.go-6- }") {
		t.Fatalf("search -C: %s", out)
	}
	if out, _ = mw("", "search", "nothing like this"); !strings.Contains(out, "no match") {
		t.Fatalf("search without a match: %s", out)
	}
	os.WriteFile("many.txt", []byte(strings.Repeat("serve\n", 200)), 0o644)
	if out, _ = mw("", "search", "serve", "many.txt"); strings.Count(out, "many.txt:") != mwMatchMax || !strings.Contains(out, "120 more matching lines (200 in all, in 1 files)") {
		t.Fatalf("a long result is not cut with a count: %s", out[len(out)-200:])
	}

	if out, _ = mw("", "files", "*.js"); !strings.Contains(out, "web/app.js") || strings.Contains(out, "node_modules") || strings.Contains(out, "main.go") {
		t.Fatalf("files: %s", out)
	}
	if out, _ = mw("", "files", "web/**/*.ts"); !strings.Contains(out, "web/deep/more/util.ts") || strings.Contains(out, "app.js") {
		t.Fatalf("files with **: %s", out)
	}
	if out, _ = mw("", "files", "*", "web"); !strings.Contains(out, "web/app.js") || strings.Contains(out, "main.go") {
		t.Fatalf("files in a folder: %s", out)
	}
	if out, ok = mw("", "frobnicate"); ok || !strings.Contains(out, "mw help") {
		t.Fatalf("an unknown command: %s", out)
	}
	if out, ok = mw("", "help"); !ok || !strings.Contains(out, "mw edit") {
		t.Fatalf("help: %s", out)
	}
	if runtime.GOOS == "windows" {
		if got := mwPath("/c/Users/me/x.txt"); got != `c:\Users\me\x.txt` {
			t.Errorf("a Git Bash path: %q", got)
		}
		if got := mwPath("/api/config"); got != `\api\config` {
			t.Errorf("a path that is not a drive: %q", got)
		}
	}
}

// The agent reaches mw through its shell, as a command on the PATH, with the change in a heredoc.
func TestMwFromTheAgentsShell(t *testing.T) {
	a := newTestApp(t, nil)
	if _, err := a.shell(); err != nil {
		t.Skip("no POSIX shell on this machine")
	}
	saved := cmdEnvNow.Load()
	t.Cleanup(func() { cmdEnvNow.Store(saved) })
	a.setCmdEnv()
	ctx := context.Background()
	r := a.startRun("web", "edit a file", "agent")
	bash := func(command string) string {
		args, _ := json.Marshal(map[string]string{"command": command})
		out, _, _ := a.Execute(ctx, r, "bash", string(args), agentTools)
		return out
	}
	if out := bash("mw write notes/plan.txt <<'MW'\nfirst $HOME `date`\nsecond line\nMW"); !strings.Contains(out, "wrote notes/plan.txt: 2 lines") {
		t.Fatalf("mw write from the shell: %s", out)
	}
	if out := bash("mw edit notes/plan.txt <<'MW'\n<<<<<<< SEARCH\nsecond line\n=======\nsecond \"line\", changed\n>>>>>>> REPLACE\nMW"); !strings.Contains(out, "1 place changed") {
		t.Fatalf("mw edit from the shell: %s", out)
	}
	got := fileText(t, filepath.Join(a.conf().Workspace, "notes", "plan.txt"))
	if got != "first $HOME `date`\nsecond \"line\", changed\n" {
		t.Fatalf("the file after write and edit: %q", got)
	}
	if out := bash("mw search '/api/none|second' notes && mw read notes/plan.txt 2"); !strings.Contains(out, "notes/plan.txt:2:") || !strings.Contains(out, "(lines 2-2 of 2)") {
		t.Fatalf("mw search and read from the shell: %s", out)
	}
	if out := bash("mw edit notes/plan.txt <<'MW'\n<<<<<<< SEARCH\nno such line\n=======\nx\n>>>>>>> REPLACE\nMW"); !strings.Contains(out, "was not changed") {
		t.Fatalf("a refused edit must say so: %s", out)
	}
}

// A database from before mw gets the skill: the untouched starter skill is rewritten, an edited one is kept.
func TestFileSkillReachesOldDatabases(t *testing.T) {
	ctx := context.Background()
	titles := func(a *App) string {
		var out []string
		for _, n := range a.q(`SELECT title FROM nodes WHERE kind='skill' AND status='active' ORDER BY id`) {
			out = append(out, n["title"].(string))
		}
		return strings.Join(out, " | ")
	}
	a := newTestApp(t, nil)
	a.mem.Add(ctx, "skill", mwOldSkillTitle, "Write with a quoted heredoc so nothing is expanded: `cat > f <<'EOF'`.", `{"source":"starter"}`, 0, "system")
	a.fileSkill()
	a.fileSkill()
	if got := titles(a); got != mwSkillTitle {
		t.Fatalf("the shipped skill should have been rewritten once: %s", got)
	}

	b := newTestApp(t, nil)
	b.mem.Add(ctx, "skill", mwOldSkillTitle, "My own way: always use python for edits.", `{}`, 0, "mindwire")
	b.fileSkill()
	if got := titles(b); got != mwOldSkillTitle+" | "+mwSkillTitle {
		t.Fatalf("an edited skill must stay, with the new one beside it: %s", got)
	}

	c := newTestApp(t, nil)
	c.seedSkills()
	if got := titles(c); strings.Count(got, mwSkillTitle) != 1 || strings.Contains(got, mwOldSkillTitle) {
		t.Fatalf("a new database: %s", got)
	}
	if n := len([]rune(mwSkillBody)); n > 700 {
		t.Fatalf("the skill is %d characters: over 700 it is cut when it is put in a context", n)
	}
}
