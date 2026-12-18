package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// mw is the set of file commands built into the program: read, search, list, edit and write. The agent has no
// tool definitions for them. It runs them in its shell like any other program (`mw read main.go 10 60`), and
// learns that they exist the way it learns every other skill: from a skill in memory that is recalled when the
// task calls for it. `mindwire tool ...` is the command itself; a small script named mw in the data folder,
// put on the PATH of the agent's shell, calls it.

const mwHelp = `mw: work on text files (safer than sed, cat and heredocs), look at pictures, search past chats, set reminders.

mw read FILE [FROM [TO]]
    Show a file with line numbers (300 lines at a time). FROM and TO are line numbers.

mw search [-i] [-F] [-l] [-C N] [-g GLOB] PATTERN [PATH...]
    Find lines that match a regular expression, in files under PATH (default: this folder).
    -i ignore case   -F PATTERN is plain text, not a regular expression   -l only name the files
    -C N show N lines around each match   -g '*.go' only files whose name fits (or 'src/**/*.ts')

mw files [GLOB] [PATH]
    List files, for example: mw files '*.py'    mw files 'web/**'

mw edit [--all] FILE <<'MW'
<<<<<<< SEARCH
the exact lines that are in the file now
=======
the lines to put in their place
>>>>>>> REPLACE
MW
    Change part of a file. Several SEARCH/REPLACE blocks may follow each other in one call.
    SEARCH must match exactly one place: copy it from mw read without the line numbers, and add a
    line or two around it when it is not unique. --all changes every place it matches.
    Nothing is written unless every block fits. An empty REPLACE part deletes the lines.

mw write [--replace] FILE <<'MW'
the whole content
MW
    Create a file (folders are made as needed). --replace overwrites one that exists.

mw view FILE [FILE...]
    Look at a picture yourself (PNG, JPEG, GIF, WebP), up to 4 at a time: it is shown to you with
    your next turn, as if the user had attached it. For a chart you drew, a screenshot, a scanned
    page rendered to an image. Also PDF, audio and video files when your model reads those.

mw history KEYWORDS
    Search the raw past chats (messages, answers, tool results). "mw history" alone shows how to
    read one message whole or the conversation around it.

mw remind add --in MINUTES "NOTE"        mw remind list        mw remind cancel ID
    Wake yourself up later with a note. "mw remind" alone shows every option (a time of day,
    repeating, an end, a model).

Folders named .git, node_modules, .venv, venv and __pycache__ are skipped by search and files,
and so are binary files and files over 2 MB.

mw COMMAND --help shows one command.
`

const (
	mwReadLines  = 300     // lines shown by one mw read
	mwLineMax    = 1000    // longer lines are cut in what is shown
	mwFileMax    = 2 << 20 // search skips larger files
	mwEditMax    = 20 << 20
	mwMatchMax   = 80  // matching lines shown by one mw search
	mwListMax    = 200 // files shown by one mw files
	mwRegionShow = 40  // lines of the changed part shown after an edit
)

var mwSkipDirs = map[string]bool{".git": true, "node_modules": true, ".venv": true, "venv": true, "__pycache__": true}

// mwMain runs one mw command and returns the exit code. Everything it has to say goes to out, also the errors:
// the agent reads one stream.
func mwMain(args []string, in io.Reader, out io.Writer) int {
	w := bufio.NewWriter(out)
	defer w.Flush()
	isHelp := func(s string) bool { return s == "help" || s == "-h" || s == "--help" }
	if len(args) > 1 && isHelp(args[0]) { // mw help edit
		args = []string{args[1], "--help"}
	}
	if len(args) == 0 || isHelp(args[0]) {
		fmt.Fprint(w, mwHelp)
		return 0
	}
	cmd, rest := args[0], args[1:]
	if c, ok := mwAlias[cmd]; ok {
		cmd = c
	}
	var err error
	switch {
	case len(rest) > 0 && isHelp(rest[0]) && (cmd == "history" || cmd == "remind"): // their usage is kept by the running program
		err = mwRemote(w, cmd, []string{}, in)
	case len(rest) > 0 && (rest[0] == "-h" || rest[0] == "--help"): // mw edit --help
		fmt.Fprint(w, mwHelpFor(cmd))
	case cmd == "read":
		err = mwRead(w, rest)
	case cmd == "search":
		err = mwSearch(w, rest)
	case cmd == "files":
		err = mwFiles(w, rest)
	case cmd == "edit":
		err = mwEdit(w, rest, in)
	case cmd == "write":
		err = mwWrite(w, rest, in)
	case cmd == "view":
		err = mwView(w, rest)
	case cmd == "history" || cmd == "remind":
		err = mwRemote(w, cmd, rest, in)
	default:
		err = fmt.Errorf("unknown command %q. The commands are read, search, files, edit, write, view, history and remind; `mw help` shows how each is used", cmd)
	}
	if err != nil {
		fmt.Fprintln(w, "mw "+cmd+": "+err.Error())
		return 1
	}
	return 0
}

// other names a model may use for a command out of habit
var mwAlias = map[string]string{"cat": "read", "grep": "search", "find": "search", "ls": "files", "list": "files", "show": "view", "look": "view",
	"see": "view", "hist": "history", "reminder": "remind", "reminders": "remind"}

// mwHelpFor is the part of the help that is about one command (all of it for a command it does not know).
func mwHelpFor(cmd string) string {
	var out []string
	for _, part := range strings.Split(mwHelp, "\n\n") {
		if strings.HasPrefix(part, "mw "+cmd+" ") {
			out = append(out, strings.TrimRight(part, "\n"))
		}
	}
	if len(out) == 0 {
		return mwHelp
	}
	return strings.Join(out, "\n\n") + "\n"
}

// mwPath turns a path as the agent's shell writes it into one the system opens: Git Bash writes C:\Users as
// /c/Users, and ~ is the home folder.
func mwPath(p string) string {
	if strings.HasPrefix(p, "~/") || p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	if runtime.GOOS == "windows" && len(p) >= 2 && p[0] == '/' && (len(p) == 2 || p[2] == '/') &&
		(p[1] >= 'a' && p[1] <= 'z' || p[1] >= 'A' && p[1] <= 'Z') {
		p = p[1:2] + ":" + p[2:]
		if len(p) == 2 {
			p += "/"
		}
	}
	return filepath.Clean(p)
}

// mwLoad reads a text file. Its text comes back with \n line ends; crlf says the file used \r\n.
func mwLoad(file string, limit int64) (text string, crlf bool, err error) {
	info, err := os.Stat(file)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, fmt.Errorf("%s does not exist (the working folder is %s)", file, mwCwd())
		}
		return "", false, err
	}
	if info.IsDir() {
		return "", false, fmt.Errorf("%s is a folder. List it with: mw files '*' %s", file, filepath.ToSlash(file))
	}
	if info.Size() > limit {
		return "", false, fmt.Errorf("%s is %d MB, too large for this command", file, info.Size()>>20)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", false, err
	}
	if mwBinary(b) {
		return "", false, fmt.Errorf("%s is a binary file (%d bytes), not text", file, len(b))
	}
	text = string(b)
	crlf = strings.Count(text, "\r\n")*2 > strings.Count(text, "\n")
	return strings.ReplaceAll(text, "\r\n", "\n"), crlf, nil
}

func mwCwd() string {
	d, _ := os.Getwd()
	return filepath.ToSlash(d)
}

func mwBinary(b []byte) bool { return bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 }

// mwLines splits text into lines; the empty piece after a final line end is not a line.
func mwLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

func mwNumbered(w io.Writer, lines []string, first int) {
	for i, l := range lines {
		if r := []rune(l); len(r) > mwLineMax {
			l = string(r[:mwLineMax]) + fmt.Sprintf(" … [line cut here: it is %d characters long]", len(r))
		}
		fmt.Fprintf(w, "%6d\t%s\n", first+i, l)
	}
}

// ---- read ----

func mwRead(w io.Writer, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("which file? Usage: mw read FILE [FROM [TO]]")
	}
	file := mwPath(args[0])
	from, to := 1, 0
	if len(args) > 1 {
		a, b, ranged := strings.Cut(args[1], "-") // "40-80" works as well as "40 80"
		n, err := strconv.Atoi(a)
		if err != nil || n < 1 {
			return fmt.Errorf("FROM must be a line number, got %q", args[1])
		}
		from = n
		if ranged {
			args = append(args[:2:2], b)
		}
	}
	if len(args) > 2 {
		n, err := strconv.Atoi(args[2])
		if err != nil || n < from {
			return fmt.Errorf("TO must be a line number not below FROM, got %q", args[2])
		}
		to = n
	}
	text, _, err := mwLoad(file, mwEditMax)
	if err != nil {
		return err
	}
	lines := mwLines(text)
	total := len(lines)
	if total == 0 {
		fmt.Fprintf(w, "%s is empty\n", filepath.ToSlash(file))
		return nil
	}
	if from > total {
		return fmt.Errorf("%s has only %d lines", file, total)
	}
	asked := to > 0
	if !asked || to > total {
		to = total
	}
	if !asked && to-from+1 > mwReadLines {
		to = from + mwReadLines - 1
	}
	fmt.Fprintf(w, "%s  (lines %d-%d of %d)\n", filepath.ToSlash(file), from, to, total)
	mwNumbered(w, lines[from-1:to], from)
	if to < total {
		fmt.Fprintf(w, "… %d more lines. Next: mw read %s %d %d\n", total-to, filepath.ToSlash(file), to+1, min(to+mwReadLines, total))
	}
	return nil
}

// ---- walking the files ----

// mwGlob turns a file pattern into a test. Without a slash it is tried on the file's name, with one on its
// path from the starting folder; ** stands for any number of folders.
func mwGlob(glob string) (func(rel string) bool, error) {
	if glob == "" || glob == "*" || glob == "**" {
		return func(string) bool { return true }, nil
	}
	glob = filepath.ToSlash(glob)
	var sb strings.Builder
	sb.WriteString("^")
	for i := 0; i < len(glob); i++ {
		switch c := glob[i]; {
		case strings.HasPrefix(glob[i:], "**/"):
			sb.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(glob[i:], "**"):
			sb.WriteString(".*")
			i++
		case c == '*':
			sb.WriteString("[^/]*")
		case c == '?':
			sb.WriteString("[^/]")
		default:
			sb.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	re, err := regexp.Compile(sb.String() + "$")
	if err != nil {
		return nil, fmt.Errorf("cannot read the file pattern %q", glob)
	}
	if !strings.Contains(glob, "/") {
		return func(rel string) bool { return re.MatchString(path.Base(rel)) }, nil
	}
	return func(rel string) bool { return re.MatchString(rel) }, nil
}

// mwWalk calls fn for every file under root that fits, in name order. shown is the path to print.
func mwWalk(root string, fits func(rel string) bool, fn func(file, shown string, info fs.FileInfo) error) error {
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s does not exist (the working folder is %s)", root, mwCwd())
		}
		return err
	}
	if !info.IsDir() {
		return fn(root, filepath.ToSlash(root), info)
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // a folder that cannot be read is passed over
		}
		if d.IsDir() {
			if p != root && mwSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if !d.Type().IsRegular() || !fits(filepath.ToSlash(rel)) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		shown := filepath.ToSlash(p)
		if root == "." {
			shown = filepath.ToSlash(rel)
		}
		return fn(p, shown, info)
	})
}

// ---- files ----

func mwFiles(w io.Writer, args []string) error {
	glob, root := "", "."
	if len(args) > 0 {
		glob = args[0]
	}
	if len(args) > 1 {
		root = mwPath(args[1])
	}
	if len(args) > 2 {
		return fmt.Errorf("usage: mw files [GLOB] [PATH]. Put the pattern in quotes, e.g. mw files '*.py'")
	}
	fits, err := mwGlob(glob)
	if err != nil {
		return err
	}
	n := 0
	err = mwWalk(root, fits, func(_, shown string, info fs.FileInfo) error {
		if n++; n <= mwListMax {
			fmt.Fprintf(w, "%s  (%s)\n", shown, sizeText(info.Size()))
		}
		return nil
	})
	if err != nil {
		return err
	}
	switch {
	case n == 0:
		fmt.Fprintf(w, "no files match in %s\n", filepath.ToSlash(root))
	case n > mwListMax:
		fmt.Fprintf(w, "… %d more files. Narrow it with a pattern or a folder, e.g. mw files '*.go' src\n", n-mwListMax)
	}
	return nil
}

// ---- search ----

func mwSearch(w io.Writer, args []string) error {
	var ignoreCase, literal, namesOnly bool
	var glob, pattern string
	var roots []string
	around := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		value := func() (string, error) { // the word after a flag such as -g
			if i++; i >= len(args) {
				return "", fmt.Errorf("%s needs a value after it", a)
			}
			return args[i], nil
		}
		switch {
		case pattern != "":
			roots = append(roots, mwPath(a))
		case a == "-i":
			ignoreCase = true
		case a == "-F":
			literal = true
		case a == "-l":
			namesOnly = true
		case a == "-g":
			v, err := value()
			if err != nil {
				return err
			}
			glob = v
		case a == "-C":
			v, err := value()
			if err != nil {
				return err
			}
			if around, err = strconv.Atoi(v); err != nil || around < 0 {
				return fmt.Errorf("-C needs a number of lines, got %q", v)
			}
			around = min(around, 5)
		case a == "--":
			if i++; i < len(args) {
				pattern = args[i]
			}
		default:
			pattern = a
		}
	}
	if pattern == "" {
		return fmt.Errorf("what to look for? Usage: mw search [-i] [-F] [-l] [-C N] [-g GLOB] PATTERN [PATH...]")
	}
	expr := pattern
	if literal {
		expr = regexp.QuoteMeta(pattern)
	}
	if ignoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return fmt.Errorf("%q is not a valid regular expression (%v). For plain text add -F", pattern, err)
	}
	fits, err := mwGlob(glob)
	if err != nil {
		return err
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	shown, matches, files := 0, 0, 0
	for _, root := range roots {
		err := mwWalk(root, fits, func(file, name string, info fs.FileInfo) error {
			if info.Size() > mwFileMax {
				return nil
			}
			b, err := os.ReadFile(file)
			if err != nil || mwBinary(b) {
				return nil
			}
			lines := mwLines(strings.ReplaceAll(string(b), "\r\n", "\n"))
			var hits []int
			for i, l := range lines {
				if re.MatchString(l) {
					hits = append(hits, i)
				}
			}
			if len(hits) == 0 {
				return nil
			}
			files++
			matches += len(hits)
			if namesOnly {
				fmt.Fprintf(w, "%s  (%d)\n", name, len(hits))
				return nil
			}
			last := -1 // the last line printed, so that the lines around two matches are not repeated
			for _, h := range hits {
				if shown >= mwMatchMax {
					break
				}
				shown++
				for i := max(h-around, last+1, 0); i <= min(h+around, len(lines)-1); i++ {
					sep := "-"
					if i == h || re.MatchString(lines[i]) {
						sep = ":"
					}
					fmt.Fprintf(w, "%s%s%d%s %s\n", name, sep, i+1, sep, clip(strings.TrimRight(lines[i], " \t"), 300))
					last = i
				}
				if around > 0 {
					fmt.Fprintln(w, "--")
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	switch {
	case matches == 0:
		fmt.Fprintf(w, "no match for %q\n", pattern)
	case !namesOnly && matches > shown:
		fmt.Fprintf(w, "… %d more matching lines (%d in all, in %d files). Narrow the pattern, name a folder, or add -g '*.go'; -l names the files only\n", matches-shown, matches, files)
	}
	return nil
}

// ---- edit ----

type mwBlock struct{ old, new string }

var (
	mwOpen  = regexp.MustCompile(`^<{5,9} ?(SEARCH|OLD)\s*$`)
	mwMid   = regexp.MustCompile(`^={5,9}\s*$`)
	mwClose = regexp.MustCompile(`^>{5,9} ?(REPLACE|NEW)\s*$`)
)

const mwEditHow = `Give the change on standard input, like this:
mw edit FILE <<'MW'
<<<<<<< SEARCH
the exact lines that are in the file now
=======
the lines to put in their place
>>>>>>> REPLACE
MW`

// mwBlocks reads the SEARCH/REPLACE blocks of an edit.
func mwBlocks(text string) ([]mwBlock, error) {
	var out []mwBlock
	var old, repl []string
	state := 0 // 0 outside a block, 1 in SEARCH, 2 in REPLACE
	for i, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		switch {
		case state == 0 && mwOpen.MatchString(l):
			state, old, repl = 1, nil, nil
		case state == 1 && mwMid.MatchString(l):
			state = 2
		case state == 2 && mwClose.MatchString(l):
			state = 0
			out = append(out, mwBlock{strings.Join(old, "\n"), strings.Join(repl, "\n")})
		case state == 1:
			old = append(old, l)
		case state == 2:
			repl = append(repl, l)
		case strings.TrimSpace(l) != "" && !strings.HasPrefix(strings.TrimSpace(l), "```"):
			return nil, fmt.Errorf("line %d of the input is outside a SEARCH/REPLACE block: %q\n%s", i+1, clip(l, 80), mwEditHow)
		}
	}
	if state != 0 {
		return nil, fmt.Errorf("the last block is not closed: after SEARCH comes a line of =======, then the new lines, then >>>>>>> REPLACE")
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no change was given.\n%s", mwEditHow)
	}
	return out, nil
}

// mwLineOf gives the line number of a position in text.
func mwLineOf(text string, pos int) int { return strings.Count(text[:pos], "\n") + 1 }

// mwFind returns where old is in text: every exact place, or else the places that differ only in spaces at the
// end of lines (start and end offsets of the text that is really there).
func mwFind(text, old string) [][2]int {
	var out [][2]int
	for from := 0; ; {
		i := strings.Index(text[from:], old)
		if i < 0 {
			break
		}
		out = append(out, [2]int{from + i, from + i + len(old)})
		from += i + max(len(old), 1)
	}
	if len(out) > 0 {
		return out
	}
	trim := func(s string) string { return strings.TrimRight(s, " \t\r") }
	want := strings.Split(old, "\n")
	have := strings.Split(text, "\n")
	pos := 0
	for i := 0; i+len(want) <= len(have); i++ {
		same := true
		for j := range want {
			if trim(have[i+j]) != trim(want[j]) {
				same = false
				break
			}
		}
		if same {
			end := pos
			for j := range want {
				end += len(have[i+j]) + 1
			}
			out = append(out, [2]int{pos, end - 1})
		}
		pos += len(have[i]) + 1
	}
	return out
}

// mwWhyNot says where a SEARCH text stops fitting the file, so the next try can be right.
func mwWhyNot(text, old string) string {
	want := strings.Split(old, "\n")
	first := 0
	for first < len(want)-1 && strings.TrimSpace(want[first]) == "" {
		first++
	}
	have := strings.Split(text, "\n")
	best, bestLen := -1, 0
	for i, l := range have {
		if strings.TrimSpace(l) != strings.TrimSpace(want[first]) {
			continue
		}
		n := 0
		for i+n < len(have) && first+n < len(want) && strings.TrimSpace(have[i+n]) == strings.TrimSpace(want[first+n]) {
			n++
		}
		if n > bestLen {
			best, bestLen = i, n
		}
	}
	if best < 0 {
		return fmt.Sprintf("its first line is nowhere in the file: %q. Read the part again with mw read and copy it exactly", clip(strings.TrimSpace(want[first]), 120))
	}
	if first+bestLen >= len(want) {
		return fmt.Sprintf("the words are at line %d but the spaces at the start of the lines differ (tabs or spaces, or how many). Copy the lines exactly as mw read shows them, after the tab that follows the line number", best+1)
	}
	at := best + bestLen
	got := "(the file ends here)"
	if at < len(have) {
		got = have[at]
	}
	return fmt.Sprintf("it fits from line %d, but line %d differs.\n  the file has: %q\n  SEARCH has:   %q", best+1, at+1, clip(got, 160), clip(want[first+bestLen], 160))
}

// mwApply makes the changes of an edit in text. Nothing is half done: the first block that does not fit is an error.
func mwApply(text string, blocks []mwBlock, all bool) (string, int, error) {
	changes := 0
	for n, b := range blocks {
		label := "the SEARCH text"
		if len(blocks) > 1 {
			label = fmt.Sprintf("the SEARCH text of block %d", n+1)
		}
		if strings.TrimSpace(b.old) == "" {
			return "", 0, fmt.Errorf("%s is empty. To add lines, put a line that is next to the place in SEARCH, and that line together with the new ones in REPLACE", label)
		}
		if b.old == b.new {
			return "", 0, fmt.Errorf("%s and its REPLACE text are the same: nothing would change", label)
		}
		at := mwFind(text, b.old)
		switch {
		case len(at) == 0:
			return "", 0, fmt.Errorf("%s is not in the file: %s", label, mwWhyNot(text, b.old))
		case len(at) > 1 && !all:
			var where []string
			for _, p := range at[:min(len(at), 6)] {
				where = append(where, strconv.Itoa(mwLineOf(text, p[0])))
			}
			return "", 0, fmt.Errorf("%s is in the file %d times (at lines %s). Add a line or two around it so that it fits one place only, or use --all to change every one", label, len(at), strings.Join(where, ", "))
		}
		for i := len(at) - 1; i >= 0; i-- { // from the end, so the earlier positions stay right
			from, to := at[i][0], at[i][1]
			// deleting whole lines takes their line end with them, instead of leaving an empty line
			if b.new == "" && to < len(text) && text[to] == '\n' && (from == 0 || text[from-1] == '\n') {
				to++
			}
			text = text[:from] + b.new + text[to:]
			changes++
		}
	}
	return text, changes, nil
}

func mwEdit(w io.Writer, args []string, in io.Reader) error {
	all, file := false, ""
	for _, a := range args {
		switch {
		case a == "--all":
			all = true
		case file == "":
			file = mwPath(a)
		default:
			return fmt.Errorf("one file at a time. Usage: mw edit [--all] FILE, with the SEARCH/REPLACE blocks on standard input")
		}
	}
	if file == "" {
		return fmt.Errorf("which file?\n%s", mwEditHow)
	}
	input, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	text, crlf, err := mwLoad(file, mwEditMax)
	if err != nil {
		return err
	}
	blocks, err := mwBlocks(string(input))
	if err != nil {
		return err
	}
	changed, n, err := mwApply(text, blocks, all)
	if err != nil {
		return fmt.Errorf("%s was not changed: %w", filepath.ToSlash(file), err)
	}
	out := changed
	if crlf {
		out = strings.ReplaceAll(changed, "\n", "\r\n")
	}
	if err := mwSave(file, []byte(out)); err != nil {
		return err
	}
	before, after := mwLines(text), mwLines(changed)
	head := 0
	for head < len(before) && head < len(after) && before[head] == after[head] {
		head++
	}
	tail := 0
	for tail < len(before)-head && tail < len(after)-head && before[len(before)-1-tail] == after[len(after)-1-tail] {
		tail++
	}
	places := "1 place"
	if n > 1 {
		places = fmt.Sprintf("%d places", n)
	}
	fmt.Fprintf(w, "edited %s: %s changed, %d lines now (%d before)\n", filepath.ToSlash(file), places, len(after), len(before))
	from, to := max(head-2, 0), min(len(after)-tail+2, len(after)) // the changed part with two lines around it
	if to-from > mwRegionShow {
		mwNumbered(w, after[from:from+mwRegionShow/2], from+1)
		fmt.Fprintf(w, "     …\t(%d lines not shown)\n", to-from-mwRegionShow)
		mwNumbered(w, after[to-mwRegionShow/2:to], to-mwRegionShow/2+1)
	} else {
		mwNumbered(w, after[from:to], from+1)
	}
	return nil
}

// mwSave writes a file through a temporary one beside it, so a failure never leaves half a file behind.
func mwSave(file string, data []byte) error {
	mode := fs.FileMode(0o644)
	if info, err := os.Stat(file); err == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".mw-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), mode)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), file)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

// ---- write ----

func mwWrite(w io.Writer, args []string, in io.Reader) error {
	replace, file := false, ""
	for _, a := range args {
		switch {
		case a == "--replace":
			replace = true
		case file == "":
			file = mwPath(a)
		default:
			return fmt.Errorf("one file at a time. Usage: mw write [--replace] FILE, with the content on standard input")
		}
	}
	if file == "" {
		return fmt.Errorf("which file? Usage: mw write [--replace] FILE <<'MW' … MW")
	}
	data, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("nothing came on standard input, so %s was left alone. Give the content in a heredoc: mw write %s <<'MW' … MW", filepath.ToSlash(file), filepath.ToSlash(file))
	}
	was := ""
	if info, err := os.Stat(file); err == nil {
		if info.IsDir() {
			return fmt.Errorf("%s is a folder", file)
		}
		old, _ := os.ReadFile(file)
		lines := len(mwLines(strings.ReplaceAll(string(old), "\r\n", "\n")))
		if !replace {
			return fmt.Errorf("%s exists already (%d lines) and was left alone. To change part of it use mw edit; to put this content in its place add --replace", filepath.ToSlash(file), lines)
		}
		was = fmt.Sprintf(", replacing %d lines", lines)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	if err := mwSave(file, data); err != nil {
		return err
	}
	fmt.Fprintf(w, "wrote %s: %d lines, %s%s\n", filepath.ToSlash(file), len(mwLines(strings.ReplaceAll(string(data), "\r\n", "\n"))), sizeText(int64(len(data))), was)
	return nil
}

// ---- making mw a command in the agent's shell ----

// mwInstall writes the small script named mw that calls this program, and returns the folder it is in, to be
// put on the PATH of the agent's shell. Git Bash is told not to rewrite arguments that look like paths: a search
// pattern such as /api/config must arrive as it was typed (mwPath reads /c/Users itself).
func mwInstall(dataDir string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir, err := filepath.Abs(filepath.Join(dataDir, "bin"))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	script := "#!/bin/sh\n# made by mindwire at every start: the agent's file commands (mw help)\nMSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*' exec '" +
		strings.ReplaceAll(filepath.ToSlash(exe), "'", `'\''`) + "' tool \"$@\"\n"
	if err := mwPut(filepath.Join(dir, "mw"), script); err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" { // for a shell that is not sh, such as cmd or PowerShell
		if err := mwPut(filepath.Join(dir, "mw.cmd"), "@\""+exe+"\" tool %*\r\n"); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func mwPut(file, content string) error {
	if old, err := os.ReadFile(file); err == nil && string(old) == content {
		return nil
	}
	return os.WriteFile(file, []byte(content), 0o755)
}

// ---- the skill in memory that tells the agent about mw ----

const mwSkillTitle = "Read, search and edit files with the built-in mw command"

const mwSkillBody = "`mw` is built into your shell and is safer than sed, cat or heredocs for working on files:\n" +
	"`mw read FILE [FROM TO]` shows lines with their numbers.\n" +
	"`mw search PATTERN [PATH]` finds text (-i, -F plain text, -g '*.go', -C 2 lines around); `mw files '*.py'` lists files.\n" +
	"`mw edit FILE <<'MW'` then one or more blocks, then `MW`:\n<<<<<<< SEARCH\nexact lines now in the file\n=======\nlines to put there\n>>>>>>> REPLACE\n" +
	"SEARCH must fit exactly one place (copy it from mw read, without the line numbers); nothing is written unless every block fits.\n" +
	"`mw write FILE <<'MW'` ... `MW` creates a file (--replace to overwrite).\n" +
	"`mw help` shows all of it."

const mwOldSkillTitle = "Write or edit a file from the shell"

// fileSkill puts the mw skill into a database that was made before mw existed: the old starter skill about
// heredocs and sed is rewritten if it is still as it was shipped, otherwise the new one is added beside it.
func (a *App) fileSkill() {
	if a.setting("skill_files", "") == "1" {
		return
	}
	ctx := context.Background()
	var id int64
	var err error
	switch {
	case a.db.QueryRow(`SELECT id FROM nodes WHERE kind='skill' AND status='active' AND title=? LIMIT 1`, mwSkillTitle).Scan(&id) == nil:
	case a.db.QueryRow(`SELECT id FROM nodes WHERE kind='skill' AND status='active' AND title=? AND body LIKE 'Write with a quoted heredoc so nothing is expanded%' LIMIT 1`, mwOldSkillTitle).Scan(&id) == nil:
		err = a.mem.Update(ctx, id, NodeEdit{Title: mwSkillTitle, Body: mwSkillBody}, "files are now read and edited with the built-in mw command", "system")
	default:
		_, _, err = a.mem.Add(ctx, "skill", mwSkillTitle, mwSkillBody, `{"source":"starter"}`, 0, "system")
	}
	if err == nil {
		a.setSetting("skill_files", "1")
	}
}
