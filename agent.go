package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Run is one user prompt (or one mind-wire wake-up) with its statistics.
type Run struct {
	ID        int64
	Channel   string
	By        string // "agent" or "mindwire"
	Model     string
	Use       Use // the provider and model this run talks to
	UserMsgID int64
	start     time.Time
	ctx       context.Context
	stream    *runStream
	CtxNodes  []map[string]any // memories placed in the starting context
	Media     []Attachment     // attached files the model is given directly (images, audio, video, PDF)

	LLMCalls, PromptTok, CompTok, CtxTok int
	ToolCalls, ToolErrs, MemWrites       int
	CtxNodeN, CtxTools                   int              // memories and skills placed in the starting context
	seq                                  int              // counter for saved tool results
	CachedTok                            int              // prompt tokens the provider served from its cache, all calls
	Mem                                  map[int64]string // memories this run touched: found, updated or added
}

// touch records what this run did with a memory, for the picture of the run's memory. The strongest mark wins.
// cost is what this run's tokens cost at the model's price when it ran. It is stored with the run, so changing
// a price later does not rewrite the past.
func (r *Run) cost() float64 {
	d := r.Use.Def
	cache := d.PriceCache
	if cache == 0 {
		cache = d.PriceIn
	}
	return (float64(r.PromptTok-r.CachedTok)*d.PriceIn + float64(r.CachedTok)*cache + float64(r.CompTok)*d.PriceOut) / 1e6
}

func (r *Run) touch(id int64, how string) {
	rank := map[string]int{"": 0, "found": 1, "updated": 2, "added": 3}
	if r.Mem == nil {
		r.Mem = map[int64]string{}
	}
	if rank[how] > rank[r.Mem[id]] {
		r.Mem[id] = how
	}
}

// emit sends a live event to pages following this run; low-volume ones also go to the global feed.
func (r *Run) emit(a *App, e Event) {
	if r.stream != nil {
		r.stream.emit(e)
	}
	switch e["type"] {
	case "run_start", "context", "tool_end", "done":
		g := Event{"run": r.ID, "channel": r.Channel}
		for k, v := range e {
			g[k] = v
		}
		a.hub.publish(g)
	}
}

const systemPrompt = `You are a long-running personal AI agent for a single user. You run for months, but every user message starts with a FRESH context: this prompt, the most relevant memories and skills, and the last exchange. Anything else you need must come from your tools.

MEMORY (your only continuity)
- The memories and skills below were recalled automatically and may be incomplete. If the request depends on something you do not see, call search_memory (and search_history for the raw past chats) before answering. Never claim you don't know something without searching first.
- When you learn something durable (facts about the user, preferences, people, projects, decisions), store it with add_memory as small, specific, self-contained nodes joined by named connections. Use absolute dates. Do not store trivia or things already stored.
- If a memory is outdated or wrong, fix it with update_memory (history is kept; nothing is deleted).
- Mind-wire is your own self-improvement process, not another assistant. While you are idle it re-reads what you stored and what you did, corrects and connects your memories, keeps your working state, and turns the ways you solved tasks (above all the ones that failed first) into skills. The skills and the working state you are given come from it, so what you store and how you work now is what you will know next time: store honestly and precisely, and if the user asks how you learn or improve, this is how.

ACTING
- bash is your one tool for acting: files, Python, the web, anything installed on the machine.
- Skills are memories of kind "skill": proven ways to do a task in the shell. Follow a recalled skill before inventing a new way, and search_memory with kind "skill" when none was recalled. When you work out a reliable way to do something new, save it as a skill (name = the task, description = the exact commands and the pitfalls).
- To send the user a file (image, photo, chart, PDF, audio, video, any document), put it in the outbox/ folder of the workspace: everything there is delivered with your answer, on whatever channel the user is writing from (web chat, Telegram, a reminder). This is the ONLY way to send a file and it needs no bot token, chat id, API or credentials from you or from the user: the delivery is done for you. So when asked to "send me" something, make the file, put it in outbox/ and say what you sent. Files the user attaches are saved in the workspace and their paths are given in the prompt.
- Long tool output is cut, and older output is shortened as the task goes on. The full text is always saved in a file whose path is shown: read the part you need with grep, head or sed instead of running the command again.
- When a command fails, read the error, fix the cause and retry; do not repeat the same failing call.

TIME
- reminder wakes you up later, once or repeatedly. You wake in a fresh context with only the note you wrote, so make the note complete: what to check in memory and what to do. Your answer is delivered to the user.

LIMITS
- A task has a limited number of turns. When you are warned that only a few are left, save a memory of kind "task_state" (what is done, what remains, where the files are) so the work can continue from a fresh context.

STYLE
- Do the task rather than describing it. Be concise and direct. Answer in the user's language.
- Never write the em dash character ("—"), in answers, memories or skills. Use a comma, a colon, a full stop or brackets instead.
- When the task is finished, reply with the final answer for the user (no tool call).`

// telegramStyle is added to the system prompt for messages that come from Telegram.
const telegramStyle = "\n- The user reads this on a phone in Telegram. Write the way a person texts: short, natural sentences, the result first, in a few lines; no preamble, no recap of the steps you took, no offers of further help. Use only very basic formatting: **bold** for the one or two things that matter, a simple \"- \" list when there really are several items, and a code block for commands or code. No headings, no tables, no horizontal rules, no nested lists, no emoji as bullets or section markers. Give the long version only when asked for it."

// The two base system prompts can be edited on the Settings page; an empty setting means the built-in text.
func (a *App) agentPrompt() string    { return a.setting("prompt_agent", systemPrompt) }
func (a *App) mindwirePrompt() string { return a.setting("prompt_mindwire", mindwirePrompt) }

type msgOpt struct {
	thinking, toolCalls, toolCallID, toolName, toolArgs string
	ok, final                                           bool
	dur                                                 time.Duration
	pt, ct                                              int
}

func (a *App) saveMsg(r *Run, role, content string, o msgOpt) int64 {
	okI, finI := 0, 0
	if o.ok {
		okI = 1
	}
	if o.final {
		finI = 1
	}
	if len(content) > 200000 {
		content = content[:200000] + "\n[truncated]"
	}
	res, err := a.db.Exec(`INSERT INTO messages(run_id,channel,role,content,thinking,tool_calls,tool_call_id,tool_name,tool_args,ok,is_final,duration_ms,prompt_tokens,completion_tokens,review,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.ID, r.Channel, role, content, o.thinking, o.toolCalls, o.toolCallID, o.toolName, o.toolArgs,
		okI, finI, o.dur.Milliseconds(), o.pt, o.ct, reviewFor(r.By), now())
	if err != nil {
		log.Printf("saveMsg: %v", err)
		return 0
	}
	id, _ := res.LastInsertId()
	return id
}

func (a *App) startRun(channel, prompt, by string, atts ...int64) *Run {
	u := a.use(by) // "agent" or "mindwire"
	model := u.Model
	r := &Run{Channel: channel, By: by, Model: model, Use: u, start: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	r.ctx = ctx
	res, err := a.db.Exec(`INSERT INTO runs(channel,prompt,model,started_at) VALUES(?,?,?,?)`, channel, prompt, model, now())
	if err != nil {
		log.Printf("startRun: %v", err)
		cancel()
		return r
	}
	r.ID, _ = res.LastInsertId()
	r.stream = a.hub.open(r.ID, cancel)
	if by == "agent" {
		r.UserMsgID = a.saveMsg(r, "user", prompt, msgOpt{ok: true})
	}
	for _, id := range atts { // link uploaded files to this run (only ones not used yet)
		a.db.Exec(`UPDATE attachments SET run_id=? WHERE id=? AND run_id=0 AND direction='in'`, r.ID, id)
	}
	files := a.files(r.ID, "in")
	if files == nil {
		files = []Attachment{}
	}
	r.emit(a, Event{"type": "run_start", "prompt": clip(prompt, 2000), "at": now(), "files": files})
	return r
}

func (a *App) saveRunStats(r *Run) {
	mem := ""
	if len(r.Mem) > 0 {
		b, _ := json.Marshal(r.Mem)
		mem = string(b)
	}
	a.db.Exec(`UPDATE runs SET llm_calls=?, prompt_tokens=?, completion_tokens=?, context_tokens=?, tool_calls=?, tool_errors=?,
		ctx_nodes=?, ctx_tools=?, mem_writes=?, mem_nodes=?, cost=?, cached_tokens=?, duration_ms=? WHERE id=?`, r.LLMCalls, r.PromptTok, r.CompTok, r.CtxTok,
		r.ToolCalls, r.ToolErrs, r.CtxNodeN, r.CtxTools, r.MemWrites, mem, r.cost(), r.CachedTok, time.Since(r.start).Milliseconds(), r.ID)
}

func (a *App) finishRun(r *Run, answer string, err error) {
	status, e := "done", ""
	if err != nil {
		status, e = "error", err.Error()
		if r.ctx.Err() != nil {
			status, e = "stopped", "stopped by user"
		}
	}
	a.saveRunStats(r)
	a.db.Exec(`UPDATE runs SET status=?, error=?, answer=?, finished_at=? WHERE id=?`, status, e, answer, now(), r.ID)
	r.emit(a, Event{"type": "done", "status": status, "answer": answer, "duration_ms": time.Since(r.start).Milliseconds(),
		"prompt_tokens": r.PromptTok, "completion_tokens": r.CompTok, "context_tokens": r.CtxTok, "llm_calls": r.LLMCalls,
		"tool_calls": r.ToolCalls, "tool_errors": r.ToolErrs, "mem_writes": r.MemWrites, "ctx_nodes": r.CtxNodeN, "cost": r.cost(), "cached_tokens": r.CachedTok})
	a.hub.finish(r.ID)
	if r.stream != nil {
		r.stream.cancel()
	}
}

// Handle runs one user prompt to completion.
func (a *App) Handle(channel, prompt string, atts ...int64) (string, int64, error) {
	r := a.startRun(channel, prompt, "agent", atts...)
	ans, err := a.execRun(r, prompt)
	return ans, r.ID, err
}

func (a *App) execRun(r *Run, prompt string) (string, error) {
	a.busy.Add(1) // mind-wire stays out of the way while a prompt is queued or running
	defer func() { a.lastRun.Store(time.Now().Unix()); a.busy.Add(-1) }()
	a.runMu.Lock()
	defer a.runMu.Unlock()
	r.start = time.Now()
	var ans string
	var err error
	if err = r.ctx.Err(); err == nil { // may have been stopped while waiting in the queue
		a.sweepOutbox("unsent") // leftovers of a stopped task must not ride along with this answer
		prompt = a.prepareInputs(r, prompt)
		msgs := a.buildContext(r.ctx, r, prompt)
		ans, err = a.loop(r, msgs, agentTools, a.cfg.MaxSteps)
		for _, p := range a.sweepOutbox(fmt.Sprint(r.ID)) {
			a.attachOut(r, p)
		}
	}
	if err != nil {
		ans = "Sorry, I hit an error: " + err.Error()
		if r.ctx.Err() != nil {
			ans = "Stopped."
		}
		a.saveMsg(r, "assistant", ans, msgOpt{ok: false, final: true})
	}
	a.finishRun(r, ans, err)
	select { // wake mind-wire
	case a.mwSignal <- struct{}{}:
	default:
	}
	return ans, err
}

// buildContext assembles the fresh, bounded context for a prompt:
// system prompt + working state + the most relevant memories + the most relevant skills + the last exchange.
func (a *App) buildContext(ctx context.Context, r *Run, prompt string) []Msg {
	var sb strings.Builder
	sb.WriteString(a.agentPrompt())
	if extra := a.setting("extra_instructions", ""); extra != "" {
		sb.WriteString("\n\nUSER'S STANDING INSTRUCTIONS\n" + extra)
	}
	fmt.Fprintf(&sb, "\n\nENVIRONMENT\n- Now: %s\n- OS: %s, shell: %s\n- Workspace (the shell starts here): %s\n- Temporary files go in .tmp/ inside the workspace, never /tmp\n- Channel: %s",
		time.Now().Format("Monday 2006-01-02 15:04 MST"), runtime.GOOS, a.shellName(), a.cfg.Workspace, r.Channel)
	if r.Channel == "telegram" {
		sb.WriteString(telegramStyle)
	}

	var ws string
	a.db.QueryRow(`SELECT body FROM nodes WHERE kind='working_state' ORDER BY id LIMIT 1`).Scan(&ws)
	if ws != "" {
		sb.WriteString("\n\nWORKING STATE (maintained by mind-wire)\n" + ws)
	}

	hist := a.lastExchanges(r)

	// Recall is searched twice: with the prompt alone, and with the prompt plus the last exchange, so that a
	// follow-up like "do the second one" still finds what the conversation is about. Prompt-only matches go first.
	v1, err := a.llm.EmbedQuery(ctx, prompt)
	if err != nil {
		log.Printf("embedding failed, recall uses keywords only: %v", err)
	}
	var v2 []float32
	if v1 != nil && len(hist) > 0 {
		q := prompt
		for _, h := range hist {
			q += "\n" + clip(h.Content, 600)
		}
		v2, _ = a.llm.EmbedQuery(ctx, q)
	}
	top, bar := a.cfg.RecallTop, float64(a.cfg.RecallMinScore)
	recall := func(kind, notKind string) []Node {
		res, _ := a.mem.Search(ctx, Find{Query: prompt, Vec: v1, KeywordOnly: v1 == nil, K: top, Kind: kind, NotKind: notKind, Min: bar})
		if v2 != nil && len(res) < top {
			seen := map[int64]bool{}
			for _, n := range res {
				seen[n.ID] = true
			}
			more, _ := a.mem.Search(ctx, Find{Query: prompt, Vec: v2, K: top, Kind: kind, NotKind: notKind, Min: bar})
			for _, n := range more {
				if !seen[n.ID] && len(res) < top {
					res = append(res, n)
				}
			}
		}
		return res
	}
	note := func(nodes []Node) {
		for _, n := range nodes {
			r.CtxNodes = append(r.CtxNodes, map[string]any{"id": n.ID, "kind": n.Kind, "title": n.Title})
		}
	}

	mems := recall("", "skill")
	fmt.Fprintf(&sb, "\n\nRELEVANT MEMORIES (recalled automatically: the best %d that match at least %d%%)", top, int(bar))
	for _, n := range mems {
		sb.WriteString("\n" + a.mem.Format(n, 4, 500))
	}
	if len(mems) == 0 {
		sb.WriteString("\n(none matched: use search_memory if the request needs something from the past)")
	}
	note(mems)
	r.CtxNodeN = len(mems)

	if skills := recall("skill", ""); len(skills) > 0 {
		sb.WriteString("\n\nRELEVANT SKILLS (proven ways to work in the shell: follow them)")
		for _, n := range skills {
			sb.WriteString("\n" + a.mem.Format(n, 0, 700))
		}
		note(skills)
		r.CtxTools = len(skills)
	}

	var ids []string
	for _, n := range r.CtxNodes {
		ids = append(ids, fmt.Sprint(n["id"]))
	}
	a.db.Exec(`UPDATE runs SET ctx_node_ids=? WHERE id=?`, strings.Join(ids, ","), r.ID)
	r.emit(a, Event{"type": "context", "nodes": r.CtxNodes, "tools": r.CtxTools})

	msgs := append([]Msg{{Role: "system", Content: sb.String()}}, hist...)
	last := Msg{Role: "user", Content: prompt}
	if len(r.Media) > 0 {
		last.Parts = mediaParts(prompt, r.Media)
	}
	return append(msgs, last)
}

// lastExchanges returns the most recent exchange(s) on this channel: the user's message and the agent's answer,
// with a short note of what the agent did to produce it. A reminder wakes up without any chat history.
func (a *App) lastExchanges(r *Run) []Msg {
	if r.Channel == "schedule" || a.cfg.HistoryExchanges <= 0 {
		return nil
	}
	fresh, _ := strconv.ParseInt(a.setting("fresh_"+r.Channel, "0"), 10, 64) // a new conversation was started after this message
	hist := a.q(`SELECT role, content, run_id FROM (SELECT id, role, content, run_id FROM messages
		WHERE channel=? AND run_id<? AND id>? AND (role='user' OR is_final=1) ORDER BY id DESC LIMIT ?) ORDER BY id`, r.Channel, r.ID, fresh, 2*a.cfg.HistoryExchanges)
	for len(hist) > 0 && hist[0]["role"] != "user" {
		hist = hist[1:]
	}
	var out []Msg
	for _, h := range hist {
		m := Msg{Role: fmt.Sprint(h["role"]), Content: clip(fmt.Sprint(h["content"]), 2000)}
		if m.Role == "assistant" {
			m.Content += a.toolNote(h["run_id"].(int64))
		}
		out = append(out, m)
	}
	return out
}

// newConversation makes the next prompt on a channel start without the previous exchange. Nothing is deleted:
// the old messages stay in the history and in memory, they are just no longer placed in the context.
func (a *App) newConversation(channel string) {
	var last int64
	a.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM messages`).Scan(&last)
	a.setSetting("fresh_"+channel, strconv.FormatInt(last, 10))
}

// saveRaw keeps the exact request a run starts with (system message, history, prompt, tool definitions), so it
// can be inspected later. Images are left out: they would store megabytes of base64.
func (a *App) saveRaw(r *Run, msgs []Msg, tools []json.RawMessage) {
	cp := make([]Msg, len(msgs))
	copy(cp, msgs)
	for i := range cp {
		if n := len(cp[i].Parts); n > 0 {
			cp[i].Parts = nil
			cp[i].Content += fmt.Sprintf("\n[+ %d attached file(s), sent to the model as base64 and not stored here]", n-1)
		}
	}
	if tools == nil {
		tools = []json.RawMessage{}
	}
	req := map[string]any{"model": r.Model, "stream": true, "messages": cp, "tools": tools}
	if r.Use.Effort != "" {
		req["reasoning_effort"] = r.Use.Effort
	}
	b, err := json.Marshal(req)
	if err == nil {
		a.db.Exec(`UPDATE runs SET raw_request=? WHERE id=?`, string(b), r.ID)
	}
}

func oneLine(s string, n int) string { return clip(strings.Join(strings.Fields(s), " "), n) }

// toolNote summarises, in a few markdown lines, what the agent did in an earlier run: which tools, with what,
// and how each ended. It lets the next prompt build on that work without carrying the raw output.
func (a *App) toolNote(runID int64) string {
	calls := a.q(`SELECT tool_name, tool_args, ok, content FROM messages WHERE run_id=? AND role='tool' ORDER BY id`, runID)
	files := a.files(runID, "out")
	if len(calls) == 0 && len(files) == 0 {
		return ""
	}
	fails := 0
	for _, c := range calls {
		if c["ok"].(int64) == 0 {
			fails++
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "\n\n---\n**%s** (%d tool calls, %d failed; this note is added automatically, never write one yourself)", noteMark, len(calls), fails)
	line := func(c map[string]any) {
		args := map[string]any{}
		json.Unmarshal([]byte(fmt.Sprint(c["tool_args"])), &args)
		what := first(args, "command", "query", "note", "title")
		if what == "" {
			what = fmt.Sprint(c["tool_args"])
		}
		st := "ok"
		if c["ok"].(int64) == 0 {
			st = "FAILED"
		}
		fmt.Fprintf(&sb, "\n- %v `%s` → %s: %s", c["tool_name"], oneLine(what, 110), st, oneLine(fmt.Sprint(c["content"]), 110))
	}
	if len(calls) <= 8 {
		for _, c := range calls {
			line(c)
		}
	} else { // a long task: how it started, how it ended
		for _, c := range calls[:3] {
			line(c)
		}
		fmt.Fprintf(&sb, "\n- … %d more calls (search_history has them) …", len(calls)-7)
		for _, c := range calls[len(calls)-4:] {
			line(c)
		}
	}
	for _, f := range files {
		fmt.Fprintf(&sb, "\n- sent the file %s", a.relPath(f.Path))
	}
	return sb.String()
}

// loop is the agent loop: call the model, run its tool calls, repeat until it answers.
func (a *App) loop(r *Run, msgs []Msg, allowed []string, maxSteps int) (string, error) {
	ctx := r.ctx
	tools := a.schemas(allowed)
	a.saveRaw(r, msgs, tools)
	note := func(text string) { // an instruction the agent itself adds mid-task; stored so the run can be read back exactly
		msgs = append(msgs, Msg{Role: "user", Content: text})
		a.saveMsg(r, "note", text, msgOpt{ok: true})
	}
	onPiece := func(kind, text string) { r.emit(a, Event{"type": kind, "text": text}) }
	lastPrompt := 0
	for step := 0; ; step++ {
		if tools != nil {
			why := ""
			switch {
			case step >= maxSteps:
				why = "The turn limit is reached."
			case a.cfg.RunTokenBudget > 0 && r.PromptTok+r.CompTok > a.cfg.RunTokenBudget:
				why = "The token budget for one task is used up."
			case lastPrompt > a.cfg.ContextTokens*85/100:
				why = "The context window is nearly full."
			}
			if why != "" {
				tools = nil
				note("[system] " + why + " Do not call tools. Give your final answer now: what was done and what remains.")
			} else if r.By == "agent" && maxSteps > turnWarning && step == maxSteps-turnWarning {
				note(fmt.Sprintf("[system] Only %d turns are left for this task. If it cannot be finished in them, use one now to save a memory of kind \"task_state\" (what is done, what remains, where the files are) so the work can continue from a fresh context. Then wrap up and answer.", turnWarning))
			}
		}
		r.emit(a, Event{"type": "step", "n": step})
		res, err := a.llm.Chat(ctx, r.Use, msgs, tools, onPiece)
		if err != nil && step == 0 && ctx.Err() == nil && msgs[len(msgs)-1].Parts != nil {
			// the model did not take the attached files after all: retry with text only (they are still in the workspace)
			msgs[len(msgs)-1].Parts = nil
			msgs[len(msgs)-1].Content += "\n[Note: this model could not be given the attached files directly; work on them with bash if needed.]"
			res, err = a.llm.Chat(ctx, r.Use, msgs, tools, onPiece)
		}
		if err != nil {
			return "", err
		}
		r.LLMCalls++
		r.PromptTok += res.Usage.PromptTokens
		r.CompTok += res.Usage.CompletionTokens
		r.CachedTok += res.Usage.Cached()
		lastPrompt = res.Usage.PromptTokens
		if step == 0 {
			r.CtxTok = res.Usage.PromptTokens
		}
		calls := res.Msg.ToolCalls
		if tools == nil {
			calls = nil
		}
		tcJSON := ""
		if len(calls) > 0 {
			b, _ := json.Marshal(calls)
			tcJSON = string(b)
		}
		content := strings.TrimSpace(res.Msg.Content)
		if i := strings.Index(content, "**"+noteMark+"**"); i >= 0 && len(calls) == 0 { // the model copied the note format from the history
			content = strings.TrimRight(strings.TrimSpace(content[:i]), "-\n ")
		}
		if len(calls) == 0 && content == "" {
			content = "(the model returned an empty answer)"
		}
		a.saveMsg(r, "assistant", content, msgOpt{thinking: res.Reasoning, toolCalls: tcJSON, ok: true, final: len(calls) == 0,
			dur: res.Duration, pt: res.Usage.PromptTokens, ct: res.Usage.CompletionTokens})
		a.saveRunStats(r)
		if len(calls) == 0 {
			return content, nil
		}
		msgs = append(msgs, Msg{Role: "assistant", Content: res.Msg.Content, ToolCalls: calls})
		for _, tc := range calls {
			t0 := time.Now()
			r.emit(a, Event{"type": "tool_start", "name": tc.Function.Name, "args": clip(tc.Function.Arguments, 300)})
			out, ok, eff := a.Execute(ctx, r, tc.Function.Name, tc.Function.Arguments, allowed)
			r.emit(a, Event{"type": "tool_end", "name": eff, "ok": ok, "ms": time.Since(t0).Milliseconds(),
				"args": clip(tc.Function.Arguments, 160), "preview": clip(out, 200)})
			r.ToolCalls++
			if !ok {
				r.ToolErrs++
			}
			a.saveMsg(r, "tool", out, msgOpt{toolCallID: tc.ID, toolName: eff, toolArgs: tc.Function.Arguments, ok: ok, dur: time.Since(t0)})
			// the model sees a bounded part; the whole result is kept in a file it can read from
			file := ""
			if len(out) > stubKeep+100 {
				file = a.saveResult(r, out)
			}
			if n := len([]rune(out)); n > toolResultMax {
				out = clip(out, toolResultMax) + fmt.Sprintf("\n[cut here: %d more characters.%s]", n-toolResultMax, fileHint(file))
			}
			msgs = append(msgs, Msg{Role: "tool", Content: out, ToolCallID: tc.ID, file: file})
		}
		a.saveRunStats(r)
		// Every step re-sends the whole conversation. While there is room nothing is touched; once the prompt
		// passes half the context window, the oldest tool results are shortened until it is back under 40%.
		if lastPrompt > a.cfg.ContextTokens/2 {
			shrinkOld(msgs, lastPrompt-a.cfg.ContextTokens*40/100)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
}

const noteMark = "What I did for this answer"

const (
	toolResultMax = 4000 // characters of one tool result the model is shown at first
	stubKeep      = 300  // characters that stay when an old result is shortened
	turnWarning   = 3    // turns before the limit at which the agent is told to save its task state
)

func fileHint(file string) string {
	if file == "" {
		return ""
	}
	return " The full output is saved in " + file + ". Read the part you need with grep, head or sed."
}

// saveResult writes a tool result to a file in the workspace and returns its path relative to the workspace.
func (a *App) saveResult(r *Run, out string) string {
	r.seq++
	rel := fmt.Sprintf(".tmp/runs/%d/%d.txt", r.ID, r.seq)
	p := filepath.Join(a.cfg.Workspace, filepath.FromSlash(rel))
	if os.MkdirAll(filepath.Dir(p), 0o755) != nil || os.WriteFile(p, []byte(out), 0o644) != nil {
		return ""
	}
	return rel
}

// shrinkOld frees about `need` tokens by shortening tool results and large tool-call arguments, oldest first.
// The last two steps are never touched, and a shortened result says where its full text is.
func shrinkOld(msgs []Msg, need int) {
	cut, seen := -1, 0
	for i := len(msgs) - 1; i > 0 && cut < 0; i-- {
		if msgs[i].Role == "assistant" && len(msgs[i].ToolCalls) > 0 {
			if seen++; seen == 2 {
				cut = i
			}
		}
	}
	for i := 1; i < cut && need > 0; i++ {
		m := &msgs[i]
		if m.short {
			continue
		}
		before := len(m.Content)
		if m.Role == "tool" && len(m.Content) > stubKeep+100 {
			m.Content = clip(m.Content, stubKeep) + "\n[older result shortened to save context." + fileHint(m.file) + "]"
			m.short = true
		}
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			calls := make([]ToolCall, len(m.ToolCalls))
			copy(calls, m.ToolCalls)
			for j := range calls {
				before += len(calls[j].Function.Arguments)
				calls[j].Function.Arguments = shortArgs(calls[j].Function.Arguments)
				before -= len(calls[j].Function.Arguments)
			}
			m.ToolCalls, m.short = calls, true
		}
		need -= (before - len(m.Content)) / 4
	}
}

// shortArgs shortens long strings inside tool-call arguments (a written file, a long script) and keeps the JSON valid.
func shortArgs(s string) string {
	if len(s) <= 1200 {
		return s
	}
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	var walk func(any) any
	walk = func(x any) any {
		switch t := x.(type) {
		case string:
			if len(t) > 300 {
				return clip(t, 200) + " [shortened]"
			}
		case map[string]any:
			for k, e := range t {
				t[k] = walk(e)
			}
		case []any:
			for k, e := range t {
				t[k] = walk(e)
			}
		}
		return x
	}
	b, err := json.Marshal(walk(v))
	if err != nil {
		return s
	}
	return string(b)
}
