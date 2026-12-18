package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// serveForShell starts the agent's own API and points the agent's shell at it, as at a real start: the mw
// commands that need the running program (view, history, remind) find it through MW_URL.
func serveForShell(t *testing.T, a *App) {
	t.Helper()
	c := *a.conf()
	c.Listen = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	a.base = &c
	a.cfgp.Store(&c)
	ln, err := net.Listen("tcp", c.Listen)
	if err != nil {
		t.Fatal(err)
	}
	a.serveWeb(ln)
	t.Cleanup(func() { a.srvMu.Lock(); a.srv.Close(); a.srvMu.Unlock() })
	saved := cmdEnvNow.Load()
	t.Cleanup(func() { cmdEnvNow.Store(saved) })
	a.setCmdEnv()
}

// Reminders and the chat history are commands in the agent's shell, not tools: the model is sent four tool
// definitions, and a call by an old name says where the tool went.
func TestHistoryAndRemindersAreShellCommands(t *testing.T) {
	a := newTestApp(t, nil)
	if got := strings.Join(agentTools, ","); got != "search_memory,add_memory,update_memory,bash" {
		t.Fatalf("the agent's tools: %s", got)
	}
	r := a.startRun("web", "remind me", "agent")
	defer a.finishRun(r, "ok", nil)
	for old, cmd := range map[string]string{"reminder": "mw remind", "search_history": "mw history", "keyword_search": "mw history"} {
		out, ok, _ := a.Execute(r.ctx, r, old, `{"action":"list"}`, agentTools)
		if ok || !strings.Contains(out, cmd) {
			t.Errorf("a call of %s should point to %s: %s", old, cmd, out)
		}
	}
	for _, body := range []string{historySkillBody, remindSkillBody, viewSkillBody} {
		if n := len([]rune(body)); n >= 700 {
			t.Errorf("a skill of %d characters is not shown whole in a context: %s", n, clip(body, 40))
		}
	}
	// a database from before the commands gets each skill once
	for i := 0; i < 2; i++ {
		a.laterSkill("skill_remind", remindSkillTitle, remindSkillBody)
	}
	var n int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE kind='skill' AND title=?`, remindSkillTitle).Scan(&n)
	if n != 1 {
		t.Fatalf("the reminder skill is there %d times", n)
	}
}

func TestRemindCommand(t *testing.T) {
	a := newTestApp(t, nil)
	run := func(stdin string, args ...string) string {
		t.Helper()
		out, err := a.mwCommand("remind", args, stdin)
		if err != nil {
			return "error: " + err.Error()
		}
		return out
	}
	row := func(id int) map[string]any {
		rows := a.q(`SELECT * FROM schedules WHERE id=?`, id)
		if len(rows) != 1 {
			t.Fatalf("no reminder #%d", id)
		}
		return rows[0]
	}
	if out := run(""); !strings.Contains(out, "mw remind add") || strings.Contains(out, "--model") {
		t.Fatalf("the usage: %s", out)
	}
	if out := run("", "add", "--in", "2h", "--title", "Plants", "water", "the", "plants"); !strings.Contains(out, "reminder #1 set") {
		t.Fatal(out)
	}
	s := row(1)
	next, _ := time.Parse(tsLayout, fmt.Sprint(s["next_run"]))
	if d := time.Until(next); d < 119*time.Minute || d > 121*time.Minute || s["prompt"] != "water the plants" || s["title"] != "Plants" || s["created_by"] != "agent" {
		t.Fatalf("stored: in %v, %v", d, s)
	}
	// a date and a time typed without quotes, a rhythm in words, and the note in a heredoc
	at := time.Now().Add(48 * time.Hour).Format("2006-01-02")
	if out := run("check the rate\nand tell me\n", "add", "--at", at, "09:30", "--every=daily", "--times", "3"); !strings.Contains(out, "reminder #2 set") || !strings.Contains(out, "09:30") {
		t.Fatal(out)
	}
	if s = row(2); s["repeat_minutes"] != int64(1440) || s["max_runs"] != int64(3) || s["prompt"] != "check the rate\nand tell me" {
		t.Fatalf("stored: %v", s)
	}
	for args, want := range map[string]string{
		"add|say hello":                  "say when",
		"add|--in|soon|say hello":        "not a number of minutes",
		"add|--in|30":                    "a note is required",
		"add|--in|30|--colour|red|hello": "there is no option --colour",
		"cancel|99":                      "there is no reminder #99",
		"snooze|1":                       "the commands are add, list and cancel",
	} {
		if out := run("", strings.Split(args, "|")...); !strings.HasPrefix(out, "error: ") || !strings.Contains(out, want) {
			t.Errorf("%s: want an error with %q, got: %s", args, want, out)
		}
	}
	if out := run("", "list"); !strings.Contains(out, "#1 [active] Plants") || !strings.Contains(out, "every 1440 min") {
		t.Fatalf("the list: %s", out)
	}
	if out := run("", "cancel", "1"); !strings.Contains(out, "reminder #1 cancelled") || row(1)["enabled"] != int64(0) {
		t.Fatalf("cancel: %s", out)
	}
}

func TestHistoryCommand(t *testing.T) {
	a := newTestApp(t, nil)
	add := func(role, content string) int64 {
		res, err := a.db.Exec(`INSERT INTO messages(run_id, channel, role, content, created_at) VALUES(0,'web',?,?,?)`, role, content, now())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	q := add("user", "what is the wifi password")
	add("assistant", "It is on the router sticker.")
	long := add("assistant", "The guest network: "+strings.Repeat("y", mwPageMax)+"TAIL")
	r := a.startRun("web", "what was the wifi password again", "agent") // a search leaves out the task that is asking
	a.cur.Store(r)
	defer a.finishRun(r, "ok", nil)
	run := func(args ...string) string {
		t.Helper()
		out, err := a.mwCommand("history", args, "")
		if err != nil {
			return "error: " + err.Error()
		}
		return out
	}
	if out := run(); !strings.Contains(out, "mw history KEYWORDS") {
		t.Fatalf("the usage: %s", out)
	}
	if out := run("wifi", "password"); !strings.Contains(out, fmt.Sprintf("msg %d ", q)) || !strings.Contains(out, "mw history --id ID") {
		t.Fatalf("a search: %s", out)
	}
	if out := run("-n", "1", "router"); strings.Count(out, "\nmsg ")+strings.Count(out[:4], "msg ") != 1 {
		t.Fatalf("one hit was asked for: %s", out)
	}
	next := fmt.Sprintf("mw history --id %d --from %d", long, mwPageMax)
	if out := run("--id", fmt.Sprint(long)); strings.Contains(out, "TAIL") || !strings.Contains(out, next) {
		t.Fatalf("a long message should come in pages, ending with %q", next)
	}
	if out := run("--id", fmt.Sprint(long), "--from", fmt.Sprint(mwPageMax)); !strings.Contains(out, "TAIL") {
		t.Fatalf("the next page: %s", out)
	}
	if out := run(fmt.Sprintf("--around=%d", long), "-n", "2"); !strings.Contains(out, "wifi password") || !strings.Contains(out, fmt.Sprintf("→ msg %d", long)) {
		t.Fatalf("around: %s", out)
	}
	if out := run("zebra"); out != "no matching history" {
		t.Fatalf("no hit: %s", out)
	}
}

// From the agent's real shell: the command reaches the running program, and the reminder belongs to the agent.
func TestRemindAndHistoryFromTheAgentsShell(t *testing.T) {
	a := newTestApp(t, nil)
	if _, err := a.shell(); err != nil {
		t.Skip("no POSIX shell on this machine")
	}
	serveForShell(t, a)
	a.db.Exec(`INSERT INTO messages(run_id, channel, role, content, created_at) VALUES(0,'web','user','the boiler code is 4471',?)`, now())
	ctx := context.Background()
	r := a.startRun("web", "set a reminder", "agent")
	a.cur.Store(r)
	defer a.finishRun(r, "ok", nil)
	bash := func(command string) string {
		args, _ := json.Marshal(map[string]string{"command": command, "name": "test"})
		out, _, _ := a.Execute(ctx, r, "bash", string(args), agentTools)
		return out
	}
	if out := bash(`mw remind add --in 45 --title "Boiler" "check the boiler's pressure & say \"done\""`); !strings.Contains(out, "reminder #1 set") {
		t.Fatalf("mw remind add: %s", out)
	}
	var note, by string
	a.db.QueryRow(`SELECT prompt, created_by FROM schedules WHERE id=1`).Scan(&note, &by)
	if note != `check the boiler's pressure & say "done"` || by != "agent" {
		t.Fatalf("stored note %q by %q", note, by)
	}
	if out := bash("mw remind add --in 1d <<'MW'\nfirst line\nsecond $HOME line\nMW"); !strings.Contains(out, "reminder #2 set") {
		t.Fatalf("a note in a heredoc: %s", out)
	}
	a.db.QueryRow(`SELECT prompt FROM schedules WHERE id=2`).Scan(&note)
	if note != "first line\nsecond $HOME line" {
		t.Fatalf("the heredoc note: %q", note)
	}
	if out := bash("mw remind list && mw remind cancel 2 && mw history boiler code"); !strings.Contains(out, "#1 [active] Boiler") || !strings.Contains(out, "reminder #2 cancelled") || !strings.Contains(out, "4471") {
		t.Fatalf("list, cancel and history: %s", out)
	}
	if out := bash("mw remind cancel 99"); !strings.Contains(out, "mw remind: there is no reminder #99") {
		t.Fatalf("an error must be readable: %s", out)
	}
	if out := bash("mw remind --help && mw help history && mw reminder -h"); strings.Count(out, "mw remind add (--in MINUTES") != 2 || !strings.Contains(out, "mw history --around ID") {
		t.Fatalf("help for the commands the running program answers: %s", out)
	}
}

// Every mw command is named in the agent's instructions, so that it never says it cannot do one of them, and
// each has its own help.
func TestEveryMwCommandIsNamedAndHasHelp(t *testing.T) {
	a := newTestApp(t, nil)
	prompt := a.agentPrompt()
	for _, cmd := range []string{"read", "search", "files", "edit", "write", "view", "history", "remind"} {
		if !strings.Contains(prompt, "mw "+cmd) {
			t.Errorf("the agent's instructions do not name mw %s", cmd)
		}
		if !strings.Contains(mwHelp, "\nmw "+cmd+" ") {
			t.Errorf("mw help does not show mw %s", cmd)
		}
	}
	help := func(args ...string) string {
		var sb strings.Builder
		if code := mwMain(args, strings.NewReader(""), &sb); code != 0 {
			t.Errorf("mw %v ended with %d", args, code)
		}
		return sb.String()
	}
	if out := help("--help"); out != mwHelp || help() != mwHelp || help("help") != mwHelp {
		t.Fatalf("mw --help: %s", out)
	}
	for _, args := range [][]string{{"edit", "--help"}, {"help", "edit"}, {"edit", "-h"}} {
		if out := help(args...); !strings.Contains(out, "<<<<<<< SEARCH") || strings.Contains(out, "mw read FILE") || strings.Contains(out, "mw write [") {
			t.Fatalf("mw %v should show the edit command alone: %s", args, out)
		}
	}
	if out := help("look", "--help"); !strings.HasPrefix(out, "mw view FILE") || strings.Contains(out, "mw history") {
		t.Fatalf("help for a command called by another name: %s", out)
	}
}
