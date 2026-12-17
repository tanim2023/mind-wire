package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func confValue(a *App, key string) any {
	for _, f := range a.confJSON()["fields"].([]map[string]any) {
		if f["key"] == key {
			return f["value"]
		}
	}
	return nil
}

// What the page saves is laid over config.json, takes effect at once, survives a restart, and can be put back.
func TestSettingsFromThePage(t *testing.T) {
	a := newTestApp(t, nil)
	if err := a.saveConf(map[string]any{"values": map[string]any{"max_steps": 12.0, "similarity_floor": 0.3, "shell": " bash ", "whisper_model": "base"}}); err != nil {
		t.Fatal(err)
	}
	c := a.conf()
	if c.MaxSteps != 12 || c.SimFloor != 0.3 || c.Shell != "bash" || c.WhisperModel != "base" {
		t.Fatalf("the change is not in use: %+v", c)
	}
	if c.RecallTop != 5 || c.EmbedDims != 64 || c.DataDir != a.base.DataDir {
		t.Fatalf("a setting that was not sent changed: %+v", c)
	}
	if a.base.MaxSteps != 6 || confValue(a, "max_steps") != 12.0 {
		t.Fatalf("config.json's own value must stay known: base %d, shown %v", a.base.MaxSteps, confValue(a, "max_steps"))
	}
	// a restart reads the same from the database
	again, err := a.overlay(a.savedConf())
	if err != nil || again.MaxSteps != 12 || again.Shell != "bash" {
		t.Fatalf("after a restart: %+v, %v", again, err)
	}
	// null puts a setting back; the others stay
	if err := a.saveConf(map[string]any{"values": map[string]any{"max_steps": nil}}); err != nil {
		t.Fatal(err)
	}
	if c := a.conf(); c.MaxSteps != 6 || c.Shell != "bash" {
		t.Fatalf("after putting one back: %+v", c)
	}
	// nothing is saved when any part is wrong
	for _, bad := range []map[string]any{
		{"max_steps": 0.0}, {"max_steps": 2.5}, {"max_steps": "many"}, {"recall_min_score": 101.0}, {"similarity_floor": 1.0},
		{"workspace": " "}, {"data_dir": "x"}, {"api_key": "x"}, {"web_password": "x"}, {"listen": "0.0.0.0:1"}, {"nonsense": nil},
		{"recall_top": 3.0, "backup_keep": 0.0},
	} {
		if err := a.saveConf(map[string]any{"values": bad}); err == nil {
			t.Errorf("%v should be refused", bad)
		}
	}
	if c := a.conf(); c.RecallTop != 5 || c.MaxSteps != 6 {
		t.Fatalf("a refused change was partly applied: %+v", c)
	}
	// a new workspace folder is made, with what the agent expects in it, and its commands are told
	ws := filepath.Join(t.TempDir(), "other", "place")
	if err := a.saveConf(map[string]any{"values": map[string]any{"workspace": ws}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws, "outbox")); err != nil || a.conf().Workspace != ws {
		t.Fatalf("the new workspace was not made: %v", err)
	}
	if env := strings.Join(cmdEnv(), "\n"); !strings.Contains(env, "MW_WORKSPACE="+filepath.ToSlash(ws)) {
		t.Errorf("commands are not told about the new workspace:\n%s", env)
	}
	// the mode of vector search follows its setting
	if !a.mem.vecsHeld.Load() {
		t.Fatal("the test starts in exact mode")
	}
	if err := a.saveConf(map[string]any{"values": map[string]any{"exact_search_max": 0.0}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; a.mem.vecsHeld.Load() && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if a.mem.vecsHeld.Load() {
		t.Error("search did not change to compact mode")
	}
}

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// asOtherMachine asks for the page the way a browser on another machine does: by this machine's network name.
func asOtherMachine(addr string) int {
	req, _ := http.NewRequest("GET", "http://"+addr+"/api/auth", nil)
	req.Host = "192.168.1.50:8765"
	r, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		return 0
	}
	r.Body.Close()
	return r.StatusCode
}

func pageAnswers(addr string) bool {
	c := http.Client{Timeout: 2 * time.Second}
	for range 40 {
		if r, err := c.Get("http://" + addr + "/api/auth"); err == nil {
			io.Copy(io.Discard, r.Body)
			r.Body.Close()
			return r.StatusCode == 200
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// The page can be opened to the network and moved to another port while the agent runs, but never without a password.
func TestNetworkAccessFromThePage(t *testing.T) {
	a := newTestApp(t, nil)
	p1, p2 := freePort(t), freePort(t)
	local := func(p int) string { return fmt.Sprintf("127.0.0.1:%d", p) }
	c := *a.conf()
	c.Listen = local(p1)
	a.base = &c
	a.cfgp.Store(&c)
	ln, err := net.Listen("tcp", c.Listen)
	if err != nil {
		t.Fatal(err)
	}
	a.serveWeb(ln)
	t.Cleanup(func() { a.srvMu.Lock(); a.srv.Close(); a.srvMu.Unlock() })
	if !pageAnswers(local(p1)) {
		t.Fatal("the page does not answer")
	}
	if j := a.confJSON(); j["access"] != "local" || j["port"] != p1 {
		t.Fatalf("the page reports %v on port %v", j["access"], j["port"])
	}
	if err := a.saveConf(map[string]any{"access": "network"}); err == nil || a.conf().Listen != local(p1) {
		t.Fatalf("opened to the network without a password: %v, %s", err, a.conf().Listen)
	}
	if err := a.saveConf(map[string]any{"access": "local", "port": 70000.0}); err == nil {
		t.Fatal("port 70000 was accepted")
	}
	// a port that is taken changes nothing
	taken, err := net.Listen("tcp", local(p2))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.saveConf(map[string]any{"access": "local", "port": float64(p2)}); err == nil || a.conf().Listen != local(p1) || !pageAnswers(local(p1)) {
		t.Fatalf("a taken port: %v, now on %s", err, a.conf().Listen)
	}
	taken.Close()
	// another port: the new one answers, the old one stops
	if err := a.saveConf(map[string]any{"access": "local", "port": float64(p2)}); err != nil {
		t.Fatal(err)
	}
	if a.conf().Listen != local(p2) || !pageAnswers(local(p2)) {
		t.Fatalf("the page did not move to port %d", p2)
	}
	if env := strings.Join(cmdEnv(), "\n"); !strings.Contains(env, fmt.Sprintf("MW_URL=http://127.0.0.1:%d", p2)) {
		t.Errorf("the agent's commands still have the old address:\n%s", env)
	}
	gone := false
	for i := 0; i < 40 && !gone; i++ {
		conn, err := net.DialTimeout("tcp", local(p1), time.Second)
		if gone = err != nil; !gone {
			conn.Close()
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !gone {
		t.Errorf("the old port %d still answers", p1)
	}
	// with a password, the same port opens to the network, and this machine still reaches it
	a.setSetting("web_pass", "salt:"+hashPass("long enough", "salt"))
	if err := a.saveConf(map[string]any{"access": "network"}); err != nil {
		t.Fatal(err)
	}
	if a.conf().Listen != fmt.Sprintf("0.0.0.0:%d", p2) {
		t.Fatalf("listening on %s", a.conf().Listen)
	}
	time.Sleep(700 * time.Millisecond) // the old address is closed just after the request is answered
	if !pageAnswers(local(p2)) {
		t.Fatal("after opening to the network the page does not answer on this machine")
	}
	if code := asOtherMachine(local(p2)); code != 200 {
		t.Fatalf("opened to the network, but a request by this machine's network name got %d", code)
	}
	if j := a.confJSON(); j["access"] != "network" || j["listen_error"] != "" {
		t.Fatalf("the page reports %v, error %q", j["access"], j["listen_error"])
	}
	// and back to this machine only
	if err := a.saveConf(map[string]any{"access": "local"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	if a.conf().Listen != local(p2) || !pageAnswers(local(p2)) {
		t.Fatalf("back to this machine only: listening on %s", a.conf().Listen)
	}
	if code := asOtherMachine(local(p2)); code != 403 {
		t.Fatalf("on this machine only, a request by another name must be refused, got %d", code)
	}
}

// A thinking level can be chosen for any chat model, marked or not. A server that refuses the level is asked
// again without it, and is not sent one again.
func TestThinkingLevelForAnyModel(t *testing.T) {
	var sent []string // the level each chat request carried ("" for none)
	refuse := false
	a := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &req)
		level, _ := req["reasoning_effort"].(string)
		sent = append(sent, level)
		if refuse && level != "" {
			http.Error(w, `{"error":"unknown parameter reasoning_effort"}`, 400)
			return
		}
		stream(w, true, "ok")
	})
	model := a.setup().Agent.Model
	if u := a.use("agent"); len(u.Def.Efforts) != 0 || u.Effort != "" {
		t.Fatalf("the test model must start with no levels marked and none chosen: %+v", u)
	}
	if got := a.setupView()["agent_efforts"].([]string); strings.Join(got, ",") != "low,medium,high" {
		t.Fatalf("levels offered for a model with none marked: %v", got)
	}
	if err := a.setRole("agent", model, "high"); err != nil {
		t.Fatal(err)
	}
	ask := func() error {
		_, err := a.llm.chatStream(context.Background(), a.use("agent"), []Msg{{Role: "user", Content: "hi"}}, nil, func(string, string) {}, func(bool) {})
		return err
	}
	if err := ask(); err != nil || len(sent) != 1 || sent[0] != "high" {
		t.Fatalf("the chosen level was not sent: %v, %v", sent, err)
	}
	// a level the model does not offer is not sent: marked levels still decide
	if err := a.setRole("agent", model, "extreme"); err != nil {
		t.Fatal(err)
	}
	if err := ask(); err != nil || sent[1] != "" {
		t.Fatalf("an unknown level was sent: %v, %v", sent, err)
	}
	// the server refuses the level: the answer still comes, and the level is not sent to it again
	a.setRole("agent", model, "medium")
	refuse, sent = true, nil
	if err := ask(); err != nil || strings.Join(sent, ",") != "medium," {
		t.Fatalf("a refused level must be followed by one request without it: %q, %v", sent, err)
	}
	if err := ask(); err != nil || strings.Join(sent, ",") != "medium,," {
		t.Fatalf("the refused level was sent again: %q, %v", sent, err)
	}
}
