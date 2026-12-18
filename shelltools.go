package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Two things the agent does from its shell and not through tool definitions, because most conversations need
// neither and a definition is sent with every model call: searching the raw chat history (mw history) and
// reminders (mw remind). Both need the running program (its database, the task in progress), so the command
// only passes its arguments on, to /api/mw, and prints the answer. What the options are is decided here, in
// the program: the usage text can then name what only it knows, such as the models a reminder may run on.

// mwAsk sends a request from the mw command to the running program and returns the text of its answer.
func mwAsk(path string, body any) (string, error) {
	url, key := os.Getenv("MW_URL"), os.Getenv("MW_KEY")
	if url == "" {
		return "", fmt.Errorf("this works only in the agent's own shell, while the agent is running")
	}
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", url+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return "", fmt.Errorf("the agent's program did not answer: %v", err)
	}
	defer resp.Body.Close()
	var res struct{ Text, Error string }
	if json.NewDecoder(resp.Body).Decode(&res) != nil || (res.Text == "" && res.Error == "") {
		return "", fmt.Errorf("the agent's program answered with http %d", resp.StatusCode)
	}
	if res.Error != "" {
		return "", fmt.Errorf("%s", res.Error)
	}
	return res.Text, nil
}

// mwRemote is the command in the agent's shell: it passes the arguments, and a heredoc if there is one, on.
func mwRemote(w io.Writer, cmd string, args []string, in io.Reader) error {
	stdin := ""
	if f, ok := in.(*os.File); ok { // a heredoc or a pipe, not a keyboard (which would wait for typing)
		if fi, err := f.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
			b, _ := io.ReadAll(io.LimitReader(f, 1<<20))
			stdin = string(b)
		}
	}
	if args == nil {
		args = []string{}
	}
	text, err := mwAsk("/api/mw", map[string]any{"cmd": cmd, "args": args, "stdin": stdin})
	if err != nil {
		return err
	}
	fmt.Fprintln(w, strings.TrimRight(text, "\n"))
	return nil
}

// mwCommand carries out a command that the mw command passed on. It works for the task that is running now.
func (a *App) mwCommand(cmd string, args []string, stdin string) (string, error) {
	r := a.cur.Load()
	if r == nil { // a command left running in the background after its task ended
		r = &Run{By: "agent"}
	}
	switch cmd {
	case "history":
		return a.mwHistory(r, args)
	case "remind":
		return a.mwRemind(r, args, stdin)
	}
	return "", fmt.Errorf("unknown command %q", cmd)
}

// mwFlags splits arguments into options and the rest. known maps each spelling of an option that takes a value
// ("--in", "-n") to its name. "--in 30" and "--in=30" both work, and what follows a bare "--" is never an option.
func mwFlags(args []string, known map[string]string) (map[string]string, []string, error) {
	opts, rest := map[string]string{}, []string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		name, val, eq := strings.Cut(arg, "=")
		key, ok := known[name]
		if !ok {
			if strings.HasPrefix(arg, "--") && len(arg) > 2 && !strings.Contains(arg, " ") {
				var names []string
				for k := range known {
					if strings.HasPrefix(k, "--") {
						names = append(names, k)
					}
				}
				sort.Strings(names)
				return nil, nil, fmt.Errorf("there is no option %s. The options are: %s", name, strings.Join(names, ", "))
			}
			rest = append(rest, arg)
			continue
		}
		if !eq {
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("%s needs a value", name)
			}
			i++
			val = args[i]
		}
		// a date and a time typed without quotes arrive as two arguments
		if reDateOnly.MatchString(val) && i+1 < len(args) && reTimeOnly.MatchString(args[i+1]) {
			i++
			val += " " + args[i]
		}
		opts[key] = strings.TrimSpace(val)
	}
	return opts, rest, nil
}

var (
	reDateOnly = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	reTimeOnly = regexp.MustCompile(`^\d{1,2}:\d{2}(:\d{2})?$`)
	reMinutes  = regexp.MustCompile(`^(\d+)\s*(m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days|w|week|weeks)?$`)
)

// minutesArg reads a number of minutes the way people and models write it: 90, 90m, 2h, 1d, daily.
func minutesArg(s string) (int, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "hourly":
		return 60, nil
	case "daily":
		return 1440, nil
	case "weekly":
		return 10080, nil
	}
	m := reMinutes.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("%q is not a number of minutes (write 90, 2h, 1d or daily)", s)
	}
	n, _ := strconv.Atoi(m[1])
	switch {
	case strings.HasPrefix(m[2], "h"):
		n *= 60
	case strings.HasPrefix(m[2], "d"):
		n *= 1440
	case strings.HasPrefix(m[2], "w"):
		n *= 10080
	}
	return n, nil
}

// ---- mw history ----

const historyUsage = `mw history KEYWORDS [-n HITS]
    Search the raw chat history by keywords: the user's messages, your answers and tool results.
    Each hit is a short snippet with its message id. 8 hits, or -n up to 20.
mw history --id ID [--from CHARACTER]
    Read one message whole. A long one comes in pages: the last line gives the command for the next.
mw history --around ID [-n MESSAGES]
    The conversation just before and after a message (4 messages on each side, or -n up to 10).`

func (a *App) mwHistory(r *Run, args []string) (string, error) {
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		return historyUsage, nil
	}
	opts, rest, err := mwFlags(args, map[string]string{"--id": "message_id", "--message": "message_id", "--message_id": "message_id",
		"--from": "from", "--around": "around", "-n": "limit", "--limit": "limit", "--query": "query"})
	if err != nil {
		return "", err
	}
	m := map[string]any{}
	for k, v := range opts {
		m[k] = v
	}
	if len(rest) > 0 {
		m["query"] = strings.TrimSpace(sArg(m, "query") + " " + strings.Join(rest, " "))
	}
	if len(m) == 0 || (sArg(m, "query") == "" && sArg(m, "message_id") == "" && sArg(m, "around") == "") {
		return historyUsage, nil
	}
	return a.historyTool(r, m)
}

// historyTool searches the raw chat history, reads one message of it, or shows the conversation around one.
func (a *App) historyTool(r *Run, args map[string]any) (string, error) {
	if id, ok := toID(args["message_id"]); ok && id > 0 {
		return a.messagePage(id, iArg(args, "from", 0), "mw history --id "+fmt.Sprint(id)+" --from %d for the next page")
	}
	if id, ok := toID(args["around"]); ok && id > 0 {
		return a.messagesAround(id, min(max(iArg(args, "limit", 4), 1), 10))
	}
	fq := ftsQuery(sArg(args, "query"))
	if fq == "" {
		return "", fmt.Errorf("which keywords? Usage:\n%s", historyUsage)
	}
	rows := a.q(`SELECT m.id, m.role, m.tool_name, m.created_at, snippet(messages_fts, 0, '', '', ' … ', 40) AS snip
		FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid
		WHERE messages_fts MATCH ? AND m.run_id != ? AND m.channel != 'mindwire' ORDER BY rank LIMIT ?`, fq, r.ID, min(max(iArg(args, "limit", 8), 1), 20))
	if len(rows) == 0 {
		return "no matching history", nil
	}
	var sb strings.Builder
	for _, m := range rows {
		fmt.Fprintf(&sb, "msg %v [%v] %v %v: %v\n", m["id"], m["created_at"], m["role"], m["tool_name"], m["snip"])
	}
	sb.WriteString("[read one whole: mw history --id ID; the conversation around one: mw history --around ID]")
	return sb.String(), nil
}

// ---- mw remind ----

const remindUsage = `mw remind add (--in MINUTES | --at "YYYY-MM-DD HH:MM") [--every MINUTES] [--until "YYYY-MM-DD HH:MM"] [--times N] [--title TITLE] "NOTE"
    Wake yourself up later, once or again and again. Times are local. --in and --every take minutes
    (also 2h, 1d, daily, weekly). --until and --times end a repeating reminder.
    When it is due you run in a fresh context with only the note, and your answer goes to the user:
    write the note to your future self, who will not see this conversation (what to check in memory,
    what to do). A long note can come on standard input: mw remind add --in 60 <<'MW' ... MW
mw remind list
    The reminders with their ids.
mw remind cancel ID
    Switch one off.`

// remindHelp is the usage text, with the models a reminder can be given when there is more than one to choose from.
func (a *App) remindHelp() string {
	s := a.setup()
	refs, names := s.chatNames()
	if len(refs) < 2 {
		return remindUsage
	}
	list := make([]string, len(refs))
	for i, r := range refs {
		list[i] = names[r]
	}
	return remindUsage + "\nmw remind add ... --model NAME\n    Only when the user asks for a particular model for this reminder: " + strings.Join(list, ", ") +
		".\n    Left out, the reminder runs on whichever model the agent has at that time."
}

func (a *App) mwRemind(r *Run, args []string, stdin string) (string, error) {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		return a.remindHelp(), nil
	}
	action := args[0]
	opts, rest, err := mwFlags(args[1:], map[string]string{"--in": "in_minutes", "--at": "at", "--every": "repeat_minutes", "--repeat": "repeat_minutes",
		"--until": "until", "--times": "times", "--title": "title", "--model": "model", "--note": "note", "--id": "id"})
	if err != nil {
		return "", err
	}
	m := map[string]any{"action": action}
	for k, v := range opts {
		m[k] = v
	}
	for _, k := range []string{"in_minutes", "repeat_minutes"} {
		if v, ok := opts[k]; ok {
			n, err := minutesArg(v)
			if err != nil {
				return "", err
			}
			m[k] = float64(n)
		}
	}
	switch action {
	case "add", "create", "set":
		note := strings.TrimSpace(strings.Join(rest, " "))
		if note == "" {
			note = strings.TrimSpace(stdin)
		}
		if opts["note"] == "" {
			m["note"] = note
		}
	case "cancel", "delete", "remove":
		if len(rest) > 0 && opts["id"] == "" {
			m["id"] = rest[0]
		}
	}
	return a.reminderTool(r, m)
}

// reminderTool adds, lists or cancels a reminder.
func (a *App) reminderTool(r *Run, args map[string]any) (string, error) {
	switch sArg(args, "action") {
	case "add", "create", "set":
		var at, until time.Time
		if m := iArg(args, "in_minutes", 0); m > 0 {
			at = time.Now().Add(time.Duration(m) * time.Minute)
		} else {
			var err error
			at, err = parseLocal(first(args, "at", "run_at"))
			if err != nil {
				return "", fmt.Errorf("say when: --in MINUTES, or --at \"YYYY-MM-DD HH:MM\" (local time; now is %s)", time.Now().Format("2006-01-02 15:04"))
			}
		}
		if u := sArg(args, "until"); u != "" {
			var err error
			if until, err = parseLocal(u); err != nil {
				return "", fmt.Errorf("--until must be \"YYYY-MM-DD HH:MM\" (local time)")
			}
		}
		id, err := a.addSchedule(Schedule{Title: sArg(args, "title"), Note: first(args, "note", "prompt"), At: at,
			RepeatMin: iArg(args, "repeat_minutes", 0), Until: until, Times: iArg(args, "times", 0), By: r.By, Model: sArg(args, "model")})
		if err != nil {
			return "", err
		}
		on := ""
		if sArg(args, "model") != "" { // say what became of the wish: its own model, or the agent's (see addSchedule)
			var ref string
			a.db.QueryRow(`SELECT model FROM schedules WHERE id=?`, id).Scan(&ref)
			if on = ", on the model " + a.scheduleModelName(ref); ref == "" {
				on = ", on the agent's own model (whichever the user has chosen for the agent at that time)"
			}
		}
		return fmt.Sprintf("reminder #%d set, first wake-up %s%s", id, at.Format("Mon 2006-01-02 15:04 MST"), on), nil
	case "list", "ls", "show":
		rows := a.q(`SELECT id, title, prompt, next_run, repeat_minutes, until, max_runs, fired, enabled, model FROM schedules ORDER BY enabled DESC, next_run LIMIT 50`)
		if len(rows) == 0 {
			return "no reminders", nil
		}
		var sb strings.Builder
		for _, s := range rows {
			st := "active"
			if s["enabled"].(int64) == 0 {
				st = "finished/off"
			}
			on := ""
			if m := a.scheduleModelName(fmt.Sprint(s["model"])); m != "" {
				on = ", model " + m
			}
			fmt.Fprintf(&sb, "#%v [%s] %v, next %s, %s%s\n   note: %s\n", s["id"], st, s["title"], localTime(fmt.Sprint(s["next_run"])),
				repeatText(s["repeat_minutes"].(int64), fmt.Sprint(s["until"]), s["max_runs"].(int64), s["fired"].(int64)), on, clip(fmt.Sprint(s["prompt"]), 200))
		}
		return sb.String(), nil
	case "cancel", "delete", "remove":
		id, _ := toID(args["id"])
		res, _ := a.db.Exec(`UPDATE schedules SET enabled=0 WHERE id=?`, id)
		if n, _ := res.RowsAffected(); n == 0 {
			return "", fmt.Errorf("there is no reminder #%d (mw remind list shows the ids)", id)
		}
		a.hub.publish(Event{"type": "schedule"})
		return fmt.Sprintf("reminder #%d cancelled", id), nil
	}
	return "", fmt.Errorf("mw remind %s: the commands are add, list and cancel.\n%s", sArg(args, "action"), a.remindHelp())
}

// ---- the skills in memory that tell the agent about these commands ----

const historySkillTitle = "Search the raw past chats by keyword (mw history)"

const historySkillBody = "`mw history KEYWORDS` (built into your shell) searches every past message of the user, your answers and tool results, and prints snippets with message ids; `-n 20` for more hits. This is the raw log, not memory (that is search_memory).\n" +
	"`mw history --id ID` reads one message whole (a long one in pages: the last line gives the next command).\n" +
	"`mw history --around ID` shows the conversation just before and after it.\n" +
	"Use it when memory has no answer but it was said or done before: the exact wording, a command that worked, a file name, a number."

const remindSkillTitle = "Set, list or cancel a reminder (mw remind)"

const remindSkillBody = "`mw remind add --in 30 \"NOTE\"` (built into your shell) wakes you up in 30 minutes; `--at \"2026-12-24 09:00\"` at a local time. Repeat with `--every 1440` (minutes; also 2h, daily, weekly), end with `--until \"YYYY-MM-DD HH:MM\"` or `--times 5`; `--title` names it.\n" +
	"When it is due you run in a fresh context with only the note, and your answer goes to the user: write the note to your future self (what to check in memory, what to do).\n" +
	"`mw remind list` shows the reminders with ids, `mw remind cancel ID` switches one off.\n" +
	"`mw remind` alone shows every option, including the models a reminder can run on."

// laterSkill puts a starter skill into a database that was made before the skill existed, once.
func (a *App) laterSkill(setting, title, body string) {
	if a.setting(setting, "") == "1" {
		return
	}
	var id int64
	if a.db.QueryRow(`SELECT id FROM nodes WHERE kind='skill' AND status='active' AND title=? LIMIT 1`, title).Scan(&id) != nil {
		if _, _, err := a.mem.Add(context.Background(), "skill", title, body, `{"source":"starter"}`, 0, "system"); err != nil {
			return
		}
	}
	a.setSetting(setting, "1")
}

// movedTools are tools that became shell commands. A model that still calls one by its old name, out of habit
// or because an old answer in the history shows it, is told where it went.
var movedTools = map[string]string{"reminder": "mw remind", "search_history": "mw history", "keyword_search": "mw history"}
