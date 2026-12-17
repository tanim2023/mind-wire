package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// A long list is sent one page at a time, with the count of all rows, and a page past the end shows the last one.
func TestListsComeInPages(t *testing.T) {
	app := newTestApp(t, nil)
	for i := 1; i <= 120; i++ {
		ch := "web"
		if i%3 == 0 {
			ch = "mindwire"
		}
		if _, err := app.db.Exec(`INSERT INTO runs(id, channel, prompt, started_at) VALUES(?,?,?,?)`, i, ch, "p", now()); err != nil {
			t.Fatal(err)
		}
	}
	type page struct {
		Rows  []map[string]any `json:"rows"`
		Total int              `json:"total"`
		Page  int              `json:"page"`
		More  bool             `json:"more"`
	}
	get := func(p, size int, where string, args ...any) page {
		w := httptest.NewRecorder()
		writeJSON(w, app.paged(p, size, `SELECT id FROM runs`, where, "id DESC", args...))
		var out page
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err, w.Body.String())
		}
		return out
	}
	first := get(1, 50, "1=1")
	if first.Total != 120 || len(first.Rows) != 50 || !first.More || first.Rows[0]["id"] != float64(120) {
		t.Fatalf("first page: total %d, %d rows, more %v, first id %v", first.Total, len(first.Rows), first.More, first.Rows[0]["id"])
	}
	last := get(3, 50, "1=1")
	if len(last.Rows) != 20 || last.More || last.Rows[19]["id"] != float64(1) {
		t.Fatalf("last page: %d rows, more %v", len(last.Rows), last.More)
	}
	past := get(9, 50, "1=1")
	if past.Page != 3 || len(past.Rows) != 20 {
		t.Fatalf("a page past the end should show the last page, got page %d with %d rows", past.Page, len(past.Rows))
	}
	mw := get(1, 50, "channel=?", "mindwire")
	if mw.Total != 40 || len(mw.Rows) != 40 || mw.More {
		t.Fatalf("filtered: total %d, %d rows, more %v", mw.Total, len(mw.Rows), mw.More)
	}
	if e := get(1, 50, "channel=?", "nothing"); e.Total != 0 || len(e.Rows) != 0 || e.Page != 1 || e.More {
		t.Fatalf("empty: %+v", e)
	}
}

// The chat window opens on the current conversation; what came before is sent only when asked for, with a line
// where each conversation began.
func TestHistoryStopsAtANewConversation(t *testing.T) {
	app := newTestApp(t, nil)
	say := func(channel string) {
		res, _ := app.db.Exec(`INSERT INTO runs(channel, prompt, started_at) VALUES(?,?,?)`, channel, "p", now())
		run, _ := res.LastInsertId()
		app.db.Exec(`INSERT INTO messages(run_id, channel, role, content, created_at) VALUES(?,?,'user','q',?)`, run, channel, now())
		app.db.Exec(`INSERT INTO messages(run_id, channel, role, content, is_final, created_at) VALUES(?,?,'assistant','a',1,?)`, run, channel, now())
	}
	ids := func(h map[string]any) (out []int64) {
		for _, m := range h["messages"].([]map[string]any) {
			out = append(out, m["id"].(int64))
		}
		return
	}
	for i := 0; i < 7; i++ { // messages 1-14
		say("web")
	}
	if h := app.history(1<<62, 10, false); len(ids(h)) != 10 || h["more"] != true || h["earlier"] != false {
		t.Fatalf("before any new conversation: %v more=%v earlier=%v", ids(h), h["more"], h["earlier"])
	}
	app.newConversation("telegram") // the web page and Telegram are one conversation: a start on one is a start on both
	if h := app.history(1<<62, 10, false); len(ids(h)) != 0 || h["earlier"] != true || app.setting("fresh_web", "") != "14" {
		t.Fatalf("after a Telegram start: %v fresh_web=%s", ids(h), app.setting("fresh_web", ""))
	}
	if start := app.newConversation("web"); start != 14 {
		t.Fatalf("start = %d", start)
	}
	h := app.history(1<<62, 10, false)
	if len(ids(h)) != 0 || h["more"] != false || h["earlier"] != true || h["start"] != int64(14) {
		t.Fatalf("a new conversation shows an empty window with earlier messages on request: %v", h)
	}
	say("web") // 15, 16
	say("telegram")
	// what was said on the web page is in front of the agent when the next message comes from Telegram, and the other way round
	res, _ := app.db.Exec(`INSERT INTO runs(channel, prompt, started_at) VALUES('web','p',?)`, now())
	next, _ := res.LastInsertId()
	app.conf().HistoryExchanges = 2
	if ex := app.lastExchanges(&Run{ID: next, Channel: "web"}); len(ex) != 4 {
		t.Fatalf("the last exchanges of both channels, and none from before the new conversation: %d", len(ex))
	}
	app.db.Exec(`DELETE FROM runs WHERE id=?`, next)
	app.db.Exec(`DELETE FROM messages WHERE id>16`)
	h = app.history(1<<62, 10, false)
	if got := ids(h); len(got) != 2 || got[0] != 15 || len(h["starts"].([]map[string]any)) != 0 {
		t.Fatalf("the window holds only the new conversation, and its own start is not in it: %v %v", got, h["starts"])
	}
	h = app.history(15, 10, true)
	starts := h["starts"].([]map[string]any)
	if got := ids(h); len(got) != 10 || got[9] != 14 || h["more"] != true || len(starts) != 2 || starts[1]["channel"] != "web" || starts[1]["after_msg"] != int64(14) {
		t.Fatalf("earlier messages come with the line where the conversation began: %v more=%v starts=%v", got, h["more"], starts)
	}
	if h = app.history(5, 10, true); len(ids(h)) != 4 || h["more"] != false || len(h["starts"].([]map[string]any)) != 0 {
		t.Fatalf("the oldest page: %v", h)
	}
}

// Mind-wire is shown a short view of a run, but nothing is out of its reach: a long step keeps its start and its
// end, and read_message gives any step or message whole, a page at a time.
func TestMindwireCanReadEverything(t *testing.T) {
	app := newTestApp(t, nil)
	ctx := context.Background()
	r := app.startRun("web", "do it", "agent")
	app.saveMsg(r, "user", "do it", msgOpt{ok: true})
	long := "START " + strings.Repeat("x", 30000) + " the real error is at the END"
	for i := 0; i < 30; i++ {
		app.saveMsg(r, "tool", long, msgOpt{toolName: "bash", toolArgs: `{"command":"make"}`, ok: i != 29})
	}
	app.saveMsg(r, "assistant", "all done", msgOpt{ok: true, final: true})
	mw := &Run{Channel: "mindwire", By: "mindwire"}
	call := func(tool, args string) string {
		out, ok, _ := app.Execute(ctx, mw, tool, args, mindwireTools)
		if !ok {
			t.Fatalf("%s %s: %s", tool, args, out)
		}
		return out
	}
	page := call("read_run", fmt.Sprintf(`{"run_id":%d}`, r.ID))
	if !strings.Contains(page, "the user wrote: do it") || !strings.Contains(page, "the real error is at the END") || !strings.Contains(page, "read_run with from=") {
		t.Fatalf("the first page shows the start of the run, the end of each result, and how to go on: %.300s", page)
	}
	if len(page) > codingResultMax {
		t.Fatalf("a page of %d characters would be cut before mind-wire sees it", len(page))
	}
	last := call("read_run", fmt.Sprintf(`{"run_id":%d,"from":31}`, r.ID))
	if !strings.Contains(last, "bash FAILED") || !strings.Contains(last, "the agent's answer: all done") || strings.Contains(last, "more steps") {
		t.Fatalf("the last steps: %.300s", last)
	}
	var id int64
	app.db.QueryRow(`SELECT MAX(id) FROM messages WHERE run_id=? AND role='tool'`, r.ID).Scan(&id)
	first := call("read_message", fmt.Sprintf(`{"id":%d}`, id))
	if !strings.Contains(first, `args: {"command":"make"}`) || !strings.Contains(first, fmt.Sprintf("from=%d", mwPageMax)) {
		t.Fatalf("a whole step, with the way to its next page: %.200s ... %s", first, first[len(first)-120:])
	}
	if end := call("read_message", fmt.Sprintf(`{"id":%d,"from":24000}`, id)); !strings.HasSuffix(strings.TrimSpace(end[:strings.LastIndex(end, "\n[")]), "at the END") {
		t.Fatalf("the last page ends where the message ends: %s", end[len(end)-200:])
	}
}
