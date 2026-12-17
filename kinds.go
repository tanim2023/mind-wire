package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Kinds are not a fixed list. A few are built in; the agent may store a memory under a new kind of its own when
// none fits. Such a kind is provisional until mind-wire has looked at it: it either approves the kind and writes
// down what it means, or folds its memories into an existing kind. The approved kinds, with their meanings, are
// shown to the agent in every context, so the vocabulary grows with use and stays tidy.

var builtinKinds = [][2]string{
	{"fact", "something true about the user or their world"},
	{"preference", "how the user likes things done"},
	{"person", "someone the user knows or deals with"},
	{"project", "ongoing work with a goal"},
	{"decision", "something that was decided, and why"},
	{"skill", "a proven way to do a task in the shell: the exact commands and the pitfalls"},
	{"rule", "what you must always or never do; store one when the user corrects how you work"},
	{"task_state", "where an unfinished task stands, so it can continue from a fresh context"},
	{"thread", "something left open with the user (a question to answer, a step to take, a follow-up); close it when done"},
}

// fixedKinds have a job in the program itself and cannot be renamed away.
var fixedKinds = map[string]bool{"skill": true, "rule": true, "task_state": true, "thread": true, "working_state": true}

// kinds returns the approved kinds with their meanings. The first time, every kind already in memory is taken
// as approved (without a meaning), so an existing memory is not questioned all at once.
func (a *App) kinds() map[string]string {
	m := map[string]string{}
	if json.Unmarshal([]byte(a.setting("kinds", "")), &m) != nil || len(m) == 0 {
		m = map[string]string{}
		for _, r := range a.q(`SELECT DISTINCT kind FROM nodes WHERE kind!='working_state'`) {
			if k := fmt.Sprint(r["kind"]); k != "" {
				m[k] = ""
			}
		}
		for _, b := range builtinKinds {
			m[b[0]] = b[1]
		}
		a.saveKinds(m)
	}
	for _, b := range builtinKinds {
		if m[b[0]] == "" {
			m[b[0]] = b[1]
		}
	}
	return m
}

func (a *App) saveKinds(m map[string]string) {
	b, _ := json.Marshal(m)
	a.setSetting("kinds", string(b))
}

// kindsText lists the approved kinds for the agent: the built-in ones first, then the ones that grew with use.
func (a *App) kindsText() string {
	m := a.kinds()
	var parts, custom []string
	for _, b := range builtinKinds {
		parts = append(parts, b[0]+" ("+b[1]+")")
		delete(m, b[0])
	}
	for k := range m {
		custom = append(custom, k)
	}
	sort.Strings(custom)
	for _, k := range custom {
		if m[k] != "" {
			k += " (" + clip(m[k], 80) + ")"
		}
		parts = append(parts, k)
	}
	return strings.Join(parts, "; ")
}

// proposedKinds are kinds the agent used that mind-wire has not decided on yet, with a few examples of each.
func (a *App) proposedKinds() []map[string]any {
	ok := a.kinds()
	var out []map[string]any
	for _, r := range a.q(`SELECT kind, COUNT(*) n FROM nodes WHERE status='active' AND kind!='working_state' GROUP BY kind ORDER BY kind`) {
		k := fmt.Sprint(r["kind"])
		if _, known := ok[k]; known || k == "" {
			continue
		}
		var ex []string
		for _, n := range a.q(`SELECT id, title FROM nodes WHERE kind=? AND status='active' ORDER BY id DESC LIMIT 3`, k) {
			ex = append(ex, fmt.Sprintf("#%v %q", n["id"], clip(fmt.Sprint(n["title"]), 60)))
		}
		out = append(out, map[string]any{"kind": k, "n": r["n"], "examples": strings.Join(ex, ", ")})
	}
	return out
}

// reviewKind is mind-wire's decision on a kind: approve it with a meaning, or rename every memory of that kind
// to another kind (each memory keeps its history).
func (a *App) reviewKind(ctx context.Context, r *Run, kind, action, meaning, into string) (string, error) {
	kind, into = normKind(kind), normKind(into)
	if kind == "" {
		return "", fmt.Errorf("kind is required")
	}
	m := a.kinds()
	switch action {
	case "approve":
		if strings.TrimSpace(meaning) == "" {
			return "", fmt.Errorf("give the meaning: one short sentence saying what belongs under %q", kind)
		}
		m[kind] = clip(strings.TrimSpace(meaning), 200)
		a.saveKinds(m)
		return fmt.Sprintf("kind %q approved", kind), nil
	case "rename":
		if fixedKinds[kind] {
			return "", fmt.Errorf("%q is built in and cannot be renamed", kind)
		}
		if _, known := m[into]; !known || into == kind {
			var names []string
			for k := range m {
				names = append(names, k)
			}
			sort.Strings(names)
			return "", fmt.Errorf("into must be an approved kind other than %q: %s", kind, strings.Join(names, ", "))
		}
		n := 0
		for _, row := range a.q(`SELECT id FROM nodes WHERE kind=?`, kind) {
			id := row["id"].(int64)
			if err := a.mem.Update(ctx, id, NodeEdit{Kind: into}, "kind "+kind+" folded into "+into, "mindwire"); err == nil {
				n++
				r.touch(id, "updated")
			}
		}
		delete(m, kind)
		a.saveKinds(m)
		r.MemWrites += n
		return fmt.Sprintf("%d memories moved from kind %q to %q", n, kind, into), nil
	}
	return "", fmt.Errorf("action must be approve or rename")
}
