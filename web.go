package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/*
var webFS embed.FS

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func readJSON(r *http.Request) map[string]any {
	m := map[string]any{}
	json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20)).Decode(&m)
	return m
}

// pageArgs reads ?page= (counted from 1) and ?size= (default 50, at most 200).
// ok is false when no page was asked for: the caller then answers with a plain list, as before.
func pageArgs(r *http.Request) (page, size int, ok bool) {
	p := r.URL.Query().Get("page")
	if p == "" {
		return 0, 0, false
	}
	page, _ = strconv.Atoi(p)
	size, _ = strconv.Atoi(r.URL.Query().Get("size"))
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 200 {
		size = 50
	}
	return page, size, true
}

// paged reads one page of a table: counts the matching rows, keeps the page inside them, and reads it.
// sel is everything before WHERE; where and args pick the rows; order sorts them.
func (a *App) paged(page, size int, sel, where, order string, args ...any) map[string]any {
	total := 0
	a.db.QueryRow(`SELECT COUNT(*) FROM (`+sel+` WHERE `+where+`)`, args...).Scan(&total)
	if last := max(1, (total+size-1)/size); page > last { // e.g. rows were deleted while the last page was open
		page = last
	}
	rows := a.q(sel+` WHERE `+where+` ORDER BY `+order+` LIMIT ? OFFSET ?`, append(args, size, (page-1)*size)...)
	return map[string]any{"rows": rows, "total": total, "page": page, "size": size, "more": page*size < total}
}

// graphViewMax is how many memories the graph view draws: the most recently changed ones.
const graphViewMax = "500"

// memKinds counts the memories of each kind, for the filter above the memory list.
func (a *App) memKinds() []map[string]any {
	return a.q(`SELECT kind, COUNT(*) n FROM nodes GROUP BY kind ORDER BY n DESC, kind`)
}

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

// serveWeb builds the routes and starts answering on the listener. The address can change later (relisten).
func (a *App) serveWeb(ln net.Listener) {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /", http.FileServer(http.FS(sub)))
	a.authRoutes(mux)

	// ---- chat ----
	mux.HandleFunc("POST /api/chat", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		text := strings.TrimSpace(sArg(m, "text"))
		var atts []int64
		if list, ok := m["attachments"].([]any); ok {
			for _, v := range list {
				if id, ok := toID(v); ok {
					atts = append(atts, id)
				}
			}
		}
		if text == "" && len(atts) == 0 {
			http.Error(w, "text or a file is required", 400)
			return
		}
		if cur, _ := a.interject("web", text, atts, 0); cur != nil { // the agent is working: it gets the message and carries on
			writeJSON(w, map[string]any{"run_id": cur.ID, "added": true})
			return
		}
		run := a.startRun("web", text, "agent", atts...)
		run.Coding, _ = m["coding"].(bool) // coding mode is asked for with each prompt, and ends with its task
		// reading aloud is on in the page: the answer is written for the ear
		if on, _ := m["spoken"].(bool); on && a.use("tts").OK {
			run.Spoken = true
		}
		go a.execRun(run, text)
		writeJSON(w, map[string]any{"run_id": run.ID})
	})
	// the shell commands the agent has running now, in front and in the background
	mux.HandleFunc("GET /api/terminals", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.termJSON()) })
	mux.HandleFunc("POST /api/terminals/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		if a.termStop(pathID(r)) == nil {
			http.Error(w, "that command is not running", 404)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/history", func(w http.ResponseWriter, r *http.Request) {
		// the page shows the newest messages and asks for older ones (before=<message id>) as the user scrolls up
		before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
		if before <= 0 {
			before = 1 << 62
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit < 1 || limit > 100 {
			limit = 10
		}
		out := a.history(before, limit, r.URL.Query().Get("cross") != "")
		// a task that is working right now: a page that was just (re)loaded picks it up and shows it live again
		if cur := a.cur.Load(); cur != nil && before == 1<<62 {
			out["running"] = map[string]any{"run": cur.ID, "channel": cur.Channel}
		}
		writeJSON(w, out)
	})
	// a new conversation: the window empties and the next prompt starts without the last exchange. Nothing is deleted.
	mux.HandleFunc("POST /api/conversation", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"ok": true, "start": a.newConversation("web")})
	})
	mux.HandleFunc("GET /api/run/{id}/memory", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.runMemory(pathID(r))) })
	mux.HandleFunc("GET /api/run/{id}/raw", func(w http.ResponseWriter, r *http.Request) {
		runs := a.q(`SELECT * FROM runs WHERE id=?`, pathID(r))
		if len(runs) == 0 {
			http.Error(w, "not found", 404)
			return
		}
		var req any
		if s := fmt.Sprint(runs[0]["raw_request"]); strings.HasPrefix(s, "{") {
			req = json.RawMessage(s)
		}
		delete(runs[0], "raw_request")
		writeJSON(w, map[string]any{"run": runs[0], "request": req, "steps": a.q(`SELECT id, role, content, thinking, tool_calls, tool_call_id, tool_name,
			tool_args, ok, is_final, duration_ms, prompt_tokens, completion_tokens, created_at FROM messages WHERE run_id=? AND role!='user' ORDER BY id`, pathID(r))})
	})
	mux.HandleFunc("GET /api/run/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		raw := sse(w)
		var mu sync.Mutex
		send := func(e Event) { mu.Lock(); raw(e); mu.Unlock() }
		if st := a.hub.get(pathID(r)); st != nil {
			// a run can be silent for minutes (a slow model, a long command): a ping keeps the connection open
			over := make(chan struct{})
			defer close(over)
			go func() {
				t := time.NewTicker(20 * time.Second)
				defer t.Stop()
				for {
					select {
					case <-over:
						return
					case <-t.C:
						send(Event{"type": "ping"})
					}
				}
			}()
			st.follow(r.Context(), send)
			return
		}
		// the run finished earlier: answer from the database
		for _, row := range a.q(`SELECT status, error, answer, duration_ms, prompt_tokens, completion_tokens, context_tokens, llm_calls, tool_calls, tool_errors, mem_writes, ctx_nodes, cost FROM runs WHERE id=?`, pathID(r)) {
			row["type"] = "done"
			send(row)
		}
	})
	mux.HandleFunc("POST /api/run/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		if st := a.hub.get(pathID(r)); st != nil {
			st.cancel()
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		send := sse(w)
		ch, unsub := a.hub.subscribe()
		defer unsub()
		send(Event{"type": "hello"})
		for {
			select {
			case e := <-ch:
				send(e)
			case <-time.After(25 * time.Second):
				send(Event{"type": "ping"})
			case <-r.Context().Done():
				return
			}
		}
	})
	// the mind-wire wake-up that is running now, or the last one: for the live window
	mux.HandleFunc("GET /api/mindwire", func(w http.ResponseWriter, r *http.Request) {
		a.mwMu.Lock()
		b := a.mwBatch
		a.mwMu.Unlock()
		var id int64
		var status string
		if b != nil {
			id, _ = b["run"].(int64)
		} else {
			a.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM runs WHERE channel='mindwire'`).Scan(&id)
		}
		a.db.QueryRow(`SELECT status FROM runs WHERE id=?`, id).Scan(&status)
		writeJSON(w, map[string]any{"run": id, "running": status == "running" && a.hub.get(id) != nil, "batch": b})
	})
	// The graph view draws the newest memories only, and only the connections among them: what it sends stays
	// the same size however large memory grows. total is how many memories there are in all.
	mux.HandleFunc("GET /api/graph", func(w http.ResponseWriter, r *http.Request) {
		const newest = `SELECT id FROM nodes WHERE kind!='working_state' ORDER BY updated_at DESC LIMIT ` + graphViewMax
		var total int
		a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE kind!='working_state'`).Scan(&total)
		writeJSON(w, map[string]any{
			"nodes": a.q(`SELECT id, kind, title, status, created_by, review, updated_at FROM nodes WHERE id IN (` + newest + `) ORDER BY updated_at DESC`),
			"edges": a.q(`WITH v AS (` + newest + `) SELECT src, dst, rel, created_by FROM edges WHERE src IN (SELECT id FROM v) AND dst IN (SELECT id FROM v)`),
			"total": total,
		})
	})

	// ---- schedules & backups ----
	mux.HandleFunc("GET /api/schedules", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, a.q(`SELECT * FROM schedules ORDER BY enabled DESC, next_run`))
	})
	mux.HandleFunc("POST /api/schedule", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		at, err := parseLocal(sArg(m, "run_at"))
		if err != nil {
			http.Error(w, "pick a date and time", 400)
			return
		}
		until, _ := parseLocal(sArg(m, "until"))
		if _, err := a.addSchedule(Schedule{Title: sArg(m, "title"), Note: sArg(m, "prompt"), At: at, RepeatMin: iArg(m, "repeat_minutes", 0),
			Until: until, Times: iArg(m, "times", 0), By: "user", Model: sArg(m, "model"), Effort: sArg(m, "effort")}); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/schedule/{id}", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		switch sArg(m, "action") {
		case "toggle":
			a.db.Exec(`UPDATE schedules SET enabled=1-enabled WHERE id=?`, pathID(r))
		case "model": // the model this reminder runs on; empty = the agent's own
			model, effort, err := a.pinModel(sArg(m, "model"), sArg(m, "effort"))
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			a.db.Exec(`UPDATE schedules SET model=?, effort=? WHERE id=?`, model, effort, pathID(r))
		case "delete":
			a.db.Exec(`DELETE FROM schedules WHERE id=?`, pathID(r))
		case "run":
			for _, sc := range a.q(`SELECT title, prompt FROM schedules WHERE id=?`, pathID(r)) {
				go a.runSchedule(pathID(r), fmt.Sprint(sc["title"]), fmt.Sprint(sc["prompt"]), false)
			}
		}
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/backups", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		files, _ := filepath.Glob(filepath.Join(a.conf().DataDir, "backups", "*"))
		for i := len(files) - 1; i >= 0; i-- {
			if info, err := os.Stat(files[i]); err == nil {
				out = append(out, map[string]any{"name": filepath.Base(files[i]), "size": info.Size(), "time": info.ModTime().UTC().Format(tsLayout)})
			}
		}
		dir, _ := filepath.Abs(filepath.Join(a.conf().DataDir, "backups"))
		writeJSON(w, map[string]any{"dir": dir, "keep": a.conf().BackupKeep, "files": out})
	})
	mux.HandleFunc("POST /api/backup", func(w http.ResponseWriter, r *http.Request) {
		f, err := a.backup()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, map[string]any{"file": f})
	})

	a.mediaRoutes(mux)

	// ---- runs & statistics ----
	mux.HandleFunc("GET /api/runs", func(w http.ResponseWriter, r *http.Request) {
		where, args := "1=1", []any{}
		if c := r.URL.Query().Get("channel"); c == "agent" {
			where = "channel!='mindwire'"
		} else if c != "" {
			where, args = "channel=?", []any{c}
		}
		sel := `SELECT id, channel, substr(prompt,1,200) prompt, status, error, model, started_at, duration_ms, llm_calls,
			prompt_tokens, completion_tokens, context_tokens, tool_calls, tool_errors, ctx_nodes, ctx_tools, mem_writes, cost, cached_tokens
			FROM runs`
		if page, size, ok := pageArgs(r); ok {
			writeJSON(w, a.paged(page, size, sel, where, "id DESC", args...))
			return
		}
		writeJSON(w, a.q(sel+` WHERE `+where+` ORDER BY id DESC LIMIT 100`, args...))
	})
	mux.HandleFunc("GET /api/run/{id}", func(w http.ResponseWriter, r *http.Request) {
		runs := a.q(`SELECT * FROM runs WHERE id=?`, pathID(r))
		if len(runs) == 0 {
			http.Error(w, "not found", 404)
			return
		}
		delete(runs[0], "raw_request")
		ctxNodes := []map[string]any{}
		if ids := fmt.Sprint(runs[0]["ctx_node_ids"]); ids != "" && ids != "<nil>" && !strings.ContainsAny(ids, "; ()") {
			ctxNodes = a.q(`SELECT id, kind, title FROM nodes WHERE id IN (` + ids + `)`)
		}
		writeJSON(w, map[string]any{"run": runs[0], "ctx_nodes": ctxNodes, "steps": a.q(`SELECT id, role, substr(content,1,6000) content, substr(thinking,1,3000) thinking,
			tool_name, substr(tool_args,1,3000) tool_args, tool_calls != '' AS has_calls, ok, is_final, duration_ms, prompt_tokens, completion_tokens, created_at
			FROM messages WHERE run_id=? ORDER BY id`, pathID(r))})
	})
	mux.HandleFunc("GET /api/stats", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.stats()) })
	// one read-only SQL statement over the memory graph; the agent reaches it from its shell
	graphQuery := func(w http.ResponseWriter, r *http.Request) {
		out, err := a.mem.Query(r.Context(), r.URL.Query().Get("q"))
		if err != nil {
			http.Error(w, "error: "+err.Error(), 400)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, out)
	}
	mux.HandleFunc("GET /api/graph/query", graphQuery)
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.health(r.Context())) })

	// ---- memory ----
	mux.HandleFunc("GET /api/memory", func(w http.ResponseWriter, r *http.Request) {
		q, kind := strings.TrimSpace(r.URL.Query().Get("q")), r.URL.Query().Get("kind")
		page, size, paging := pageArgs(r)
		if q != "" {
			// A search is ranked, not counted: ask for one more than this page needs, to learn whether another page follows.
			// The search itself returns at most 200 matches.
			const most = 200
			k := 30
			if paging {
				k = min(page*size+1, most)
			}
			nodes, _ := a.mem.Search(r.Context(), Find{Query: q, K: k, Kind: kind, Dead: true})
			out := []map[string]any{}
			for _, n := range nodes {
				out = append(out, map[string]any{"id": n.ID, "kind": n.Kind, "title": n.Title, "body": clip(n.Body, 300), "status": n.Status,
					"version": n.Version, "updated_at": n.UpdatedAt, "created_by": n.CreatedBy, "review": n.Review, "sim": n.Sim, "score": n.Score})
			}
			if !paging {
				writeJSON(w, out)
				return
			}
			from := min((page-1)*size, len(out))
			to := min(from+size, len(out))
			writeJSON(w, map[string]any{"rows": out[from:to], "total": -1, "page": page, "size": size, "more": len(out) > to && to < most, "kinds": a.memKinds()})
			return
		}
		where, args := "1=1", []any{}
		if kind != "" {
			where, args = "kind=?", []any{kind}
		}
		sel := `SELECT id, kind, title, CASE WHEN summary != '' AND length(body) > 300 THEN summary ELSE substr(body,1,300) END body, status, version, updated_at, created_by, review FROM nodes`
		if paging {
			res := a.paged(page, size, sel, where, "updated_at DESC, id DESC", args...)
			res["kinds"] = a.memKinds()
			writeJSON(w, res)
			return
		}
		writeJSON(w, a.q(sel+` WHERE `+where+` ORDER BY updated_at DESC LIMIT 200`, args...))
	})
	mux.HandleFunc("GET /api/node/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := pathID(r)
		nodes := a.q(`SELECT id, kind, title, body, summary, status, meta, version, source_msg_id, created_by, review, created_at, updated_at,
			recalls, last_recalled, helped, misled FROM nodes WHERE id=?`, id)
		if len(nodes) > 0 {
			_, approved := a.kinds()[fmt.Sprint(nodes[0]["kind"])]
			nodes[0]["kind_approved"] = approved || nodes[0]["kind"] == "working_state"
		}
		if len(nodes) == 0 {
			http.Error(w, "not found", 404)
			return
		}
		writeJSON(w, map[string]any{"node": nodes[0],
			"edges": a.q(`SELECT e.src, e.dst, e.rel, e.created_by, n.id other_id, n.kind other_kind, n.title other_title, n.status other_status
				FROM edges e JOIN nodes n ON n.id = CASE WHEN e.src=?1 THEN e.dst ELSE e.src END WHERE e.src=?1 OR e.dst=?1`, id),
			"history": a.q(`SELECT version, title, body, summary, status, reason, changed_by, changed_at FROM node_history WHERE node_id=? ORDER BY version DESC`, id),
			"source":  a.q(`SELECT id, role, substr(content,1,1500) content, created_at FROM messages WHERE id=?`, nodes[0]["source_msg_id"])})
	})
	mux.HandleFunc("POST /api/node/{id}", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		edit := NodeEdit{Title: sArg(m, "title"), Body: sArg(m, "body"), Summary: sArg(m, "summary"), Kind: sArg(m, "kind"), Status: sArg(m, "status")}
		if err := a.mem.Update(r.Context(), pathID(r), edit, "edited in web UI", "user"); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		a.wakeMindwire()
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /api/node", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		id, _, err := a.mem.AddNode(r.Context(), NewNode{Kind: sArg(m, "kind"), Title: sArg(m, "title"), Body: sArg(m, "body"), Summary: sArg(m, "summary"), By: "user"})
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		a.wakeMindwire()
		writeJSON(w, map[string]any{"id": id})
	})

	// ---- settings ----
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"extra_instructions": a.setting("extra_instructions", ""), "mindwire_enabled": a.setting("mindwire_enabled", "1") == "1",
			"telegram_on": a.tgToken() != "", "tg_allowed": a.tgAllowed(), "tg_pending": a.tgPending(), "workspace": a.conf().Workspace,
			"tg_bot": a.tgStatus("bot"), "tg_error": a.tgStatus("err"), "tg_from_config": a.setting("tg_token", "") == "" && a.conf().TelegramToken != "",
			"tg_commands": tgHelpLines(),
		})
	})
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		if v, ok := m["extra_instructions"].(string); ok {
			a.setSetting("extra_instructions", strings.TrimSpace(v))
		}
		if v, ok := m["mindwire_enabled"].(bool); ok {
			a.setSetting("mindwire_enabled", map[bool]string{true: "1", false: "0"}[v])
			a.wakeMindwire()
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	// ---- the two base system prompts ----
	mux.HandleFunc("GET /api/prompts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"agent": a.agentPrompt(), "mindwire": a.mindwirePrompt(), "agent_default": systemPrompt, "mindwire_default": mindwirePrompt,
			"telegram": strings.TrimPrefix(telegramStyle, "\n- ")})
	})
	mux.HandleFunc("POST /api/prompts", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		for key, def := range map[string]string{"agent": systemPrompt, "mindwire": mindwirePrompt} {
			v, ok := m[key].(string)
			if !ok {
				continue
			}
			v = strings.TrimSpace(strings.ReplaceAll(v, "\r\n", "\n"))
			if v == strings.TrimSpace(def) {
				v = "" // the built-in text: keep following it when the program is updated
			}
			a.setSetting("prompt_"+key, v)
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	// ---- providers and models ----
	mux.HandleFunc("GET /api/setup", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.setupView()) })
	mux.HandleFunc("POST /api/setup", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if err := a.applySetup(r.Context(), raw); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(w, a.setupView())
	})
	// change the agent's or mind-wire's model and thinking level without opening Settings
	mux.HandleFunc("POST /api/role", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		if err := a.setRole(sArg(m, "role"), sArg(m, "model"), sArg(m, "effort")); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(w, a.setupView())
	})
	// which models a server offers; a blank key means "the key saved for this provider"
	mux.HandleFunc("POST /api/models", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		c := Conn{BaseURL: strings.TrimSpace(sArg(m, "base_url")), APIKey: strings.TrimSpace(sArg(m, "api_key"))}
		if clear, _ := m["api_key_clear"].(bool); c.APIKey == "" && !clear {
			for _, p := range a.setup().Providers {
				if p.ID == sArg(m, "id") {
					c.APIKey = p.APIKey
				}
			}
		}
		list, err := a.llm.ListModelInfo(r.Context(), c)
		if err != nil {
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"models": list})
	})
	// what is left to spend at each provider, where the provider says so (see catalog.go)
	mux.HandleFunc("GET /api/credits", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, a.credits(r.Context(), r.URL.Query().Get("fresh") != ""))
	})
	// text to speech, used by the agent itself from the shell (see the skill "Speak")
	mux.HandleFunc("POST /api/speech", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		p, err := a.speak(r.Context(), sArg(m, "text"), sArg(m, "voice"), sArg(m, "name"))
		if err != nil {
			w.WriteHeader(400)
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"saved": p, "note": "The file is in the outbox and will be delivered with your answer."})
	})
	// an answer read aloud for the web chat's Listen button: the audio itself comes back
	mux.HandleFunc("POST /api/say", func(w http.ResponseWriter, r *http.Request) {
		f, err := a.say(r.Context(), sArg(readJSON(r), "text"), "", "mp3")
		if err != nil {
			w.WriteHeader(400)
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", f.Mime)
		w.Header().Set("Cache-Control", "private, max-age=86400")
		http.ServeFile(w, r, f.Path)
	})
	// image generation, used by the agent itself from the shell (see the skill "Generate an image")
	mux.HandleFunc("POST /api/image", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		p, err := a.generateImage(r.Context(), sArg(m, "prompt"), sArg(m, "size"), sArg(m, "name"))
		if err != nil {
			w.WriteHeader(400)
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"saved": p, "note": "The file is in the outbox and will be delivered with your answer."})
	})
	// commands of the agent's shell that need the running program: mw history, mw remind (shelltools.go)
	mux.HandleFunc("POST /api/mw", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		var args []string
		if list, ok := m["args"].([]any); ok {
			for _, v := range list {
				args = append(args, fmt.Sprint(v))
			}
		}
		text, err := a.mwCommand(sArg(m, "cmd"), args, sArg(m, "stdin"))
		if err != nil {
			w.WriteHeader(400)
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"text": text})
	})
	// a file the agent wants to look at itself, asked for from its shell with `mw view` (view.go)
	mux.HandleFunc("POST /api/view", func(w http.ResponseWriter, r *http.Request) {
		var paths []string
		if list, ok := readJSON(r)["paths"].([]any); ok {
			for _, p := range list {
				if s, ok := p.(string); ok && s != "" {
					paths = append(paths, s)
				}
			}
		}
		text, err := a.viewFiles(paths)
		if err != nil {
			w.WriteHeader(400)
			writeJSON(w, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, map[string]any{"text": text})
	})
	mux.HandleFunc("POST /api/telegram", func(w http.ResponseWriter, r *http.Request) {
		m := readJSON(r)
		chat, action := sArg(m, "chat"), sArg(m, "action")
		switch action {
		case "token": // save a new bot token after Telegram confirmed it, then connect with it
			tok := strings.TrimSpace(sArg(m, "token"))
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			var me struct {
				Username string `json:"username"`
			}
			if err := tgCall(ctx, tok, "getMe", map[string]any{}, &me); tok == "" || err != nil {
				msg := "Telegram did not accept this token."
				if te, ok := err.(*tgError); ok {
					msg += " It said: " + te.Desc
				} else if err != nil {
					msg = "Telegram could not be reached to check the token."
				}
				http.Error(w, msg, 400)
				return
			}
			if tok != a.tgToken() {
				a.setSetting("tg_offset", "0") // another bot has its own message numbering
			}
			a.setSetting("tg_token", tok)
			a.tgStart()
			writeJSON(w, map[string]any{"ok": true, "bot": "@" + me.Username})
			return
		case "token_remove":
			a.setSetting("tg_token", "")
			a.setSetting("tg_offset", "0")
			a.tgStart()
			writeJSON(w, map[string]any{"ok": true})
			return
		case "add": // allow a chat by its number without waiting for it to write first
			if _, err := strconv.ParseInt(chat, 10, 64); err != nil {
				http.Error(w, "A chat id is a number, for example 123456789.", 400)
				return
			}
			a.tgAccess("add", chat)
		case "approve":
			a.tgAccess("approve", chat)
			if id, err := strconv.ParseInt(chat, 10, 64); err == nil {
				go a.tgSay(id, "Approved. You can talk to me now. /help shows what I can do.", nil)
			}
		case "remove":
			a.tgAccess("remove", chat)
		}
		writeJSON(w, map[string]any{"ok": true})
	})

	// ---- OpenAI-compatible API: the agent itself behaves like a model ----
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"object": "list", "data": []any{map[string]any{"id": "mindwire-agent", "object": "model", "owned_by": "local"}}})
	})
	mux.HandleFunc("POST /v1/chat/completions", a.openAIChat)

	a.confRoutes(mux)
	a.handler = a.guard(a.auth(mux))
	a.serve(ln)
}

// runMemory is the small picture of one run's memory: what was recalled into its starting context, what the
// agent looked up while working, and what it added or changed, with the connections between those nodes.
func (a *App) runMemory(id int64) map[string]any {
	out := map[string]any{"nodes": []map[string]any{}, "edges": []map[string]any{}}
	var ctxIDs, memJSON string
	if a.db.QueryRow(`SELECT COALESCE(ctx_node_ids,''), COALESCE(mem_nodes,'') FROM runs WHERE id=?`, id).Scan(&ctxIDs, &memJSON) != nil {
		return out
	}
	how := map[int64]string{}
	for _, s := range strings.Split(ctxIDs, ",") {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			how[n] = "recalled"
		}
	}
	touched := map[string]string{}
	json.Unmarshal([]byte(memJSON), &touched)
	looked := map[int64]bool{} // in the starting context and looked up again: keeps its colour, gets a ring
	for s, h := range touched {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			continue
		}
		if h == "found" && how[n] == "recalled" {
			looked[n] = true
		} else if h != "found" || how[n] == "" {
			how[n] = h
		}
	}
	if len(how) == 0 {
		return out
	}
	var ids []string
	for n := range how {
		ids = append(ids, strconv.FormatInt(n, 10))
	}
	in := strings.Join(ids, ",")
	nodes := a.q(`SELECT id, kind, title, substr(body,1,160) body, status, created_by FROM nodes WHERE id IN (` + in + `) ORDER BY id`)
	for _, n := range nodes {
		n["how"] = how[n["id"].(int64)]
		n["looked"] = looked[n["id"].(int64)]
	}
	out["nodes"] = nodes
	out["edges"] = a.q(`SELECT src, dst, rel, created_by FROM edges WHERE src IN (` + in + `) AND dst IN (` + in + `)`)
	return out
}

func isLoopback(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

// guard stops other websites from driving the agent through the user's browser. The agent can run shell commands,
// so a request only counts when it comes from this page itself (or from a non-browser client such as an API script).
func (a *App) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local := a.localOnly() // asked each time: the Settings page can open the agent to the network while it runs
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		api := strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/")
		deny := ""
		switch {
		case local && !isLoopback(strings.Trim(host, "[]")):
			deny = "this agent only answers on localhost" // a foreign name pointing at 127.0.0.1 (DNS rebinding)
		case !api:
		case r.Header.Get("Sec-Fetch-Site") == "cross-site":
			deny = "requests from other websites are not accepted"
		case r.Header.Get("Origin") != "":
			if u, err := url.Parse(r.Header.Get("Origin")); err != nil || u.Host != r.Host {
				deny = "requests from other origins are not accepted"
			}
		}
		if deny != "" {
			http.Error(w, deny, http.StatusForbidden)
			return
		}
		// JSON only: a plain HTML form on another site cannot send this content type
		if api && r.Method == http.MethodPost && r.URL.Path != "/api/upload" && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "send JSON with Content-Type: application/json", http.StatusUnsupportedMediaType)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// health checks everything the agent depends on outside its own exe. state is "ok", "warn" or "bad".
func (a *App) health(ctx context.Context) []map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	var out []map[string]any
	add := func(name, state, detail string) {
		out = append(out, map[string]any{"name": name, "state": state, "detail": detail})
	}
	// every provider in use is asked once which models it offers; each job's model is then looked up in that list
	jobs := [][2]string{{"Agent model", "agent"}, {"Mind-wire model", "mindwire"}, {"Embedding model", "embedding"}, {"Image model", "image"}, {"Speech-to-text model", "stt"}, {"Text-to-speech model", "tts"}}
	offered, failed, plain := map[string][]string{}, map[string]string{}, map[string]bool{}
	for _, j := range jobs {
		u := a.use(j[1])
		if !u.OK {
			if j[1] == "agent" || j[1] == "embedding" {
				add(j[0], "bad", "none is chosen. Pick one in Settings")
			}
			continue
		}
		base := u.Conn.BaseURL
		if _, asked := offered[base]; !asked && failed[base] == "" {
			if ids, err := a.llm.ListModels(ctx, u.Conn); err != nil {
				failed[base] = err.Error()
				add("Provider "+u.Name, "bad", base+" — "+err.Error())
			} else {
				offered[base] = ids
				add("Provider "+u.Name, "ok", fmt.Sprintf("%s — %d models", base, len(ids)))
			}
		}
		if pu, err := url.Parse(base); err == nil && pu.Scheme == "http" {
			ip := net.ParseIP(pu.Hostname())
			plain[u.Name] = plain[u.Name] || (pu.Hostname() != "localhost" && (ip == nil || !(ip.IsLoopback() || ip.IsPrivate())))
		}
		if failed[base] != "" {
			continue
		}
		found := false
		for _, id := range offered[base] {
			found = found || id == u.Model || id == u.Model+":latest"
		}
		detail := u.Model + " on " + u.Name
		if u.Effort != "" {
			detail += ", thinking: " + u.Effort
		}
		switch {
		case !found:
			add(j[0], "bad", detail+" — the server does not offer this model")
		case j[1] == "embedding":
			if vecs, err := a.llm.EmbedWith(ctx, u.Conn, []string{"health check"}); err != nil {
				add(j[0], "bad", detail+" — "+err.Error()+". Memory search falls back to keywords.")
			} else {
				add(j[0], "ok", fmt.Sprintf("%s, %d dimensions", detail, len(vecs[0])))
			}
		case j[1] == "agent":
			reads := "text"
			if len(u.Def.Inputs) > 0 {
				reads += ", " + strings.Join(u.Def.Inputs, ", ")
			}
			add(j[0], "ok", detail+" — reads "+reads)
		default:
			add(j[0], "ok", detail)
		}
	}
	var open []string
	for name, p := range plain {
		if p {
			open = append(open, name)
		}
	}
	if len(open) > 0 {
		sort.Strings(open)
		add("Connection privacy", "warn", strings.Join(open, ", ")+": reached over plain http outside this machine's network, so prompts and memories travel unencrypted. Use https or a tunnel.")
	}
	if sh, err := a.shell(); err != nil {
		add("Shell", "bad", "The agent cannot act: "+err.Error())
	} else if _, err := exec.LookPath(sh); err != nil {
		add("Shell", "bad", sh+" was not found: the agent cannot act")
	} else {
		add("Shell", "ok", a.shellName())
	}
	if p, err := exec.LookPath("uv"); err != nil {
		add("Python (uv)", "warn", "uv was not found: Python skills and voice transcription will not work. Install it from https://docs.astral.sh/uv/")
	} else {
		add("Python (uv)", "ok", p)
	}
	probe := filepath.Join(a.conf().DataDir, ".write-test")
	if err := os.WriteFile(probe, []byte("ok"), 0o644); err != nil {
		add("Data folder", "bad", a.conf().DataDir+" is not writable: "+err.Error())
	} else {
		os.Remove(probe)
		add("Data folder", "ok", a.conf().DataDir)
	}
	vs, vd := a.mem.vecState()
	add("Vector search", vs, vd)
	if lh, _, _ := net.SplitHostPort(a.conf().Listen); !a.hasPassword() && !isLoopback(lh) {
		add("Web access", "warn", "The web page is reachable from other machines and has no password. Set one in Settings → Sign-in.")
	}
	return out
}

func (a *App) logHealth() {
	for _, h := range a.health(context.Background()) {
		if h["state"] != "ok" {
			log.Printf("health: %v: %v", h["name"], h["detail"])
		}
	}
}

// sse prepares a server-sent-events response and returns a function that writes one event.
func sse(w http.ResponseWriter) func(Event) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	fl, _ := w.(http.Flusher)
	return func(e Event) {
		b, _ := json.Marshal(e)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
}

func (a *App) reembedInfo() map[string]any {
	st := &a.reembed
	st.mu.Lock()
	defer st.mu.Unlock()
	return map[string]any{"running": st.Running, "done": st.Done, "total": st.Total, "error": st.Err}
}

func (a *App) tgStatus(what string) string {
	a.tgs.mu.Lock()
	defer a.tgs.mu.Unlock()
	if what == "bot" {
		return a.tgs.Bot
	}
	return a.tgs.Err
}

func (a *App) wakeMindwire() {
	select {
	case a.mwSignal <- struct{}{}:
	default:
	}
}

func (a *App) openAIChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Stream   bool `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":{"message":"invalid JSON"}}`, 400)
		return
	}
	prompt := ""
	var apiAtts []int64
	for i := len(req.Messages) - 1; i >= 0 && prompt == ""; i-- {
		if req.Messages[i].Role != "user" {
			continue
		}
		switch c := req.Messages[i].Content.(type) {
		case string:
			prompt = c
		case []any:
			for _, p := range c {
				pm, ok := p.(map[string]any)
				if !ok {
					continue
				}
				if pm["type"] == "text" {
					prompt += fmt.Sprint(pm["text"])
				}
				// images sent the OpenAI way (base64 data URLs) become attachments
				if iu, ok := pm["image_url"].(map[string]any); ok && pm["type"] == "image_url" {
					url := fmt.Sprint(iu["url"])
					if i := strings.Index(url, ";base64,"); strings.HasPrefix(url, "data:image/") && i > 0 {
						if raw, err := base64.StdEncoding.DecodeString(url[i+8:]); err == nil {
							mt := url[5:i]
							if att, err := a.saveUpload("image."+strings.TrimPrefix(mt, "image/"), mt, bytes.NewReader(raw)); err == nil {
								if err := a.accepts(att); err != nil {
									b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": err.Error()}})
									http.Error(w, string(b), 400)
									return
								}
								apiAtts = append(apiAtts, att.ID)
							}
						}
					}
				}
			}
		}
	}
	if strings.TrimSpace(prompt) == "" && len(apiAtts) == 0 {
		http.Error(w, `{"error":{"message":"no user message"}}`, 400)
		return
	}
	run := a.startRun("api", prompt, "agent", apiAtts...)
	id, created := fmt.Sprintf("chatcmpl-%d", run.ID), time.Now().Unix()
	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		chunk := func(delta map[string]any, finish any) {
			b, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": "mindwire-agent",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\n", b)
			if fl != nil {
				fl.Flush()
			}
		}
		chunk(map[string]any{"role": "assistant", "content": ""}, nil)
		go a.execRun(run, prompt)
		wrote := false
		run.stream.follow(context.Background(), func(e Event) {
			switch e["type"] {
			case "delta":
				chunk(map[string]any{"content": e["text"]}, nil)
				wrote = true
			case "step":
				if wrote { // text written before a tool call: separate it from what follows
					chunk(map[string]any{"content": "\n\n"}, nil)
					wrote = false
				}
			case "done":
				if e["status"] != "done" {
					chunk(map[string]any{"content": fmt.Sprint(e["answer"])}, nil)
				}
			}
		})
		chunk(map[string]any{}, "stop")
		fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	ans, _ := a.execRun(run, prompt)
	runID := run.ID
	var pt, ct int
	a.db.QueryRow(`SELECT prompt_tokens, completion_tokens FROM runs WHERE id=?`, runID).Scan(&pt, &ct)
	writeJSON(w, map[string]any{"id": id, "object": "chat.completion", "created": created, "model": "mindwire-agent",
		"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": ans}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": pt, "completion_tokens": ct, "total_tokens": pt + ct}})
}

func (a *App) stats() map[string]any {
	const agg = `SELECT COUNT(*) runs, COALESCE(SUM(prompt_tokens),0) tokens_in, COALESCE(SUM(completion_tokens),0) tokens_out,
		COALESCE(SUM(llm_calls),0) llm_calls, COALESCE(SUM(tool_calls),0) tool_calls, COALESCE(SUM(tool_errors),0) tool_errors,
		COALESCE(SUM(mem_writes),0) mem_writes, CAST(COALESCE(AVG(duration_ms),0) AS INTEGER) avg_ms,
		COALESCE(SUM(cost),0) cost, COALESCE(AVG(cost),0) avg_cost, COALESCE(SUM(cached_tokens),0) cached,
		CAST(COALESCE(AVG(context_tokens),0) AS INTEGER) avg_context_tokens, COALESCE(SUM(status='error'),0) errors FROM runs WHERE `
	day := time.Now().UTC().Format("2006-01-02")
	week := time.Now().UTC().AddDate(0, 0, -6).Format("2006-01-02")
	period := func(since string) map[string]any {
		return map[string]any{
			"agent":    a.q(agg+`channel!='mindwire' AND started_at>=?`, since)[0],
			"mindwire": a.q(agg+`channel='mindwire' AND started_at>=?`, since)[0],
		}
	}
	var edges, pending, unread int
	a.db.QueryRow(`SELECT COUNT(*) FROM edges`).Scan(&edges)
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE review!='done' AND kind!='working_state'`).Scan(&pending)
	a.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE review!='done' AND channel!='mindwire' AND (role='user' OR is_final=1)`).Scan(&unread)
	var ws string
	a.db.QueryRow(`SELECT body FROM nodes WHERE kind='working_state' ORDER BY id LIMIT 1`).Scan(&ws)
	return map[string]any{
		"today": period(day), "week": period(week), "all": period(""),
		"daily": a.q(`SELECT substr(started_at,1,10) day, SUM(channel!='mindwire') prompts, SUM(channel='mindwire') mindwire_runs,
			SUM(prompt_tokens) tokens_in, SUM(completion_tokens) tokens_out, SUM(tool_calls) tool_calls, SUM(tool_errors) tool_errors,
			SUM(CASE WHEN channel!='mindwire' THEN prompt_tokens+completion_tokens ELSE 0 END) agent_tokens,
			SUM(CASE WHEN channel='mindwire' THEN prompt_tokens+completion_tokens ELSE 0 END) mindwire_tokens,
			SUM(mem_writes) mem_writes, COALESCE(SUM(cost),0) cost, CAST(AVG(CASE WHEN channel!='mindwire' THEN duration_ms END) AS INTEGER) avg_ms
			FROM runs GROUP BY day ORDER BY day DESC LIMIT 30`),
		"models": a.q(`SELECT model, SUM(channel!='mindwire') prompts, SUM(channel='mindwire') mindwire_runs, COALESCE(SUM(prompt_tokens),0) tokens_in,
			COALESCE(SUM(completion_tokens),0) tokens_out, COALESCE(SUM(cached_tokens),0) cached, COALESCE(SUM(cost),0) cost FROM runs WHERE model!='' GROUP BY model ORDER BY cost DESC, tokens_in DESC LIMIT 20`),
		"channels": a.q(`SELECT channel, COUNT(*) runs, SUM(prompt_tokens) tokens_in, SUM(completion_tokens) tokens_out FROM runs GROUP BY channel`),
		"tools": a.q(`SELECT tool_name, COUNT(*) calls, SUM(ok=0) fails, CAST(AVG(duration_ms) AS INTEGER) avg_ms FROM messages
			WHERE role='tool' GROUP BY tool_name ORDER BY calls DESC LIMIT 30`),
		"context_series": a.q(`SELECT * FROM (SELECT id, context_tokens, prompt_tokens, llm_calls, started_at FROM runs
			WHERE channel!='mindwire' AND context_tokens>0 ORDER BY id DESC LIMIT 80) ORDER BY id`),
		"memory": a.q(`SELECT kind, SUM(status='active') active, SUM(status!='active') superseded FROM nodes GROUP BY kind ORDER BY active DESC`),
		"review": a.q(`SELECT 'Memories' what, COALESCE(SUM(review='unchecked'),0) unchecked, COALESCE(SUM(review='pending'),0) pending, COALESCE(SUM(review='done'),0) done FROM nodes WHERE kind!='working_state'
			UNION ALL SELECT 'Chat messages and tool calls', COALESCE(SUM(review='unchecked'),0), COALESCE(SUM(review='pending'),0), COALESCE(SUM(review='done'),0) FROM messages WHERE channel!='mindwire'`),
		"edges":         edges,
		"mw_pending":    pending,
		"mw_unread":     unread,
		"working_state": ws,
	}
}

// history is one page of the chat window, oldest first. The window opens on the current conversation: what
// came before it is sent only when it is asked for (cross). "starts" are the places in this page where a
// conversation began, each shown as a line after the message it names.
func (a *App) history(before int64, limit int, cross bool) map[string]any {
	var start int64
	a.db.QueryRow(`SELECT COALESCE(MAX(after_msg),0) FROM conversations WHERE channel IN ('web','telegram')`).Scan(&start)
	const shown = `channel!='mindwire' AND (role='user' OR is_final=1)`
	floor := start
	if cross {
		floor = 0
	}
	msgs := a.q(`SELECT * FROM (SELECT m.id, m.run_id, m.channel, m.role, m.content, m.created_at, r.duration_ms, r.prompt_tokens,
		r.completion_tokens, r.tool_calls, r.ctx_nodes, r.status, r.cost FROM messages m JOIN runs r ON r.id=m.run_id
		WHERE m.channel!='mindwire' AND m.id>? AND m.id<? AND (m.role='user' OR m.is_final=1) ORDER BY m.id DESC LIMIT ?) ORDER BY id`,
		floor, before, limit+1)
	more := len(msgs) > limit // one extra row was asked for, only to learn whether older messages exist
	if more {
		msgs = msgs[1:]
	}
	files, starts := []map[string]any{}, []map[string]any{}
	if len(msgs) > 0 {
		files = a.q(`SELECT id, run_id, direction, name, mime, size, caption FROM attachments WHERE run_id>=? AND run_id<=? ORDER BY id`,
			msgs[0]["run_id"], msgs[len(msgs)-1]["run_id"])
		// a start before the first message of this page belongs to the page above it
		starts = a.q(`SELECT id, channel, after_msg, at FROM conversations WHERE after_msg>=? AND after_msg<? ORDER BY after_msg, id`, msgs[0]["id"], before)
	}
	// fresh: the next prompt starts without the previous exchange
	var lastWeb, fresh int64
	var earlier bool
	a.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM messages WHERE channel IN ('web','telegram')`).Scan(&lastWeb)
	a.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE id<=? AND `+shown+`)`, start).Scan(&earlier)
	fresh, _ = strconv.ParseInt(a.setting("fresh_web", "0"), 10, 64)
	return map[string]any{"messages": msgs, "files": files, "starts": starts, "more": more, "start": start, "earlier": earlier,
		"fresh": fresh > 0 && fresh >= lastWeb}
}
