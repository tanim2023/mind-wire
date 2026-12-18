package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// A reminder can have its own model: the agent is offered the choice only when there is one to make, a model it
// names out of habit (its own) does not pin the reminder, and a model that has left Settings does not stop it.
func TestReminderRunsOnItsOwnModel(t *testing.T) {
	var mu sync.Mutex
	var asked []string // the model of each chat request
	a := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		asked = append(asked, req.Model)
		mu.Unlock()
		stream(w, true, "done")
	})
	last := func() string {
		mu.Lock()
		defer mu.Unlock()
		if len(asked) == 0 {
			return ""
		}
		return asked[len(asked)-1]
	}
	schema := func() string { return string(a.schemas([]string{"reminder"})[0]) }

	if strings.Contains(schema(), `"model"`) {
		t.Fatal("with one chat model there is nothing to choose, yet the tool offers a model")
	}
	s := a.setup()
	s.Providers[0].Models = append(s.Providers[0].Models, ModelDef{ID: "small", Type: "chat", Efforts: []string{"low"}})
	a.saveSetup(s)
	if sc := schema(); !strings.Contains(sc, `"enum":["chat","small"]`) || !json.Valid([]byte(sc)) {
		t.Fatalf("the tool does not offer the two models: %s", sc)
	}

	stored := func(id int64) (model, effort string) {
		a.db.QueryRow(`SELECT model, effort FROM schedules WHERE id=?`, id).Scan(&model, &effort)
		return
	}
	add := func(by, model, effort string) int64 {
		t.Helper()
		id, err := a.addSchedule(Schedule{Title: "Check", Note: "say hello", At: time.Now().Add(time.Hour), By: by, Model: model, Effort: effort})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	if _, err := a.addSchedule(Schedule{Note: "x", At: time.Now().Add(time.Hour), By: "agent", Model: "huge"}); err == nil || !strings.Contains(err.Error(), "chat, small") {
		t.Fatalf("an unknown model should be refused with the choices: %v", err)
	}
	if m, _ := stored(add("agent", "chat", "")); m != "" {
		t.Fatalf("the agent naming its own model pinned the reminder to %q", m)
	}
	if m, _ := stored(add("user", "p1/chat", "")); m != "p1/chat" {
		t.Fatalf("the user's choice of the agent's model was not kept: %q", m)
	}
	id := add("agent", "small", "extreme") // not a level of this model
	if m, e := stored(id); m != "p1/small" || e != "" {
		t.Fatalf("stored %q with thinking %q", m, e)
	}

	// through the tool, as the agent sets it
	r := a.startRun("web", "remind me", "agent")
	res, ok, _ := a.Execute(r.ctx, r, "reminder", `{"action":"add","note":"say hello","in_minutes":30,"model":"small"}`, agentTools)
	if !ok || !strings.Contains(res, "on the model small") {
		t.Fatalf("add with a model: %s", res)
	}
	if res, _, _ = a.Execute(r.ctx, r, "reminder", `{"action":"list"}`, agentTools); !strings.Contains(res, "model small") {
		t.Fatalf("the list does not name the model: %s", res)
	}
	a.finishRun(r, "ok", nil)

	a.runSchedule(id, "Check", "say hello", false)
	if last() != "small" {
		t.Fatalf("the reminder asked %q, not its own model", last())
	}
	var model string
	a.db.QueryRow(`SELECT r.model FROM runs r JOIN schedules s ON s.last_run_id=r.id WHERE s.id=?`, id).Scan(&model)
	if model != "small" {
		t.Fatalf("the run is recorded with the model %q", model)
	}

	other := add("user", "", "")
	a.runSchedule(other, "Check", "say hello", false)
	if last() != "chat" {
		t.Fatalf("a reminder without a model asked %q", last())
	}

	// the model leaves Settings: the reminder still runs, on the agent's model
	s = a.setup()
	s.Providers[0].Models = s.Providers[0].Models[:len(s.Providers[0].Models)-1]
	a.saveSetup(s)
	if u, note := a.scheduleUse(id); u.Model != "chat" || !strings.Contains(note, "small") {
		t.Fatalf("after the model was removed: %q, note %q", u.Model, note)
	}
	a.runSchedule(id, "Check", "say hello", false)
	if last() != "chat" {
		t.Fatalf("after the model was removed the reminder asked %q", last())
	}
}
