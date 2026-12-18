package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ToolDef is a tool implemented in Go. The agent has six, and their schemas are sent with every model call,
// so there are deliberately few: memory (search, add, update), chat history, reminders, and one shell.
// Everything else the agent can do is a skill: a memory that says how to do it in the shell.
type ToolDef struct {
	Name, Desc, Params string
	Fn                 func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error)
}

var agentTools = []string{"search_memory", "add_memory", "update_memory", "search_history", "reminder", "bash"}
var mindwireTools = []string{"search_memory", "add_memory", "update_memory", "read_run", "read_message", "set_working_state", "rate_memory", "review_kind", "query_graph"}

func (a *App) mwTools() []string { return mindwireTools }

// names a model may use out of habit
var toolAlias = map[string]string{"keyword_search": "search_history", "shell": "bash", "terminal": "bash"}

func sArg(m map[string]any, k string) string {
	switch v := m[k].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func iArg(m map[string]any, k string, def int) int {
	switch v := m[k].(type) {
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func toID(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(x), "#"), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// idList reads node ids given as a list or as a single value.
func idList(v any) []int64 {
	var ids []int64
	if list, ok := v.([]any); ok {
		for _, x := range list {
			if id, ok := toID(x); ok {
				ids = append(ids, id)
			}
		}
	} else if id, ok := toID(v); ok {
		ids = append(ids, id)
	}
	return ids
}

// first returns the first non-empty value among several argument names (models vary: name/title, description/body).
func first(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := strings.TrimSpace(sArg(m, k)); s != "" {
			return s
		}
	}
	return ""
}

// metaArg returns a node's "meta" object as compact JSON text ("" when absent).
func metaArg(m map[string]any) string {
	switch v := m["meta"].(type) {
	case map[string]any:
		if len(v) == 0 {
			return ""
		}
		b, _ := json.Marshal(v)
		return string(b)
	case string:
		return strings.TrimSpace(v)
	}
	return ""
}

// shell returns the POSIX shell the bash tool runs. Skills are written for one shell, so there is no silent
// fallback to a different one: on Windows without Git Bash the tool reports what to install.
func (a *App) shell() (string, error) {
	if a.conf().Shell != "" {
		return a.conf().Shell, nil
	}
	if runtime.GOOS != "windows" {
		return "sh", nil
	}
	for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files (x86)\Git\bin\bash.exe`} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("no POSIX shell found: install Git for Windows (Git Bash), or set \"shell\" in config.json")
}

func (a *App) shellName() string {
	if _, err := a.shell(); err != nil {
		return "not available"
	}
	if runtime.GOOS == "windows" {
		return "Git Bash (POSIX sh syntax) on Windows"
	}
	return "sh"
}

// cmdEnv is added to the environment of every command the agent runs. setCmdEnv makes it, at start and
// whenever a setting it depends on changes.
var cmdEnvNow atomic.Pointer[[]string]

func cmdEnv() []string {
	if p := cmdEnvNow.Load(); p != nil {
		return *p
	}
	return []string{"PYTHONIOENCODING=utf-8", "PYTHONUTF8=1"}
}

func (a *App) setCmdEnv() {
	c := a.conf()
	_, port, _ := net.SplitHostPort(c.Listen)
	env := []string{"PYTHONIOENCODING=utf-8", "PYTHONUTF8=1", "MW_DATA=" + filepath.ToSlash(c.DataDir), "MW_WORKSPACE=" + filepath.ToSlash(c.Workspace),
		"MW_URL=http://127.0.0.1:" + port, "MW_KEY=" + a.localKey} // the agent's own API, e.g. for image generation
	if dir, err := mwInstall(c.DataDir); err == nil { // the built-in file commands: `mw` is found before anything else of that name
		env = append(env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	} else {
		log.Printf("the mw command could not be set up: %v", err)
	}
	cmdEnvNow.Store(&env)
}

func runCmd(ctx context.Context, timeout time.Duration, dir, stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), cmdEnv()...)
	cmd.WaitDelay = 3 * time.Second
	killTree(cmd)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	out := strings.ToValidUTF8(buf.String(), "?")
	if len(out) > 200000 {
		out = out[:100000] + "\n...[output truncated]...\n" + out[len(out)-100000:]
	}
	if ctx.Err() == context.DeadlineExceeded {
		return out, fmt.Errorf("timed out after %s", timeout)
	}
	if err != nil {
		return out, fmt.Errorf("%v", err)
	}
	return out, nil
}

func (a *App) reg(name, desc, params string, fn func(context.Context, *App, *Run, map[string]any) (string, error)) {
	a.tools[name] = &ToolDef{name, desc, params, fn}
}

func (a *App) schemas(names []string) []json.RawMessage {
	var out []json.RawMessage
	for _, n := range names {
		t := a.tools[n]
		params := t.Params
		if n == "reminder" {
			params = a.reminderParams(params)
		}
		b, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Desc, "parameters": json.RawMessage(params)}})
		out = append(out, b)
	}
	return out
}

// reminderParams adds the "model" parameter to the reminder tool when there is more than one chat model in
// Settings to choose from. With one model there is nothing to choose, and the schema stays as short as it was.
func (a *App) reminderParams(params string) string {
	s := a.setup()
	refs, names := s.chatNames()
	if len(refs) < 2 {
		return params
	}
	list := make([]string, len(refs))
	for i, r := range refs {
		list[i] = names[r]
	}
	b, _ := json.Marshal(map[string]any{"type": "string", "enum": list,
		"description": "only when the user asks for a particular model for this reminder; leave out and it runs on whichever model the agent has at that time"})
	return strings.Replace(params, `,"id":{`, `,"model":`+string(b)+`,"id":{`, 1)
}

// toolCanon is a tool's real name: models sometimes call a tool by another common name (shell for bash).
func toolCanon(name string) string {
	if alias, ok := toolAlias[name]; ok {
		return alias
	}
	return name
}

// Execute runs one tool call and returns the result text, a success flag and the tool's real name.
func (a *App) Execute(ctx context.Context, r *Run, name, argsJSON string, allowed []string) (string, bool, string) {
	name = toolCanon(name)
	ok := false
	for _, n := range allowed {
		ok = ok || n == name
	}
	t := a.tools[name]
	if !ok || t == nil {
		return fmt.Sprintf("error: there is no tool named %q. Your tools: %s. Anything else is done with bash.", name, strings.Join(allowed, ", ")), false, name
	}
	args := map[string]any{}
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return "error: tool arguments are not valid JSON: " + err.Error(), false, name
		}
	}
	res, err := t.Fn(ctx, a, r, args)
	if err != nil {
		if res != "" {
			res += "\n"
		}
		return res + "error: " + err.Error(), false, name
	}
	if res == "" {
		res = "(no output)"
	}
	return res, true, name
}

func (a *App) initTools() {
	a.tools = map[string]*ToolDef{}

	a.reg("search_memory", "Search your long-term memory (facts, people, projects, skills) by meaning and keywords. Returns the best matches with a match score and their connections. Give node_ids instead of a query to walk the connections outward from those nodes, or node_ids with full=true to read those memories whole (a memory too long to show in a list ends with a line saying so). To look over the whole of memory give list=true (every memory as one line, optionally one kind), and to find what needs tidying give audit=true (unconnected memories, connections to superseded ones, duplicates).",
		`{"type":"object","properties":{"query":{"type":"string"},"min_score":{"type":"integer","description":"lowest match score to return, 0-100, default 50"},"top":{"type":"integer","description":"how many matches, default 5, max 20"},"kind":{"type":"string","description":"optional: only this kind, e.g. skill, rule, fact, preference, person, project, task_state, thread"},"node_ids":{"type":"array","items":{"type":"integer"},"description":"walk the graph from these nodes instead of searching"},"depth":{"type":"integer","description":"hops to follow from node_ids, default 2, max 4"},"relation":{"type":"string","description":"optional, with node_ids: only follow connections with this name"},"full":{"type":"boolean","description":"with node_ids: read those memories whole instead of walking from them"},"from":{"type":"integer","description":"with full: character of the text to start at, for the next page"},"include_superseded":{"type":"boolean","description":"also superseded memories and closed threads"},"list":{"type":"boolean","description":"list every memory as one line instead of searching; kind and include_superseded apply"},"page":{"type":"integer","description":"page of the list, default 1"},"audit":{"type":"boolean","description":"report what in the graph looks out of order"}}}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			if ids := idList(args["node_ids"]); len(ids) > 0 {
				if on, _ := args["full"].(bool); on {
					var parts []string
					for _, id := range ids[:min(len(ids), 5)] {
						r.touch(id, "found")
						parts = append(parts, a.mem.Full(id, iArg(args, "from", 0)))
					}
					return strings.Join(parts, "\n\n"), nil
				}
				out, shown := a.mem.Traverse(ids, iArg(args, "depth", 2), sArg(args, "relation"))
				for _, id := range shown {
					r.touch(id, "found")
				}
				return out, nil
			}
			inc, _ := args["include_superseded"].(bool)
			if on, _ := args["audit"].(bool); on {
				return a.mem.Audit(), nil
			}
			if on, _ := args["list"].(bool); on {
				return a.mem.List(normKind(sArg(args, "kind")), inc, iArg(args, "page", 1)), nil
			}
			q := strings.TrimSpace(sArg(args, "query"))
			if q == "" {
				return "", fmt.Errorf("give a query, node_ids to walk the graph, list=true to see every memory, or audit=true")
			}
			minScore := float64(min(max(iArg(args, "min_score", a.conf().RecallMinScore), 0), 100))
			nodes, err := a.mem.Search(ctx, Find{Query: q, K: min(max(iArg(args, "top", a.conf().RecallTop), 1), 20), Kind: normKind(sArg(args, "kind")), Dead: inc, Min: minScore})
			if err != nil {
				return "", err
			}
			if len(nodes) == 0 {
				return fmt.Sprintf("no memory matches at %d%% or more. Try other words or a lower min_score.", int(minScore)), nil
			}
			var sb strings.Builder
			var ids []int64
			for _, n := range nodes {
				r.touch(n.ID, "found")
				ids = append(ids, n.ID)
				sb.WriteString(a.mem.Format(n, 12, 800) + "\n")
			}
			if r.By == "agent" { // mind-wire's own look-ups are not use
				a.mem.Recalled(ids)
			}
			return sb.String(), nil
		})

	a.reg("add_memory", "Store new memories and/or connections. A node has a name (short, specific, self-contained), a description (the details), a summary when the description is long (one or two sentences on what it holds: it is shown in its place in lists), a kind (fact, preference, person, project, decision, skill, rule, task_state, thread, or a new kind of your own when none fits) and optional meta data. A thread is something left open with the user; it starts open and is closed with update_memory status 'closed'; meta {\"due\":\"YYYY-MM-DD\"} if it has a date. A rule is found by meaning when it matches a request or a command; give it meta {\"scope\":\"always\"} only to pin it to every task, for the few that apply almost everywhere and that no request would match. A connection joins two nodes by id, or by the ref of a node created in the same call. A node that already exists is not duplicated: its id is returned so you can update it.",
		`{"type":"object","properties":{"nodes":{"type":"array","items":{"type":"object","properties":{"ref":{"type":"string","description":"temporary name to use in connections"},"kind":{"type":"string"},"name":{"type":"string"},"description":{"type":"string"},"summary":{"type":"string","description":"only for a long description: what it holds, in one or two sentences"},"meta":{"type":"object","description":"optional extra fields, e.g. date, source, importance; scope for a rule; due for a thread"}},"required":["name"]}},"connections":{"type":"array","items":{"type":"object","properties":{"from":{"description":"node id or ref"},"to":{"description":"node id or ref"},"relation":{"type":"string","description":"e.g. works_at, part_of, caused_by, prefers, contradicts"}},"required":["from","to","relation"]}}}}`,
		toolAddMemory)

	a.reg("update_memory", "Change existing memories and/or connections. For a node give its id, the fields to change, and a reason (the old version is kept in history; nothing is deleted). Set status to 'superseded' when a memory is no longer true. A thread (kind thread) is closed with status 'closed' when it is done, answered or dropped, and reopened with status 'active'. Connections are added, or removed with remove=true.",
		`{"type":"object","properties":{"nodes":{"type":"array","items":{"type":"object","properties":{"id":{"type":"integer"},"name":{"type":"string"},"description":{"type":"string","description":"full new description"},"summary":{"type":"string","description":"new summary: one or two sentences on what the description holds"},"kind":{"type":"string"},"meta":{"type":"object"},"status":{"type":"string","enum":["active","superseded","closed"],"description":"closed: only for a thread"},"reason":{"type":"string","description":"why it changed"}},"required":["id","reason"]}},"connections":{"type":"array","items":{"type":"object","properties":{"from":{"type":"integer"},"to":{"type":"integer"},"relation":{"type":"string"},"remove":{"type":"boolean"}},"required":["from","to","relation"]}}}}`,
		toolUpdateMemory)

	a.reg("search_history", "Search the raw chat history by keywords: user messages, your answers and tool results. Each hit is a short snippet with its message id. Read one message whole with message_id (long ones come in pages: the last line says how to get the next), or the conversation around one with around (the messages just before and after it, in order).",
		`{"type":"object","properties":{"query":{"type":"string","description":"keywords"},"message_id":{"type":"integer","description":"read this message whole"},"from":{"type":"integer","description":"with message_id: character to start at, for the next page"},"around":{"type":"integer","description":"message id: show the conversation just before and after it"},"limit":{"type":"integer","description":"hits, default 8, max 20; with around: messages on each side, default 4, max 10"}}}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			if id, ok := toID(args["message_id"]); ok && id > 0 {
				return a.messagePage(id, iArg(args, "from", 0), "search_history message_id="+fmt.Sprint(id)+" from=%d for the next page")
			}
			if id, ok := toID(args["around"]); ok && id > 0 {
				return a.messagesAround(id, min(max(iArg(args, "limit", 4), 1), 10))
			}
			fq := ftsQuery(sArg(args, "query"))
			if fq == "" {
				return "", fmt.Errorf("query is required")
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
			return sb.String(), nil
		})

	a.reg("reminder", "Wake yourself up later: once, every N minutes until a date and time, or every N minutes for a set number of times. When a reminder is due you run again in a fresh context with only its note, and your answer is delivered to the user. Write the note to your future self, who will not see this conversation: what to check in memory and what to do.",
		`{"type":"object","properties":{"action":{"type":"string","enum":["add","list","cancel"]},"title":{"type":"string"},"note":{"type":"string","description":"self-contained instruction for when you wake up"},"at":{"type":"string","description":"local time 'YYYY-MM-DD HH:MM' of the first wake-up"},"in_minutes":{"type":"integer","description":"alternative to at: minutes from now"},"repeat_minutes":{"type":"integer","description":"0 = once (default); otherwise repeat every this many minutes (60 hourly, 1440 daily, 10080 weekly)"},"until":{"type":"string","description":"repeating only: no wake-ups after this local time 'YYYY-MM-DD HH:MM'"},"times":{"type":"integer","description":"repeating only: stop after this many wake-ups"},"id":{"type":"integer","description":"for cancel"}},"required":["action"]}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			switch sArg(args, "action") {
			case "add", "create", "set":
				var at, until time.Time
				if m := iArg(args, "in_minutes", 0); m > 0 {
					at = time.Now().Add(time.Duration(m) * time.Minute)
				} else {
					var err error
					at, err = parseLocal(first(args, "at", "run_at"))
					if err != nil {
						return "", fmt.Errorf("give in_minutes, or at as 'YYYY-MM-DD HH:MM' (local time)")
					}
				}
				if u := sArg(args, "until"); u != "" {
					var err error
					if until, err = parseLocal(u); err != nil {
						return "", fmt.Errorf("until must be 'YYYY-MM-DD HH:MM' (local time)")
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
			case "list":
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
					return "", fmt.Errorf("no reminder #%d (use action=list to see the ids)", id)
				}
				a.hub.publish(Event{"type": "schedule"})
				return fmt.Sprintf("reminder #%d cancelled", id), nil
			}
			return "", fmt.Errorf("action must be add, list or cancel")
		})

	a.reg("bash", "Run a shell command in the workspace folder. This is your one tool for acting: files, Python (uv run), web requests (curl), git, and anything installed on the machine. Returns combined stdout and stderr. Give each call a short name that says what it is for: the user sees the name while the command runs. A command that does not end by itself (a dev server, a watcher, a long job you want to check on later) is started with background=true: the call returns at once, the output goes to a log file you read with tail or grep, and the command keeps running after your answer until it ends or is stopped. Never leave a command running with & or nohup: it would not be tracked, and the user could not see or stop it. At most 3 commands run at a time, 2 of them in the background, so stop a background command with stop=<id> when it is no longer needed.",
		`{"type":"object","properties":{"command":{"type":"string"},"name":{"type":"string","description":"what this command is for, in two to four words, e.g. \"website dev\", \"browser run\", \"python test\", \"fetch prices\". Use the same name for the commands of one piece of work."},"timeout_seconds":{"type":"integer","description":"default 120, max 1800. For a background command: no limit unless you give one"},"background":{"type":"boolean","description":"start the command and do not wait for it"},"stop":{"type":"integer","description":"instead of a command: the id of a running command to stop"}},"required":["name"]}`,
		toolBash)

	// ---- mind-wire only ----

	a.reg("read_run", "Read everything that happened in one run, in order: what the user wrote, what the agent said between steps, and every tool call with its arguments, result and whether it failed. A long part is shown by its start and its end; read_message with its #id gives it whole. A long run comes in pages: the last line says how to get the next one. Use it for runs worth learning from.",
		`{"type":"object","properties":{"run_id":{"type":"integer"},"from":{"type":"integer","description":"step to start at, default 1"}},"required":["run_id"]}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			id, ok := toID(args["run_id"])
			if !ok {
				return "", fmt.Errorf("run_id is required")
			}
			all := a.q(`SELECT id, role, content, tool_name, tool_args, ok, is_final FROM messages WHERE run_id=? AND role IN ('user','assistant','tool') ORDER BY id`, id)
			rows := all[:0]
			for _, t := range all { // an assistant turn that only called tools has no text of its own
				if t["role"] == "tool" || strings.TrimSpace(fmt.Sprint(t["content"])) != "" {
					rows = append(rows, t)
				}
			}
			if len(rows) == 0 {
				return "there is no run with that id", nil
			}
			from := max(iArg(args, "from", 1), 1)
			if from > len(rows) {
				return fmt.Sprintf("the run has %d steps", len(rows)), nil
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "run %d, %d steps\n", id, len(rows))
			for i := from - 1; i < len(rows); i++ {
				if sb.Len() > mwPageMax {
					fmt.Fprintf(&sb, "[%d more steps: read_run with from=%d]\n", len(rows)-i, i+1)
					break
				}
				t := rows[i]
				cut := func(s string) string {
					return clipEnds(strings.TrimSpace(s), mwStepMax, fmt.Sprintf("; read_message %v shows all", t["id"]))
				}
				switch t["role"] {
				case "tool":
					st := "ok"
					if fmt.Sprint(t["ok"]) == "0" {
						st = "FAILED"
					}
					fmt.Fprintf(&sb, "%d. #%v %v %s\n   args: %s\n   result: %s\n", i+1, t["id"], t["tool_name"], st, cut(fmt.Sprint(t["tool_args"])), cut(fmt.Sprint(t["content"])))
				case "user":
					fmt.Fprintf(&sb, "%d. #%v the user wrote: %s\n", i+1, t["id"], cut(fmt.Sprint(t["content"])))
				default:
					who := "the agent said"
					if fmt.Sprint(t["is_final"]) == "1" {
						who = "the agent's answer"
					}
					fmt.Fprintf(&sb, "%d. #%v %s: %s\n", i+1, t["id"], who, cut(fmt.Sprint(t["content"])))
				}
			}
			return sb.String(), nil
		})

	a.reg("read_message", "Read one message whole, by its #id: a chat message, or one step of a run (a tool call with its full arguments and result). Long text comes in pages: the last line says how to get the next one.",
		`{"type":"object","properties":{"id":{"type":"integer"},"from":{"type":"integer","description":"character to start at, default 0"}},"required":["id"]}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			id, ok := toID(args["id"])
			if !ok {
				return "", fmt.Errorf("id is required")
			}
			return a.messagePage(id, iArg(args, "from", 0), "read_message with from=%d for the next page")
		})

	a.reg("query_graph", "Ask the memory graph a question in SQL (read-only, SQLite), for what search_memory cannot answer: how two nodes are connected, the most connected nodes, counts by kind or by relation. Tables: "+graphSchemaText+" At most 60 rows come back, so count and group rather than list. Change memory with add_memory and update_memory, not here.",
		`{"type":"object","properties":{"query":{"type":"string","description":"one SELECT statement, e.g. SELECT n.id, n.title, COUNT(*) AS links FROM nodes n JOIN edges e ON e.src = n.id OR e.dst = n.id GROUP BY n.id ORDER BY links DESC LIMIT 5"}},"required":["query"]}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			return a.mem.Query(ctx, first(args, "query", "sql"))
		})

	a.reg("rate_memory", "Record how a memory, skill or rule did in use. 'misled' when it caused a wrong answer or a failed task (the user corrected the agent, or a run failed by following it); 'helped' when it clearly made a task work. This is its track record: it moves the memory up or down in search and does not change its text. Fix the text with update_memory as well when it is wrong.",
		`{"type":"object","properties":{"id":{"type":"integer"},"outcome":{"type":"string","enum":["helped","misled"]},"reason":{"type":"string","description":"what happened, in a few words, with the run or message it showed in"}},"required":["id","outcome","reason"]}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			id, ok := toID(args["id"])
			if !ok {
				return "", fmt.Errorf("id is required")
			}
			out := sArg(args, "outcome")
			if out != "helped" && out != "misled" {
				return "", fmt.Errorf("outcome must be helped or misled")
			}
			weight := 1
			if out == "misled" {
				weight = 2 // a mistake that was noticed says more than a task that went well
			}
			if err := a.mem.Rate(id, out == "helped", weight); err != nil {
				return "", err
			}
			r.touch(id, "found")
			n, _ := a.mem.Get(id)
			return fmt.Sprintf("#%d %s: now helped %d, misled %d", id, out, n.Helped, n.Misled), nil
		})

	a.reg("review_kind", "Decide on a kind of memory. The agent may store a memory under a new kind of its own; you approve the kind with a one-sentence meaning (it is then offered to the agent from now on), or rename it: every memory of that kind moves to an approved kind. Rename also merges two kinds that mean the same.",
		`{"type":"object","properties":{"kind":{"type":"string"},"action":{"type":"string","enum":["approve","rename"]},"meaning":{"type":"string","description":"approve: what belongs under this kind, one short sentence"},"into":{"type":"string","description":"rename: the approved kind the memories move to"}},"required":["kind","action"]}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			return a.reviewKind(ctx, r, sArg(args, "kind"), sArg(args, "action"), sArg(args, "meaning"), sArg(args, "into"))
		})

	a.reg("set_working_state", "Replace the always-visible working state: a few plain words on who the user is and what they are working on now. No skills, rules, tool tips, formatting preferences or memory numbers (those are found by search), and no open threads. At most 600 characters; a longer text is refused.",
		`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			text := strings.TrimSpace(sArg(args, "text"))
			if n := len([]rune(text)); n > workingStateMax {
				return "", fmt.Errorf("the working state has %d characters, the limit is %d. Keep only who the user is and their current goals; leave out skills, rules, tool tips and formatting preferences, which are found by search", n, workingStateMax)
			}
			var id int64
			if a.db.QueryRow(`SELECT id FROM nodes WHERE kind='working_state' ORDER BY id LIMIT 1`).Scan(&id) != nil {
				_, _, err := a.mem.Add(ctx, "working_state", "Working state", text, "", 0, "mindwire")
				return "working state created", err
			}
			return "working state updated", a.mem.Update(ctx, id, NodeEdit{Body: text}, "mind-wire refresh", "mindwire")
		})
}

// workingStateMax is the most characters the working state may have: it is in every prompt, so it stays small.
const workingStateMax = 600

func toolAddMemory(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
	nodes, _ := args["nodes"].([]any)
	conns, _ := args["connections"].([]any)
	if conns == nil {
		conns, _ = args["edges"].([]any)
	}
	if len(nodes) == 0 && len(conns) == 0 {
		return "", fmt.Errorf("provide nodes and/or connections")
	}
	refs := map[string]int64{}
	var sb strings.Builder
	for _, x := range nodes {
		n, _ := x.(map[string]any)
		name := first(n, "name", "title")
		id, existed, err := a.mem.AddNode(ctx, NewNode{Kind: sArg(n, "kind"), Title: name, Body: first(n, "description", "body"),
			Summary: sArg(n, "summary"), Meta: metaArg(n), SrcMsg: r.UserMsgID, By: r.By})
		if err != nil {
			fmt.Fprintf(&sb, "node %q failed: %v\n", name, err)
			continue
		}
		if ref := sArg(n, "ref"); ref != "" {
			refs[ref] = id
		}
		refs[name] = id
		if existed {
			r.touch(id, "found")
			ex, _ := a.mem.Get(id)
			fmt.Fprintf(&sb, "already exists as #%d (not duplicated). Use update_memory if it needs changing. Current: %s\n", id, clip(ex.Title+": "+ex.Body, 300))
		} else {
			r.MemWrites++
			r.touch(id, "added")
			fmt.Fprintf(&sb, "created #%d %s\n", id, name)
		}
	}
	lookup := func(v any) (int64, error) {
		if s, ok := v.(string); ok {
			if id, ok := refs[s]; ok {
				return id, nil
			}
		}
		if id, ok := toID(v); ok {
			return id, nil
		}
		return 0, fmt.Errorf("unknown node reference %v", v)
	}
	for _, x := range conns {
		e, _ := x.(map[string]any)
		src, err1 := lookup(e["from"])
		dst, err2 := lookup(e["to"])
		if err1 != nil || err2 != nil {
			fmt.Fprintf(&sb, "connection skipped: %v %v\n", err1, err2)
			continue
		}
		rel := first(e, "relation", "rel")
		if err := a.mem.Link(src, dst, rel, r.By); err != nil {
			fmt.Fprintf(&sb, "connection failed: %v\n", err)
			continue
		}
		r.MemWrites++
		r.touch(src, "found")
		r.touch(dst, "found")
		fmt.Fprintf(&sb, "connected #%d -[%s]-> #%d\n", src, rel, dst)
	}
	return sb.String(), nil
}

func toolUpdateMemory(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
	nodes, _ := args["nodes"].([]any)
	conns, _ := args["connections"].([]any)
	if _, single := toID(args["id"]); single && len(nodes) == 0 { // one node given without the list around it
		nodes = []any{args}
	}
	if len(nodes) == 0 && len(conns) == 0 {
		return "", fmt.Errorf("provide nodes and/or connections")
	}
	var sb strings.Builder
	failed := 0
	for _, x := range nodes {
		n, _ := x.(map[string]any)
		id, ok := toID(n["id"])
		if !ok {
			fmt.Fprintf(&sb, "node skipped: id is required\n")
			failed++
			continue
		}
		edit := NodeEdit{Title: first(n, "name", "title"), Body: first(n, "description", "body"), Summary: sArg(n, "summary"), Kind: sArg(n, "kind"), Meta: metaArg(n), Status: sArg(n, "status")}
		if err := a.mem.Update(ctx, id, edit, sArg(n, "reason"), r.By); err != nil {
			fmt.Fprintf(&sb, "node #%d failed: %v\n", id, err)
			failed++
			continue
		}
		r.MemWrites++
		r.touch(id, "updated")
		fmt.Fprintf(&sb, "node #%d updated\n", id)
	}
	for _, x := range conns {
		e, _ := x.(map[string]any)
		src, ok1 := toID(e["from"])
		dst, ok2 := toID(e["to"])
		rel := first(e, "relation", "rel")
		if !ok1 || !ok2 {
			fmt.Fprintf(&sb, "connection skipped: from and to must be node ids\n")
			failed++
			continue
		}
		var err error
		verb := "connected"
		if rm, _ := e["remove"].(bool); rm {
			verb, err = "disconnected", a.mem.Unlink(src, dst, rel)
		} else {
			err = a.mem.Link(src, dst, rel, r.By)
		}
		if err != nil {
			fmt.Fprintf(&sb, "connection failed: %v\n", err)
			failed++
			continue
		}
		r.MemWrites++
		r.touch(src, "found")
		r.touch(dst, "found")
		fmt.Fprintf(&sb, "%s #%d -[%s]-> #%d\n", verb, src, rel, dst)
	}
	if failed > 0 && failed == len(nodes)+len(conns) {
		return "", fmt.Errorf("%s", strings.TrimSpace(sb.String()))
	}
	return sb.String(), nil
}

// backfill fills in embeddings that could not be made earlier (e.g. the embedding server was down). It runs at
// start and every few minutes; it stops at the first failure, since the server is then most likely still down.
func (a *App) backfill() {
	a.reembed.mu.Lock()
	busy := a.reembed.Running // every vector is being made again: nothing to fill in beside that
	a.reembed.mu.Unlock()
	if busy || !a.backfilling.CompareAndSwap(false, true) {
		return
	}
	defer a.backfilling.Store(false)
	ctx := context.Background()
	for _, n := range a.q(`SELECT id, kind, title, body FROM nodes WHERE embedding IS NULL LIMIT 500`) {
		vec, err := a.llm.EmbedOne(ctx, nodeText(fmt.Sprint(n["kind"]), fmt.Sprint(n["title"]), fmt.Sprint(n["body"])))
		if err != nil {
			return
		}
		a.mem.saveVec(n["id"].(int64), vec)
	}
}

// starterSkills make the shell-only design work from the first day. They are ordinary memories:
// the agent recalls them when relevant and mind-wire improves them as it learns.
var starterSkills = [][2]string{
	{"Send a file to the user", "Put the file in the outbox/ folder of the workspace: `mkdir -p outbox && cp chart.png outbox/`. Everything in outbox/ is delivered with your answer (shown in the web chat, sent on Telegram) and then moved to sent/. Works for images, audio, video, PDFs and any document, up to 50 MB each."},
	{"Run Python code", "One-off: `uv run python -c \"print(1+1)\"`, with packages: `uv run --with requests --with pandas python script.py`. For a script you keep, declare dependencies inline (PEP 723) at the top:\n# /// script\n# dependencies = [\"requests\"]\n# ///\nand run `uv run script.py`; uv builds the environment by itself. Plain `python` may lack packages, so prefer uv."},
	{mwSkillTitle, mwSkillBody},
	{viewSkillTitle, viewSkillBody},
	{"Fetch a web page or call an API", "`curl -sL --max-time 30 URL` for pages; add `-H 'Accept: application/json'` for APIs and pipe JSON into `python -c` or `jq` to pick fields. Save big pages to a file in .tmp/ and grep them instead of printing everything. Pages that need JavaScript return an empty shell with curl: use Playwright through `uv run --with playwright` for those."},
	{"Keep reusable scripts as tools", "When a task will come back, save the script under tools/ in the workspace (e.g. tools/fx_rate.py, arguments on the command line, result on stdout), test it, then store a skill memory naming the script, what it does and the exact command. Check tools/ and your skills before writing a new script."},
	{"Transcribe an audio or video file", "Voice messages from the user arrive already transcribed. For any other file: `echo '{\"path\":\"FULL_PATH_TO_FILE\"}' | uv run \"$MW_DATA/transcribe.py\"` and read the JSON between <<<T>>> and <<<E>>> in the output. The first run downloads the speech model."},
}

// seedSkills gives a new database its starter skills, once.
func (a *App) seedSkills() {
	defer a.viewSkill() // and one from before mw view
	defer a.fileSkill() // a database from before the mw command gets its skill
	if a.setting("skills_v1", "") == "1" {
		return
	}
	for _, s := range starterSkills {
		if _, _, err := a.mem.Add(context.Background(), "skill", s[0], s[1], `{"source":"starter"}`, 0, "system"); err != nil {
			log.Printf("starter skill %q: %v", s[0], err)
		}
	}
	a.setSetting("skills_v1", "1")
}

// reembedAll rebuilds every stored vector after the embedding model or its dimensions changed.
// Until it finishes, search falls back to keywords for items not yet re-embedded.
func (a *App) reembedAll() {
	st := &a.reembed
	st.mu.Lock()
	if st.Running {
		st.mu.Unlock()
		return
	}
	st.Running, st.Done, st.Err = true, 0, ""
	st.mu.Unlock()
	c := a.conn()
	sig := c.embedSig()
	ctx := context.Background()

	a.db.Exec(`UPDATE nodes SET embedding=NULL, ebits=NULL`)
	// until it is done, search uses the vectors made so far
	a.mem.mu.Lock()
	a.mem.vecs = map[int64][]float32{}
	a.mem.idx = bitIndex{}
	a.mem.mu.Unlock()

	var total int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes`).Scan(&total)
	st.mu.Lock()
	st.Total = total
	st.mu.Unlock()
	report := func(n int, err error) {
		st.mu.Lock()
		st.Done += n
		if err != nil {
			st.Err = err.Error()
		}
		done, total, e := st.Done, st.Total, st.Err
		st.mu.Unlock()
		a.hub.publish(Event{"type": "reembed", "done": done, "total": total, "error": e, "running": err == nil && done < total})
	}
	// the memories are read a batch at a time, so a large memory is never all in RAM at once
	const batch = 16
	var last int64
	for {
		part := a.q(`SELECT id, kind, title, body FROM nodes WHERE id > ? ORDER BY id LIMIT ?`, last, batch)
		if len(part) == 0 {
			break
		}
		last = part[len(part)-1]["id"].(int64)
		texts := make([]string, len(part))
		for j, n := range part {
			texts[j] = clip(nodeText(fmt.Sprint(n["kind"]), fmt.Sprint(n["title"]), fmt.Sprint(n["body"])), 6000)
		}
		vecs, err := a.llm.EmbedWith(ctx, c, texts)
		if err != nil {
			log.Printf("re-embedding stopped: %v", err)
			report(0, err)
			st.mu.Lock()
			st.Running = false
			st.mu.Unlock()
			return
		}
		for j, n := range part {
			a.mem.saveVec(n["id"].(int64), vecs[j])
		}
		report(len(part), nil)
	}
	a.setSetting("embedded_with", sig)
	st.mu.Lock()
	st.Running = false
	st.mu.Unlock()
	a.hub.publish(Event{"type": "reembed", "done": st.Total, "total": st.Total, "error": "", "running": false})
	log.Printf("re-embedded %d memories with %s", total, sig)
}

// The outbox is where the agent puts files for the user. sweepOutbox moves every file in it to sent/<sub>/ and
// returns the new paths. It runs before a task (leftovers of a stopped task go to sent/unsent) and after it
// (the files become attachments of the answer), so the outbox is always empty when a task starts.
func (a *App) sweepOutbox(sub string) []string {
	dir := filepath.Join(a.conf().Workspace, "outbox")
	es, _ := os.ReadDir(dir)
	var moved []string
	for _, e := range es {
		if e.IsDir() {
			continue
		}
		dst := filepath.Join(a.conf().Workspace, "sent", sub)
		os.MkdirAll(dst, 0o755)
		p := filepath.Join(dst, e.Name())
		os.Remove(p)
		if err := os.Rename(filepath.Join(dir, e.Name()), p); err != nil {
			log.Printf("outbox: %v", err)
			continue
		}
		moved = append(moved, p)
	}
	return moved
}

// messagePage gives one message whole, a page of mwPageMax characters at a time from character `from`. A tool
// step shows its arguments with its result. next is the call for the next page, with %d for where it starts.
func (a *App) messagePage(id int64, from int, next string) (string, error) {
	rows := a.q(`SELECT run_id, role, content, tool_name, tool_args, created_at FROM messages WHERE id=?`, id)
	if len(rows) == 0 {
		return "", fmt.Errorf("there is no message #%d", id)
	}
	m := rows[0]
	head := fmt.Sprintf("#%d, %v, run %v, %v", id, m["role"], m["run_id"], m["created_at"])
	text := fmt.Sprint(m["content"])
	if m["role"] == "tool" {
		head = fmt.Sprintf("#%d, tool call %v, run %v, %v", id, m["tool_name"], m["run_id"], m["created_at"])
		text = "args: " + fmt.Sprint(m["tool_args"]) + "\nresult:\n" + text
	}
	rs := []rune(text)
	from = min(max(from, 0), len(rs))
	to := min(from+mwPageMax, len(rs))
	out := head + "\n" + string(rs[from:to])
	if from > 0 || to < len(rs) {
		out += fmt.Sprintf("\n[characters %d to %d of %d", from, to, len(rs))
		if to < len(rs) {
			out += "; " + fmt.Sprintf(next, to)
		}
		out += "]"
	}
	return out, nil
}

// aroundCut is how much of each message the conversation around a hit shows.
const aroundCut = 300

// messagesAround shows the conversation around one message: up to n chat messages (the user's and the agent's
// answers, not tool steps) on each side, each shortened, with ids so any of them can be read whole.
func (a *App) messagesAround(id int64, n int) (string, error) {
	mid := a.q(`SELECT id, role, tool_name, content, created_at FROM messages WHERE id=?`, id)
	if len(mid) == 0 {
		return "", fmt.Errorf("there is no message #%d", id)
	}
	const chat = `role IN ('user','assistant') AND content != '' AND channel != 'mindwire'`
	before := a.q(`SELECT id, role, tool_name, content, created_at FROM messages WHERE id < ? AND `+chat+` ORDER BY id DESC LIMIT ?`, id, n)
	after := a.q(`SELECT id, role, tool_name, content, created_at FROM messages WHERE id > ? AND `+chat+` ORDER BY id LIMIT ?`, id, n)
	var sb strings.Builder
	line := func(m map[string]any, mark string) {
		who := fmt.Sprint(m["role"])
		if who == "tool" {
			who = "tool " + fmt.Sprint(m["tool_name"])
		}
		text := fmt.Sprint(m["content"])
		fmt.Fprintf(&sb, "%smsg %v [%v] %s: %s", mark, m["id"], m["created_at"], who, oneLine(text, aroundCut))
		if l := len([]rune(text)); l > aroundCut {
			fmt.Fprintf(&sb, " [%d characters: search_history message_id=%v]", l, m["id"])
		}
		sb.WriteString("\n")
	}
	for i := len(before) - 1; i >= 0; i-- {
		line(before[i], "  ")
	}
	line(mid[0], "→ ")
	for _, m := range after {
		line(m, "  ")
	}
	return sb.String(), nil
}
