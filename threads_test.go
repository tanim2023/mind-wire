package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Open threads and narrow rules reach the context only when they match the request; general rules always do.
// A closed thread is not shown, and only a thread can be closed.
func TestThreadsAndNarrowRulesComeOnlyWhenRelevant(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	add := func(kind, title, body, meta string) int64 {
		id, _, err := a.mem.Add(ctx, kind, title, body, meta, 0, "agent")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	add("rule", "Never delete files outside the workspace", "the user lost a folder once", `{"scope":"always"}`)
	add("rule", "Check the shop stock page before quoting a headphones price", "prices on the shop front page are stale", "")
	headphones := add("thread", "Headphones price at the shop", "find the cheapest headphones price at the shop", "")
	add("thread", "Christmas lunch reply", "reply to the office about the Christmas lunch", `{"due":"2026-12-15"}`)

	context := func(prompt string) string {
		r := a.startRun("web", prompt, "agent")
		defer a.finishRun(r, "", nil)
		return a.buildContext(ctx, r, prompt)[0].Content
	}

	sys := context("what is the cheapest headphones price at the shop")
	for _, want := range []string{"Never delete files outside the workspace", "Check the shop stock page", "OPEN THREADS (", "Headphones price at the shop"} {
		if !strings.Contains(sys, want) {
			t.Errorf("context for a headphones question should hold %q:\n%s", want, sys)
		}
	}
	if strings.Contains(sys, "Christmas lunch") {
		t.Errorf("a thread that does not match the request must stay out of the context:\n%s", sys)
	}
	if n := strings.Count(sys, "Headphones price at the shop"); n != 1 {
		t.Errorf("the thread should appear once (not again under memories), found %d times:\n%s", n, sys)
	}

	// a short follow-up still finds its thread through the last exchange
	if sys = context("ok, do it"); !strings.Contains(sys, "Headphones price at the shop") {
		t.Errorf("a follow-up should keep the thread of the last exchange:\n%s", sys)
	}

	a.newConversation("web")
	sys = context("translate good morning into Portuguese")
	if !strings.Contains(sys, "Never delete files outside the workspace") {
		t.Errorf("a general rule belongs in every context:\n%s", sys)
	}
	if strings.Contains(sys, "Check the shop stock page") || strings.Contains(sys, "OPEN THREADS (") {
		t.Errorf("narrow rules and threads must not come with an unrelated request:\n%s", sys)
	}

	if err := a.mem.Update(ctx, headphones, NodeEdit{Status: "closed"}, "bought them", "agent"); err != nil {
		t.Fatal(err)
	}
	if sys = context("what is the cheapest headphones price at the shop"); strings.Contains(sys, "Headphones price at the shop") {
		t.Errorf("a closed thread must not be shown:\n%s", sys)
	}
	if !strings.Contains(a.openThreadsText(), "Christmas lunch reply") || strings.Contains(a.openThreadsText(), "Headphones") {
		t.Errorf("mind-wire's list should hold the open thread only:\n%s", a.openThreadsText())
	}
	if err := a.mem.Update(ctx, headphones, NodeEdit{Status: "active"}, "they broke, looking again", "agent"); err != nil {
		t.Errorf("a closed thread can be reopened: %v", err)
	}

	// a rule that matches a command comes with that command's result, once per run
	db := add("rule", "Never sqlite3 agent.db", "", "")
	r := a.startRun("web", "check something", "agent")
	a.buildContext(ctx, r, "check something")
	if got := a.rulesForAction(ctx, r, `{"command":"sqlite3 agent.db"}`); !strings.Contains(got, fmt.Sprintf("#%d Never sqlite3 agent.db", db)) {
		t.Errorf("a command that matches a rule should bring it, got %q", got)
	}
	if got := a.rulesForAction(ctx, r, `{"command":"sqlite3 agent.db"}`); got != "" {
		t.Errorf("a rule already shown in this run should not come again, got %q", got)
	}
	if got := a.rulesForAction(ctx, r, `{"command":"ls -la outbox"}`); got != "" {
		t.Errorf("an unrelated command should bring no rule, got %q", got)
	}
	a.finishRun(r, "", nil)

	fact := add("fact", "The user lives in Aveiro", "", "")
	if err := a.mem.Update(ctx, fact, NodeEdit{Status: "closed"}, "test", "agent"); err == nil {
		t.Errorf("only a thread can be closed")
	}
}
