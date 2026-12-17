package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTG stands in for Telegram: it records every call the bot makes and answers "ok".
type fakeTG struct {
	mu    sync.Mutex
	calls []map[string]any
}

func newFakeTG(t *testing.T) *fakeTG {
	t.Helper()
	f := &fakeTG{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/file/") {
			fmt.Fprint(w, "notes kept in a file")
			return
		}
		p := map[string]any{}
		json.NewDecoder(r.Body).Decode(&p)
		p["_method"] = path.Base(r.URL.Path)
		f.mu.Lock()
		f.calls = append(f.calls, p)
		n := len(f.calls)
		f.mu.Unlock()
		var result any = true
		switch p["_method"] {
		case "sendMessage":
			result = map[string]any{"message_id": n}
		case "getFile":
			result = map[string]any{"file_path": fmt.Sprintf("documents/%v.txt", p["file_id"])}
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	}))
	api, gap, wait := tgAPI, tgGap, tgAlbumWait
	tgAPI, tgGap, tgAlbumWait = srv.URL, time.Millisecond, 150*time.Millisecond
	t.Cleanup(func() {
		tgAPI, tgGap, tgAlbumWait = api, gap, wait
		srv.Close()
	})
	return f
}

// sent gives the calls of one method to one chat, each as JSON text (the message, its buttons and all).
func (f *fakeTG) sent(method string, chat int64) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		id, _ := c["chat_id"].(float64)
		if c["_method"] == method && (chat == 0 || int64(id) == chat) {
			b, _ := json.Marshal(c)
			out = append(out, string(b))
		}
	}
	return out
}

func (f *fakeTG) last(method string, chat int64) string {
	if s := f.sent(method, chat); len(s) > 0 {
		return s[len(s)-1]
	}
	return ""
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// feed hands the bot an update the way Telegram writes it.
func feed(t *testing.T, a *App, js string) {
	t.Helper()
	var u tgUpdate
	if err := json.Unmarshal([]byte(js), &u); err != nil {
		t.Fatal(err)
	}
	a.tgIncoming(u)
}

func say(t *testing.T, a *App, chat int64, text string) {
	t.Helper()
	b, _ := json.Marshal(text)
	feed(t, a, fmt.Sprintf(`{"message":{"message_id":1,"text":%s,"chat":{"id":%d},"from":{"first_name":"Tester","username":"tester"}}}`, b, chat))
}

// tap presses a button under the bot's message number msg and waits until the bot has answered the tap.
func tap(t *testing.T, a *App, f *fakeTG, chat, msg int64, data string) {
	t.Helper()
	before := len(f.sent("answerCallbackQuery", 0))
	feed(t, a, fmt.Sprintf(`{"callback_query":{"id":"cb","data":%q,"message":{"message_id":%d,"chat":{"id":%d}}}}`, data, msg, chat))
	waitFor(t, "an answer to the tap on "+data, func() bool { return len(f.sent("answerCallbackQuery", 0)) > before })
	time.Sleep(30 * time.Millisecond) // the message is redrawn right after
}

func tgTestApp(t *testing.T, chat http.HandlerFunc) (*App, *fakeTG) {
	t.Helper()
	f := newFakeTG(t)
	a := newTestApp(t, chat)
	a.setSetting("tg_allowed", `{"7":"Tester"}`)
	a.tgs.Bot = "@testbot"
	return a, f
}

func TestTelegramCommandsAndButtons(t *testing.T) {
	a, f := tgTestApp(t, nil)

	say(t, a, 7, "/help")
	waitFor(t, "the help text", func() bool { return strings.Contains(f.last("sendMessage", 7), "/model") })
	n := len(f.sent("sendMessage", 7))
	say(t, a, 7, "/status@otherbot") // meant for another bot in the group
	time.Sleep(80 * time.Millisecond)
	if len(f.sent("sendMessage", 7)) != n {
		t.Fatal("answered a command addressed to another bot")
	}
	say(t, a, 7, "/status@TestBot")
	waitFor(t, "the status", func() bool { return strings.Contains(f.last("sendMessage", 7), "Idle") })

	// thinking level: buttons for the usual three, and a tap sets it
	say(t, a, 7, "/think")
	waitFor(t, "the thinking menu", func() bool { return strings.Contains(f.last("sendMessage", 7), `"t:high"`) })
	tap(t, a, f, 7, 3, "t:high")
	if got := a.setup().Agent.Effort; got != "high" {
		t.Fatalf("thinking level after the tap: %q", got)
	}
	if e := f.last("editMessageText", 7); !strings.Contains(e, "✓ high") {
		t.Fatalf("the menu was not redrawn with the new level: %s", e)
	}
	tap(t, a, f, 7, 3, "t:extreme") // not a level of this model
	if got := a.setup().Agent.Effort; got != "high" {
		t.Fatalf("an unknown level was taken: %q", got)
	}

	// model: one button per chat model, the current one ticked
	say(t, a, 7, "/model")
	waitFor(t, "the model menu", func() bool { return strings.Contains(f.last("sendMessage", 7), `"m:0"`) })
	if m := f.last("sendMessage", 7); !strings.Contains(m, "✓ chat") {
		t.Fatalf("the current model is not ticked: %s", m)
	}
	tap(t, a, f, 7, 4, "m:0")
	tap(t, a, f, 7, 4, "m:9")
	if a.setup().Agent.Effort != "high" || !a.use("agent").OK {
		t.Fatal("choosing a model lost the thinking level or the model")
	}

	// reminders: pause, then delete after a second tap
	id, err := a.addSchedule(Schedule{Title: "Water the plants", Note: "say it is time", At: time.Now().Add(time.Hour), By: "user"})
	if err != nil {
		t.Fatal(err)
	}
	say(t, a, 7, "/tasks")
	waitFor(t, "the reminders", func() bool { return strings.Contains(f.last("sendMessage", 7), "Water the plants") })
	on := func() (n int) {
		if a.db.QueryRow(`SELECT enabled FROM schedules WHERE id=?`, id).Scan(&n) != nil {
			return -1
		}
		return
	}
	tap(t, a, f, 7, 5, fmt.Sprintf("rp:%d", id))
	if on() != 0 {
		t.Fatal("the reminder was not paused")
	}
	if e := f.last("editMessageText", 7); !strings.Contains(e, "Resume") {
		t.Fatalf("the list does not offer to resume: %s", e)
	}
	tap(t, a, f, 7, 5, fmt.Sprintf("rd:%d", id))
	if on() == -1 {
		t.Fatal("deleted on the first tap, without asking")
	}
	if e := f.last("editMessageText", 7); !strings.Contains(e, fmt.Sprintf(`"rx:%d"`, id)) {
		t.Fatalf("no question before deleting: %s", e)
	}
	tap(t, a, f, 7, 5, fmt.Sprintf("rx:%d", id))
	if on() != -1 {
		t.Fatal("the reminder was not deleted")
	}

	// memory and usage
	if _, _, err := a.mem.AddNode(t.Context(), NewNode{Kind: "fact", Title: "Router password", Body: "The wifi router password is on the sticker under it.", By: "user"}); err != nil {
		t.Fatal(err)
	}
	say(t, a, 7, "/memory wifi router password")
	waitFor(t, "the memory answer", func() bool { return strings.Contains(f.last("sendMessage", 7), "Router password") })
	say(t, a, 7, "/stats")
	waitFor(t, "the usage", func() bool { return strings.Contains(f.last("sendMessage", 7), "Last 7 days") })

	// a tap from a chat that is not approved does nothing
	tap(t, a, f, 99, 1, "t:low")
	if got := a.setup().Agent.Effort; got != "high" {
		t.Fatalf("a chat that is not approved changed the thinking level to %q", got)
	}
}

func TestTelegramApprovalByButton(t *testing.T) {
	a, f := tgTestApp(t, nil)
	say(t, a, 99, "hello, let me in")
	waitFor(t, "the question to the approved chat", func() bool { return strings.Contains(f.last("sendMessage", 7), `"ok:99"`) })
	if !strings.Contains(f.last("sendMessage", 99), "not approved") {
		t.Fatalf("the new chat was not told to wait: %s", f.last("sendMessage", 99))
	}
	if a.tgPending()["99"] != "Tester @tester" {
		t.Fatalf("waiting list: %v", a.tgPending())
	}
	if len(a.q(`SELECT id FROM runs`)) != 0 {
		t.Fatal("a chat that is not approved reached the agent")
	}
	asked := len(f.sent("sendMessage", 7))
	say(t, a, 99, "hello again")
	waitFor(t, "the second notice", func() bool { return len(f.sent("sendMessage", 99)) == 2 })
	time.Sleep(50 * time.Millisecond)
	if len(f.sent("sendMessage", 7)) != asked {
		t.Fatal("the approved chat was asked twice about the same chat")
	}

	tap(t, a, f, 99, 1, "ok:99") // the stranger cannot approve itself
	if _, ok := a.tgAllowed()["99"]; ok {
		t.Fatal("a chat approved itself")
	}
	tap(t, a, f, 7, 2, "ok:99")
	if _, ok := a.tgAllowed()["99"]; !ok || len(a.tgPending()) != 0 {
		t.Fatalf("after Approve: allowed %v, waiting %v", a.tgAllowed(), a.tgPending())
	}
	waitFor(t, "the welcome", func() bool { return strings.Contains(f.last("sendMessage", 99), "Approved") })
	if e := f.last("editMessageText", 7); !strings.Contains(e, "Approved") || strings.Contains(e, "ok:99") {
		t.Fatalf("the question still has its buttons: %s", e)
	}

	say(t, a, 55, "me too")
	waitFor(t, "the second question", func() bool { return strings.Contains(f.last("sendMessage", 7), `"no:55"`) })
	tap(t, a, f, 7, 9, "no:55")
	if _, ok := a.tgAllowed()["55"]; ok || len(a.tgPending()) != 0 {
		t.Fatalf("after Deny: allowed %v, waiting %v", a.tgAllowed(), a.tgPending())
	}
}

// Photos or files sent together arrive as separate messages: they become one task with all of them.
func TestTelegramAlbumIsOneTask(t *testing.T) {
	a, f := tgTestApp(t, nil)
	for i, caption := range []string{"compare these notes", "", ""} {
		feed(t, a, fmt.Sprintf(`{"message":{"message_id":%d,"media_group_id":"g1","caption":%q,"chat":{"id":7},
			"document":{"file_id":"f%d","file_name":"notes%d.txt","mime_type":"text/plain"}}}`, i+1, caption, i, i))
	}
	waitFor(t, "the answer", func() bool {
		return strings.Contains(f.last("sendMessage", 7), "ok") && len(a.q(`SELECT id FROM runs WHERE status!='running'`)) > 0
	})
	time.Sleep(300 * time.Millisecond)
	runs := a.q(`SELECT id, prompt FROM runs`)
	if len(runs) != 1 {
		t.Fatalf("an album of three files made %d tasks, want 1", len(runs))
	}
	if p := fmt.Sprint(runs[0]["prompt"]); !strings.Contains(p, "compare these notes") {
		t.Fatalf("the caption is missing from the task: %q", p)
	}
	var files int
	a.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE run_id=? AND direction='in'`, runs[0]["id"]).Scan(&files)
	if files != 3 {
		t.Fatalf("the task has %d of the 3 files", files)
	}
}

func TestTelegramReplyAndLocation(t *testing.T) {
	a, f := tgTestApp(t, nil)
	feed(t, a, `{"message":{"message_id":5,"text":"why did that happen?","chat":{"id":7},
		"reply_to_message":{"message_id":2,"text":"The build failed at step 3.\nSee the log.","chat":{"id":7},"from":{"is_bot":true}}}}`)
	waitFor(t, "the first task", func() bool { return len(a.q(`SELECT id FROM runs WHERE status!='running'`)) == 1 })
	p := fmt.Sprint(a.q(`SELECT prompt FROM runs`)[0]["prompt"])
	if !strings.Contains(p, "replying to your earlier message") || !strings.Contains(p, "> The build failed at step 3.\n> See the log.") || !strings.HasSuffix(p, "why did that happen?") {
		t.Fatalf("the earlier message is not in the task: %q", p)
	}

	feed(t, a, `{"message":{"message_id":6,"chat":{"id":7},"location":{"latitude":52.52,"longitude":13.405},"venue":{"title":"Cafe","address":"Main St 1"}}}`)
	waitFor(t, "the second task", func() bool { return len(a.q(`SELECT id FROM runs WHERE status!='running'`)) == 2 })
	p = fmt.Sprint(a.q(`SELECT prompt FROM runs ORDER BY id DESC`)[0]["prompt"])
	if !strings.Contains(p, "latitude 52.52") || !strings.Contains(p, "Cafe, Main St 1") {
		t.Fatalf("the location is not in the task: %q", p)
	}
	waitFor(t, "both answers", func() bool { return len(f.sent("deleteMessage", 7)) == 2 })

	// "/code" stays in front, also when the command names the bot
	if got := tgWithQuote("/code fix it", "old text", false); !strings.HasPrefix(got, "/code [The user is replying to an earlier message:]\n> old text") || !strings.HasSuffix(got, "fix it") {
		t.Fatalf("coding mode with a reply: %q", got)
	}
	for in, want := range map[string][3]any{
		"/code@testbot fix it": {"code", " fix it", true}, "/new": {"new", "", true}, "/usr/bin/go is missing": {"", "", false},
		"/stats@other": {"stats", "", false}, "plain words": {"", "", false}, "/Think\nnow": {"think", "\nnow", true},
	} {
		name, rest, mine := tgParseCommand(in, "@testbot")
		if name != want[0] || rest != want[1] || mine != want[2] {
			t.Errorf("tgParseCommand(%q) = %q, %q, %v; want %v", in, name, rest, mine, want)
		}
	}
}

// The progress message has a Stop button, and a tap on it stops the task.
func TestTelegramStopButton(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	a, f := tgTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select { // the model never answers
		case <-r.Context().Done():
		case <-release:
		}
	})
	t.Cleanup(func() { close(release) })
	say(t, a, 7, "do something that takes for ever")
	<-started
	waitFor(t, "the progress message", func() bool { return strings.Contains(f.last("sendMessage", 7), `"stop"`) })
	tap(t, a, f, 7, 1, "stop")
	waitFor(t, "the task to end", func() bool {
		_, running := a.tgRuns.Load(int64(7))
		return !running && len(f.sent("deleteMessage", 7)) == 1
	})
	if n := len(a.q(`SELECT id FROM runs WHERE status='running'`)); n != 0 {
		t.Fatalf("%d task still running after Stop", n)
	}
	tap(t, a, f, 7, 1, "stop") // a second tap, on a button that is still on screen somewhere
	if !strings.Contains(f.last("answerCallbackQuery", 0), "Nothing is running") {
		t.Fatalf("a tap with nothing running: %s", f.last("answerCallbackQuery", 0))
	}
}
