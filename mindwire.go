package main

import (
	"fmt"
	"log"
	"strings"
	"time"
)

const mindwirePrompt = `You are Mind-wire, the self-improvement process of a long-running personal AI agent: the part of the agent that reflects while it is idle. The agent knows you as how it learns and gets better. You never talk to the user. You wake up after the agent stored new memories or finished some work. Like a person who thinks back over the day, you connect the dots: you make long-term memory more accurate, decide what matters, and turn what the agent did into skills it can reuse.

NEW OR CHANGED MEMORIES: compare each one with the similar existing nodes shown (use search_memory to look further; give it node_ids to follow connections), then act:
- Duplicate: merge into the better node with update_memory and mark the other 'superseded' with a reason.
- Contradiction: decide which is true using recency and the chat. Mark the outdated node 'superseded' and connect new -[supersedes]-> old. If you cannot decide, keep both and connect them with 'contradicts'.
- Related: connect them with a well-named relation (add_memory with connections only). Remove a wrong connection with update_memory.
- Vague, wrong or not self-contained compared with the chat: rewrite it precisely, with absolute dates.
- Trivial or only true for a moment: mark it 'superseded' so it stops being recalled.
- A broader insight that follows from several nodes: add it as a new node connected to its evidence.

UNREAD CHAT: if the user stated something durable (a preference, a person, a decision, a commitment, a correction) that the agent did not store, add it. Ignore small talk and passing details.

SKILLS (memories of kind "skill"): the agent does everything in a shell, and its skills are what make it fast and reliable next time. The list of runs shows what it did. You decide which runs are worth reading: call read_run for those marked "worth reading" and for any long or unusual run; skip routine ones.
- When a run shows how to do a task well (above all: something failed and then worked), write a skill: name = the task, description = the exact commands that worked, the pitfalls, and what does not work. Keep it under 600 characters and free of one-off details.
- Search for an existing skill first (search_memory with kind "skill") and improve it rather than adding a near-duplicate.
- If a run failed while a skill was in its context, that skill may be wrong or incomplete: fix it.
- Facts about one website, API or file format (which URL works, which header is needed, rate limits) are skills too: name them after the site or API.

WORKING STATE: if goals, open threads or pending follow-ups changed, call set_working_state with the full new text.

Be economical: change only what improves memory. Never write the em dash character ("—") in memories, skills or the working state: use a comma, a colon, a full stop or brackets instead. When finished, reply with a 1-3 sentence summary of what you changed, or "no changes needed".`

// Every chat message and every memory carries a review status for mind-wire:
// unchecked (new), pending (in the batch mind-wire is working on), done.
// A batch left pending by a crash goes back to unchecked at start-up, so nothing is lost and nothing is skipped.
func (a *App) resetPending() {
	a.db.Exec(`UPDATE nodes SET review='unchecked' WHERE review='pending'`)
	a.db.Exec(`UPDATE messages SET review='unchecked' WHERE review='pending'`)
}

// mindwireLoop wakes mind-wire after the agent finished a run. It first waits for a quiet moment, so it does not
// compete with the conversation for the model and so several memories written in one conversation are handled
// together. A timer picks up leftovers.
func (a *App) mindwireLoop() {
	a.wakeMindwire() // catch up on anything left from before a restart
	tick := time.NewTicker(30 * time.Minute)
	for {
		select {
		case <-a.mwSignal:
		case <-tick.C:
		}
		if a.setting("mindwire_enabled", "1") != "1" {
			continue
		}
		quiet := time.Duration(a.cfg.MindwireQuietSec) * time.Second
		for a.busy.Load() > 0 || time.Since(time.Unix(a.lastRun.Load(), 0)) < quiet {
			time.Sleep(2 * time.Second)
		}
		for i := 0; i < 5 && a.mindwireOnce(); i++ {
		}
	}
}

const (
	mwMinUsers = 5 // unread user messages that justify a wake-up when no memory was written
	mwSteps    = 8
)

// mindwireOnce reviews one batch. It returns true when more unchecked memories remain.
func (a *App) mindwireOnce() bool {
	const finished = `run_id IN (SELECT id FROM runs WHERE status!='running')`
	nodes := a.q(`SELECT id FROM nodes WHERE review='unchecked' AND kind!='working_state' ORDER BY id LIMIT 8`)
	var maxMsg int64
	a.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM messages WHERE review='unchecked' AND ` + finished).Scan(&maxMsg)
	chat := a.q(`SELECT id, role, content, created_at FROM messages WHERE review='unchecked' AND id<=? AND (role='user' OR is_final=1) AND `+finished+` ORDER BY id LIMIT 16`, maxMsg)
	if len(chat) == 16 {
		maxMsg = chat[15]["id"].(int64) // the rest is read in the next batch, not skipped
	}
	// one line per run that used tools; mind-wire opens the details itself when a run looks worth it
	runs := a.q(`SELECT m.run_id, COUNT(*) calls, SUM(m.ok=0) fails, r.llm_calls, r.status, COALESCE(r.ctx_node_ids,'') ctx,
		EXISTS (SELECT 1 FROM messages f JOIN messages s ON s.run_id=f.run_id AND s.role='tool' AND s.ok=1 AND s.tool_name=f.tool_name AND s.id>f.id
			WHERE f.run_id=m.run_id AND f.role='tool' AND f.ok=0) learn
		FROM messages m JOIN runs r ON r.id=m.run_id
		WHERE m.review='unchecked' AND m.id<=? AND m.role='tool' AND m.channel!='mindwire' AND m.`+finished+`
		GROUP BY m.run_id ORDER BY m.run_id LIMIT 12`, maxMsg)
	users, learn := 0, 0
	for _, m := range chat {
		if m["role"] == "user" {
			users++
		}
	}
	for _, r := range runs {
		if r["learn"].(int64) == 1 {
			learn++
		}
	}
	var last string
	a.db.QueryRow(`SELECT COALESCE(MAX(started_at),'') FROM runs WHERE channel='mindwire' AND status='done'`).Scan(&last)
	lastAt, _ := time.Parse(tsLayout, last)
	leftovers := (users > 0 || len(runs) > 0) && time.Since(lastAt) > 24*time.Hour
	// wake for any new memory; without one, only when enough chat piled up, a run has a lesson in it, or once a day
	if len(nodes) == 0 && users < mwMinUsers && learn == 0 && !leftovers {
		return false
	}

	// take the batch: unchecked -> pending
	var ids []int64
	for _, p := range nodes {
		ids = append(ids, p["id"].(int64))
		a.db.Exec(`UPDATE nodes SET review='pending' WHERE id=? AND review='unchecked'`, p["id"])
	}
	a.db.Exec(`UPDATE messages SET review='pending' WHERE review='unchecked' AND id<=? AND `+finished, maxMsg)
	a.hub.publish(Event{"type": "review"})
	settle := func(to string) {
		for _, id := range ids {
			a.db.Exec(`UPDATE nodes SET review=? WHERE id=? AND review='pending'`, to, id) // a node the agent changed meanwhile stays unchecked
		}
		a.db.Exec(`UPDATE messages SET review=? WHERE review='pending'`, to)
		a.hub.publish(Event{"type": "review"})
	}

	// the same batch, in a form the live window can show
	bNodes, bChat, bRuns := []map[string]any{}, []map[string]any{}, []map[string]any{}
	var simIDs []int64
	var sb strings.Builder
	if len(ids) > 0 {
		sb.WriteString("## NEW OR CHANGED MEMORIES TO RE-THINK\n")
		for _, id := range ids {
			n, err := a.mem.Get(id)
			if err != nil {
				continue
			}
			sb.WriteString("\n" + a.mem.Format(*n, 12, 1500) + "\n")
			bNodes = append(bNodes, map[string]any{"id": n.ID, "kind": n.Kind, "title": n.Title})
			if sim := a.mem.Similar(id, 4, a.cfg.SimFloor+0.3); len(sim) > 0 {
				sb.WriteString("  Similar existing nodes:\n")
				for _, s := range sim {
					simIDs = append(simIDs, s.ID)
					fmt.Fprintf(&sb, "  (%.0f%% match) %s\n", a.mem.score(s.Sim), strings.ReplaceAll(a.mem.Format(s, 0, 500), "\n", "\n  "))
				}
			}
		}
	}
	if len(chat) > 0 {
		sb.WriteString("\n## UNREAD CHAT\n")
		for _, m := range chat {
			fmt.Fprintf(&sb, "[%v] %v: %s\n", m["created_at"], m["role"], clip(fmt.Sprint(m["content"]), 1500))
			bChat = append(bChat, map[string]any{"id": m["id"], "role": m["role"], "content": clip(fmt.Sprint(m["content"]), 600), "at": m["created_at"]})
		}
	}
	if len(runs) > 0 {
		sb.WriteString("\n## RUNS WHERE THE AGENT USED TOOLS (open one with read_run when it is worth learning from)\n")
		for _, r := range runs {
			line := fmt.Sprintf("- run %v: %v tool calls, %v failed, %v model calls, %v", r["run_id"], r["calls"], r["fails"], r["llm_calls"], r["status"])
			if r["learn"].(int64) == 1 {
				line += ". WORTH READING: a call failed and the same tool then worked"
			}
			if sk := a.q(`SELECT id, title FROM nodes WHERE kind='skill' AND ','||?||',' LIKE '%,'||id||',%'`, r["ctx"]); len(sk) > 0 {
				line += "; skills in its context:"
				for _, s := range sk {
					line += fmt.Sprintf(" #%v %q", s["id"], clip(fmt.Sprint(s["title"]), 40))
				}
			}
			sb.WriteString(line + "\n")
			bRuns = append(bRuns, map[string]any{"run": r["run_id"], "calls": r["calls"], "fails": r["fails"], "learn": r["learn"]})
		}
	}
	var ws string
	a.db.QueryRow(`SELECT body FROM nodes WHERE kind='working_state' ORDER BY id LIMIT 1`).Scan(&ws)
	if ws == "" {
		ws = "(empty)"
	}
	sb.WriteString("\n## CURRENT WORKING STATE\n" + ws + "\n")

	title := fmt.Sprintf("%d memories to re-think, %d unread messages, %d runs with tool use", len(ids), len(chat), len(runs))
	r := a.startRun("mindwire", title+"\n\n"+sb.String(), "mindwire")
	// the picture of this wake-up: the memories being re-thought, and the similar ones they are compared with
	var idList []string
	for _, id := range ids {
		idList = append(idList, fmt.Sprint(id))
	}
	a.db.Exec(`UPDATE runs SET ctx_node_ids=? WHERE id=?`, strings.Join(idList, ","), r.ID)
	for _, id := range simIDs {
		r.touch(id, "found")
	}
	a.saveRunStats(r)
	a.mwMu.Lock()
	a.mwBatch = Event{"run": r.ID, "title": title, "nodes": bNodes, "chat": bChat, "runs": bRuns}
	a.mwMu.Unlock()
	r.emit(a, Event{"type": "batch", "title": title, "nodes": bNodes, "chat": bChat, "runs": bRuns})
	msgs := []Msg{{Role: "system", Content: a.mindwirePrompt() + a.mwGraphNote() + "\n\nNow: " + time.Now().Format("2006-01-02 15:04 MST")}, {Role: "user", Content: sb.String()}}
	ans, err := a.loop(r, msgs, a.mwTools(), mwSteps)
	a.finishRun(r, ans, err)
	if err != nil {
		settle("unchecked")
		log.Printf("mind-wire failed (the batch is unchecked again and will be retried): %v", err)
		return false
	}
	settle("done")
	log.Printf("mind-wire: %s -> %s", title, clip(ans, 200))
	var more int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE review='unchecked' AND kind!='working_state'`).Scan(&more)
	return more > 0
}

// mwGraphNote is added to mind-wire's prompt when it has the query_graph tool.
func (a *App) mwGraphNote() string {
	if !a.mem.graphOn() {
		return ""
	}
	return `

GRAPH QUERIES: query_graph answers questions about the shape of memory in one Cypher statement. Use it when it saves guessing: before merging two nodes, see how each is connected; look for active nodes with no connections that belong with others; look for nodes with the same name. Example: MATCH (a:Memory)-[l:LINK]-(b:Memory) WHERE a.id = 12 RETURN l.rel, b.id, b.title LIMIT 20. One or two queries per wake-up are usually enough.`
}
