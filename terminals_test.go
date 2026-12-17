package main

import (
	"context"
	"strings"
	"testing"
)

// The agent's shell commands are counted and listed: two may stay running in the background, a third place is
// kept for the command in front, and a running one can be stopped by its id.
func TestTerminals(t *testing.T) {
	a := newTestApp(t, nil)
	if _, err := a.shell(); err != nil {
		t.Skip("no POSIX shell on this machine")
	}
	t.Cleanup(a.termStopAll)
	ctx := context.Background()
	r := a.startRun("web", "start the servers", "agent")
	bash := func(args string) (string, bool) {
		out, ok, _ := a.Execute(ctx, r, "bash", args, agentTools)
		return out, ok
	}
	for i := 0; i < maxBackground; i++ {
		if out, ok := bash(`{"command":"sleep 30","name":"dev server","background":true}`); !ok || !strings.Contains(out, "running in the background") {
			t.Fatalf("background command %d did not start: %s", i+1, out)
		}
	}
	if out, ok := bash(`{"command":"sleep 30","background":true}`); ok || !strings.Contains(out, "already running in the background") {
		t.Errorf("a background command over the limit must be refused: %s", out)
	}
	if got := a.termJSON(); len(got) != maxBackground || got[0]["name"] != "dev server" || got[0]["background"] != true {
		t.Errorf("the running commands must be listed: %v", got)
	}
	if note := a.termNote(); !strings.Contains(note, "sleep 30") {
		t.Errorf("a fresh context must be told what is still running: %q", note)
	}
	if out, ok := bash(`{"command":"echo in front"}`); !ok || !strings.Contains(out, "in front") {
		t.Errorf("one place must stay free for the command in front: %s", out)
	}
	if out, ok := bash(`{"stop":1}`); !ok || !strings.Contains(out, "stopped") {
		t.Errorf("stop: %s", out)
	}
	if got := a.termJSON(); len(got) != maxBackground-1 {
		t.Errorf("a stopped command must leave the list: %v", got)
	}
	if out, ok := bash(`{"command":"echo quick","background":true}`); !ok || !strings.Contains(out, "ended at once") || !strings.Contains(out, "quick") {
		t.Errorf("a background command that ends at once must say so and show its output: %s", out)
	}
	if out, ok := bash(`{"stop":99}`); ok {
		t.Errorf("stopping a command that is not running must fail: %s", out)
	}
	a.termStopAll()
	if got := a.termJSON(); len(got) != 0 {
		t.Errorf("nothing may be left running: %v", got)
	}
}
