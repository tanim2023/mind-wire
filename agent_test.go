package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestApp builds an agent on an empty database in a temporary folder, talking to a stand-in model server:
// embeddings are made from the words of the text, and chat requests go to the given handler.
func newTestApp(t *testing.T, chat http.HandlerFunc) *App {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		type item struct {
			Embedding []float32 `json:"embedding"`
		}
		var data []item
		for _, s := range req.Input {
			data = append(data, item{wordVec(s)})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	if chat == nil {
		chat = func(w http.ResponseWriter, r *http.Request) { stream(w, true, "ok") }
	}
	mux.HandleFunc("POST /chat/completions", chat)
	srv := httptest.NewServer(mux)
	dir := t.TempDir()
	cfg := &Config{BaseURL: srv.URL, ChatModel: "chat", EmbedModel: "embed", EmbedDims: 64, Listen: "127.0.0.1:0",
		DataDir: dir, Workspace: dir, MaxSteps: 6, ContextTokens: 24000, RunTokenBudget: 200000,
		RecallMinScore: 50, RecallTop: 5, SimFloor: 0.15, HistoryExchanges: 1, ExactSearchMax: 20000}
	db := openDB(filepath.Join(dir, "agent.db"))
	if _, err := db.Exec(mediaSchema); err != nil {
		t.Fatal(err)
	}
	app := &App{base: cfg, cfgBase: dir, cfgPath: filepath.Join(dir, "config.json"), db: db, mwSignal: make(chan struct{}, 1), hub: newHub(), localKey: "test"}
	app.cfgp.Store(cfg)
	app.llm = &LLM{app: app}
	app.mem = &Memory{app: app, vecs: map[int64][]float32{}}
	app.mem.load()
	app.initTools()
	app.kinds()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		app.mem.close()
		db.Close()
	})
	return app
}

// wordVec is a stand-in embedding: texts that share words get similar vectors.
func wordVec(s string) []float32 {
	v := make([]float32, 64)
	for _, w := range strings.Fields(strings.ToLower(s)) {
		h := fnv.New32a()
		h.Write([]byte(strings.Trim(w, ".,:;!?()\"'")))
		v[h.Sum32()%64]++
	}
	var n float64
	for _, x := range v {
		n += float64(x) * float64(x)
	}
	if n = math.Sqrt(n); n > 0 {
		for i := range v {
			v[i] = float32(float64(v[i]) / n)
		}
	}
	return v
}

// stream writes a chat answer the way an OpenAI-compatible server streams it. With finished false it stops
// in the middle: no finish reason and no end marker, as when the connection drops.
func stream(w http.ResponseWriter, finished bool, pieces ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, p := range pieces {
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": p}}}})
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	if finished {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func TestTrackMovesTheScore(t *testing.T) {
	for _, c := range []struct {
		helped, misled int
		want           float64
	}{{0, 0, 0}, {3, 0, 3}, {40, 0, 5}, {0, 1, -3}, {0, 9, -15}, {6, 2, 0}, {20, 5, 5}} {
		if got := (track{helped: c.helped, misled: c.misled}).bonus(); got != c.want {
			t.Errorf("helped %d, misled %d: bonus %v, want %v", c.helped, c.misled, got, c.want)
		}
	}
	now := time.Now().Unix()
	fresh, old := track{updated: now - 86400}, track{updated: now - 400*86400}
	if fresh.fresh(now) <= old.fresh(now) || old.fresh(now) != 0 {
		t.Errorf("a recent memory must rank ahead of an old one of the same score: %v vs %v", fresh.fresh(now), old.fresh(now))
	}
}

func TestLoginLockIsPerAddress(t *testing.T) {
	var g loginGuard
	for i := 0; i < 5; i++ {
		g.result("10.0.0.9", false)
	}
	if ok, _ := g.allowed("10.0.0.9"); ok {
		t.Error("five wrong passwords from one address must lock that address")
	}
	if ok, _ := g.allowed("10.0.0.2"); !ok {
		t.Error("another address must not be locked out by someone else's wrong passwords")
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "192.168.1.7:5555"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if ip := clientIP(r); ip != "192.168.1.7" {
		t.Errorf("a forwarded address is only believed from this machine, got %s", ip)
	}
	r.RemoteAddr = "127.0.0.1:5555"
	if ip := clientIP(r); ip != "1.2.3.4" {
		t.Errorf("a local reverse proxy's forwarded address should be used, got %s", ip)
	}
}

func TestRatingChangesSearch(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	id, _, err := a.mem.Add(ctx, "skill", "Deploy the website", "copy the build folder to the server with rsync and restart nginx", "", 0, "agent")
	if err != nil {
		t.Fatal(err)
	}
	find := func(min float64) []Node {
		res, _ := a.mem.Search(ctx, Find{Query: "deploy the website with rsync", K: 5, Min: min})
		return res
	}
	before := find(0)
	if len(before) == 0 || before[0].ID != id {
		t.Fatalf("the skill should be found, got %+v", before)
	}
	if err := a.mem.Rate(id, false, 2); err != nil {
		t.Fatal(err)
	}
	after := find(0)
	if len(after) == 0 || after[0].Score != before[0].Score-6 {
		t.Fatalf("misled by 2 should take 6 points off: before %v, after %+v", before[0].Score, after)
	}
	if got := find(before[0].Score - 3); len(got) != 0 {
		t.Errorf("a skill that sank below the bar must not be recalled, got %+v", got)
	}
	n, _ := a.mem.Get(id)
	if n.Misled != 2 || !strings.Contains(a.mem.Format(*n, 0, 100), "misled 2 times") {
		t.Errorf("the track record should be stored and shown: %+v", n)
	}
	a.mem.Recalled([]int64{id})
	if n, _ = a.mem.Get(id); n.Recalls != 1 {
		t.Errorf("recalls = %d, want 1", n.Recalls)
	}
}

func TestKindsAreProposedThenDecided(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	id, _, err := a.mem.Add(ctx, "Recipe Idea", "Lemon rice", "rice with lemon, mustard seed and curry leaves", "", 0, "agent")
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := a.mem.Get(id); n.Kind != "recipe_idea" {
		t.Fatalf("kind stored as %q, want recipe_idea", n.Kind)
	}
	if p := a.proposedKinds(); len(p) != 1 || p[0]["kind"] != "recipe_idea" {
		t.Fatalf("the new kind should wait for mind-wire, got %v", p)
	}
	r := &Run{By: "mindwire"}
	if _, err := a.reviewKind(ctx, r, "recipe_idea", "approve", "a dish the user wants to cook", ""); err != nil {
		t.Fatal(err)
	}
	if p := a.proposedKinds(); len(p) != 0 {
		t.Errorf("an approved kind is no longer proposed: %v", p)
	}
	if !strings.Contains(a.kindsText(), "recipe_idea (a dish the user wants to cook)") {
		t.Errorf("the agent should be offered the approved kind: %s", a.kindsText())
	}
	if _, err := a.reviewKind(ctx, r, "recipe_idea", "rename", "", "no_such_kind"); err == nil {
		t.Error("renaming into a kind that is not approved must be refused")
	}
	if _, err := a.reviewKind(ctx, r, "recipe_idea", "rename", "", "fact"); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.mem.Get(id); n.Kind != "fact" || n.Version != 2 {
		t.Errorf("the memory should have moved to fact with its history kept: %+v", n)
	}
	if _, err := a.reviewKind(ctx, r, "skill", "rename", "", "fact"); err == nil {
		t.Error("a built-in kind must not be renamed away")
	}
}

// A pinned rule is in every context, by name only; a rule without a scope is a memory like any other.
func TestPinnedRulesAreInEveryContext(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	if _, _, err := a.mem.Add(ctx, "rule", "Never delete files outside the workspace", "the user lost a folder once", `{"scope":"always"}`, 0, "mindwire"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.mem.Add(ctx, "rule", "Quote prices with the shop stock page", "the front page is stale", "", 0, "mindwire"); err != nil {
		t.Fatal(err)
	}
	r := a.startRun("web", "translate good morning into Portuguese", "agent")
	msgs := a.buildContext(ctx, r, "translate good morning into Portuguese")
	sys := msgs[0].Content
	if !strings.Contains(sys, "Never delete files outside the workspace (pinned)") {
		t.Errorf("a pinned rule must be in the context whatever the prompt is about:\n%s", sys)
	}
	if strings.Contains(sys, "the user lost a folder once") {
		t.Errorf("a pinned rule comes by name only:\n%s", sys)
	}
	if strings.Contains(sys, "Quote prices") {
		t.Errorf("a rule without a scope comes only when it matches:\n%s", sys)
	}
	if !strings.Contains(sys, "MEMORY KINDS") || !strings.Contains(sys, "rule (what you must always or never do") {
		t.Errorf("the kinds in use should be listed:\n%s", sys)
	}
	a.finishRun(r, "", nil)
}

func TestCutOffStreamIsNoticed(t *testing.T) {
	var calls atomic.Int32
	a := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			stream(w, false, "The answer is")
			return
		}
		stream(w, true, "The answer is 42.")
	})
	res, err := a.llm.Chat(context.Background(), a.use("agent"), []Msg{{Role: "user", Content: "hi"}}, nil, nil)
	if !errors.Is(err, errCutOff) || res == nil || res.Msg.Content != "The answer is" {
		t.Fatalf("a stream without an end must be reported with what arrived: %v %+v", err, res)
	}
	calls.Store(0)
	ans, _, err := a.Handle("web", "what is the answer")
	if err != nil || ans != "The answer is 42." || calls.Load() != 2 {
		t.Errorf("the agent should ask again once and give the whole answer: %q, %v, %d calls", ans, err, calls.Load())
	}
}

func TestStreamCutTwiceIsMarked(t *testing.T) {
	a := newTestApp(t, func(w http.ResponseWriter, r *http.Request) { stream(w, false, "Half an ans") })
	ans, _, err := a.Handle("web", "hello")
	if err != nil || !strings.HasPrefix(ans, "Half an ans") || !strings.Contains(ans, "dropped before this answer was complete") {
		t.Errorf("a twice cut-off answer must be delivered with a note, got %q, %v", ans, err)
	}
}

func TestPromptDoesNotWaitForMindwire(t *testing.T) {
	a := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "You are Mind-wire") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done() // mind-wire's model call hangs until it is cancelled
			return
		}
		stream(w, true, "hello")
	})
	id, _, err := a.mem.Add(context.Background(), "fact", "The user lives in Lisbon", "said on 2026-12-14", "", 0, "agent")
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan bool, 1)
	go func() { finished <- a.mindwireOnce() }()
	for i := 0; a.mwRun.Load() == nil; i++ {
		if i > 500 {
			t.Fatal("mind-wire did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	got := make(chan string, 1)
	go func() { ans, _, _ := a.Handle("web", "hi"); got <- ans }()
	select {
	case ans := <-got:
		if ans != "hello" {
			t.Errorf("answer %q, want hello", ans)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the prompt waited for mind-wire instead of stopping it")
	}
	<-finished
	var review, status string
	a.db.QueryRow(`SELECT review FROM nodes WHERE id=?`, id).Scan(&review)
	a.db.QueryRow(`SELECT status FROM runs WHERE channel='mindwire' ORDER BY id DESC LIMIT 1`).Scan(&status)
	if review != "unchecked" || status != "stopped" {
		t.Errorf("the interrupted batch must be read again later: memory is %q, mind-wire run is %q", review, status)
	}
}

// Cached prompt tokens are billed at about a tenth, and count as a tenth in the budget of one task.
func TestCachedTokensCountATenth(t *testing.T) {
	r := &Run{PromptTok: 210000, CachedTok: 180000, CompTok: 5000}
	if got := r.spent(); got != 30000+18000+5000 {
		t.Fatalf("spent = %d", got)
	}
	if r2 := (&Run{PromptTok: 210000, CompTok: 5000}); r2.spent() != 215000 {
		t.Fatalf("without a cache every token counts in full, got %d", r2.spent())
	}
}

// The whole of memory can be looked over, and what is out of order found, without reading the database.
func TestListAndAuditOfMemory(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	add := func(kind, title, body string) int64 {
		id, _, err := a.mem.Add(ctx, kind, title, body, "", 0, "agent")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	p := add("person", "Ana works at the bakery", "She bakes bread every morning in Aveiro.")
	f := add("fact", "The bakery opens at seven", "Opening hours of the bakery on weekdays.")
	old := add("fact", "The bakery opens at eight", "Outdated opening hours from last year.")
	lone := add("project", "Garden shed rebuild", "Wood, nails and a plan for the spring.")
	a.mem.Link(p, f, "knows", "agent")
	a.mem.Link(f, p, "knows", "agent")
	a.mem.Link(p, old, "said", "agent")
	if err := a.mem.Update(ctx, old, NodeEdit{Status: "superseded"}, "replaced", "agent"); err != nil {
		t.Fatal(err)
	}
	r := a.startRun("web", "tidy up", "agent")
	defer a.finishRun(r, "", nil)
	list, ok, _ := a.Execute(ctx, r, "search_memory", `{"list":true}`, agentTools)
	if !ok || !strings.Contains(list, "3 memories, page 1 of 1") || !strings.Contains(list, fmt.Sprintf("#%d [project] Garden shed rebuild · 0 links", lone)) || strings.Contains(list, "opens at eight") {
		t.Errorf("list of active memories:\n%s", list)
	}
	if one, _, _ := a.Execute(ctx, r, "search_memory", `{"list":true,"kind":"fact","include_superseded":true}`, agentTools); !strings.Contains(one, "opens at eight (superseded)") || strings.Contains(one, "Ana") {
		t.Errorf("list of one kind with superseded:\n%s", one)
	}
	audit, _, _ := a.Execute(ctx, r, "search_memory", `{"audit":true}`, agentTools)
	for _, want := range []string{
		fmt.Sprintf("#%d [project] Garden shed rebuild", lone),
		fmt.Sprintf("#%d -[said]-> #%d   (#%d is superseded)", p, old, old),
		fmt.Sprintf("#%d <-[knows]-> #%d", p, f),
	} {
		if !strings.Contains(audit, want) {
			t.Errorf("audit should report %q:\n%s", want, audit)
		}
	}
}

// Telegram has no tables: one becomes short labelled lines. Quotes, nested lists and blank lines stay tidy.
func TestTelegramFormatting(t *testing.T) {
	got := strings.Join(tgMessages("Prices:\n\n| Item | Price | Shop |\n|---|---|---|\n| **Bread** | 2 € | Ana |\n| Milk | 1 € | |\n\n\n\n> said `this`\n> and that\n\n- top\n  - inner\n---\n| k | v |\n|--|--|\n| a | b |"), "\n")
	for _, want := range []string{
		"<b>Bread</b>\n   Price: 2 €\n   Shop: Ana",
		"<b>Milk</b>\n   Price: 1 €\n\n",
		"<blockquote>said <code>this</code>\nand that</blockquote>",
		"• top\n   ◦ inner",
		"• <b>a</b>: b",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\n\n\n") || strings.Contains(got, "<pre>") {
		t.Errorf("no run of empty lines and no fixed-width table expected:\n%s", got)
	}
}

// The progress message names what is running now and keeps a short trail of the tools used, repeats counted.
func TestTelegramProgressText(t *testing.T) {
	trail := []tgStep{{"search_memory", 1}, {"bash", 3}}
	if got := tgProgressText("", "", trail, true, 4); got != "🔧 Running <b>bash</b>…  <i>turn 4</i>\n<code>search_memory → bash ×3</code>" {
		t.Errorf("running:\n%s", got)
	}
	if got := tgProgressText("", "Looking at <it>", trail, false, 1); got != "✍️ Writing…\n<blockquote>Looking at &lt;it&gt;</blockquote>\n<code>search_memory → bash ×3</code>" {
		t.Errorf("writing:\n%s", got)
	}
	if got := tgProgressText("", "", nil, false, 0); got != "💭 Thinking…" {
		t.Errorf("start:\n%s", got)
	}
}

// A shell command can carry a name that says what it is for; that name is what the user is shown.
func TestBashCallsCanBeNamed(t *testing.T) {
	if got := toolLabel("bash", `{"command":"npm run dev","name":"  website   dev "}`); got != "website dev" {
		t.Errorf("label = %q", got)
	}
	if toolLabel("bash", `{"command":"ls  -la"}`) != "ls -la" || toolLabel("shell", `{"stop":3}`) != "stop #3" || toolLabel("add_memory", `{"name":"x"}`) != "" {
		t.Error("without a name the label is the command, and other tools have none")
	}
}

// Anthropic's model list wants its own headers next to the usual one; other servers get only the usual one.
func TestAnthropicHeaders(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://api.anthropic.com/v1/models", nil)
	setAuth(req, Conn{BaseURL: "https://api.anthropic.com/v1/", APIKey: "k"})
	if req.Header.Get("x-api-key") != "k" || req.Header.Get("anthropic-version") == "" || req.Header.Get("Authorization") != "Bearer k" {
		t.Errorf("headers for Anthropic: %v", req.Header)
	}
	req, _ = http.NewRequest("GET", "http://localhost:11434/v1/models", nil)
	setAuth(req, Conn{BaseURL: "http://localhost:11434/v1", APIKey: "k"})
	if req.Header.Get("x-api-key") != "" || req.Header.Get("Authorization") != "Bearer k" {
		t.Errorf("headers for another server: %v", req.Header)
	}
}

// What a provider says about a model (OpenRouter's format) becomes the kind, what it reads and its prices per
// million tokens; a server that only gives names gets a kind guessed from the name.
func TestModelInfoFromProviderList(t *testing.T) {
	var d map[string]any
	json.Unmarshal([]byte(`{"id":"acme/big-1","architecture":{"input_modalities":["text","image","file"],"output_modalities":["text"]},
		"pricing":{"prompt":"0.000003","completion":"0.000015","input_cache_read":"0.0000003"},"supported_parameters":["tools","reasoning"]}`), &d)
	m := modelInfo(d)
	if !m.Known || m.Type != "chat" || strings.Join(m.Inputs, ",") != "image,pdf" || m.PriceIn != 3 || m.PriceOut != 15 || m.PriceCache != 0.3 || len(m.Efforts) != 3 {
		t.Fatalf("model read wrongly: %+v", m)
	}
	for id, want := range map[string]string{"whisper-1": "stt", "tts-1": "tts", "gpt-4o-mini-tts": "tts", "text-embedding-3-small": "embedding",
		"dall-e-3": "image", "qwen3.8:latest": "chat", "deepseek-chat": "chat", "gpt-4o-mini-transcribe": "stt", "bge-m3": "embedding"} {
		if got := guessType(id); got != want {
			t.Errorf("%s: guessed %s, want %s", id, got, want)
		}
	}
	if m := modelInfo(map[string]any{"id": "whisper-1"}); m.Known || m.Type != "stt" {
		t.Fatalf("a bare name must not count as known: %+v", m)
	}
}

// A server on this machine or network costs nothing, so it is not asked for a balance.
func TestLocalServersHaveNoCredit(t *testing.T) {
	for h, want := range map[string]bool{"localhost": true, "127.0.0.1": true, "192.168.1.20": true, "ollama": true, "api.deepseek.com": false, "openrouter.ai": false} {
		if isLocalHost(h) != want {
			t.Errorf("%s: local=%v, want %v", h, !want, want)
		}
	}
}

// A message the user sends while the agent is working is handed to the running task: the model sees it,
// labelled, on its next turn, and an answer that was being written at that moment is not the end of the run.
func TestMessageWhileWorkingReachesTheRunningTask(t *testing.T) {
	var calls atomic.Int32
	arrived, goOn := make(chan struct{}), make(chan struct{})
	var second string
	app := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			close(arrived)
			<-goOn // the model is "thinking" while the user writes
			stream(w, true, "first answer")
			return
		}
		second = string(body)
		stream(w, true, "second answer")
	})
	if r, _ := app.interject("web", "too early", nil, 0); r != nil {
		t.Fatal("a message was taken although nothing is running")
	}
	run := app.startRun("web", "do the task", "agent")
	done := make(chan string)
	go func() { ans, _ := app.execRun(run, "do the task"); done <- ans }()
	<-arrived
	got, joined := app.interject("telegram", "use the blue one instead", nil, 42)
	if got != run || !joined {
		t.Fatalf("the running task did not take the message (run %v, joined %v)", got, joined)
	}
	if _, again := app.interject("telegram", "and hurry", nil, 42); again {
		t.Fatal("the same chat joined twice")
	}
	close(goOn)
	if ans := <-done; ans != "second answer" {
		t.Fatalf("answer = %q, want the one given after the user's message", ans)
	}
	if !strings.Contains(second, "use the blue one instead") || !strings.Contains(second, "and hurry") || !strings.Contains(second, "sent from telegram") {
		t.Fatalf("the model was not shown the messages: %s", second)
	}
	if run.Answer != "second answer" {
		t.Fatalf("the run's answer for the joined chat is %q", run.Answer)
	}
	if r, _ := app.interject("web", "too late", nil, 0); r != nil {
		t.Fatal("a finished task took a message")
	}
	var users, finals int
	app.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE run_id=? AND role='user'`, run.ID).Scan(&users)
	app.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE run_id=? AND is_final=1`, run.ID).Scan(&finals)
	if users != 3 || finals != 1 {
		t.Fatalf("stored %d user messages and %d final answers, want 3 and 1", users, finals)
	}
}

// A model server that takes the request and then says nothing is given up on, with an error that says so.
func TestSilentModelIsGivenUpOn(t *testing.T) {
	oldFirst, oldIdle := firstWait, idleWait
	firstWait, idleWait = 300*time.Millisecond, 300*time.Millisecond
	defer func() { firstWait, idleWait = oldFirst, oldIdle }()
	app := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	t0 := time.Now()
	ans, _, err := app.Handle("web", "hello")
	if err == nil || !strings.Contains(err.Error(), "sent nothing") || time.Since(t0) > 4*time.Second {
		t.Fatalf("err = %v after %v (answer %q)", err, time.Since(t0), ans)
	}
}

// Coding mode is asked for with one prompt ("/code" in front, or the button on the page) and holds for that task
// only: the prompt loses the prefix, the system prompt gains the coding instructions, and the limits are wider.
func TestCodingMode(t *testing.T) {
	for in, want := range map[string]string{"/code fix the test": "fix the test", "  /code\nfix it": "fix it"} {
		if got, on := codingPrefix(in); !on || got != want {
			t.Errorf("codingPrefix(%q) = %q, %v", in, got, on)
		}
	}
	for _, in := range []string{"/code", "/codex is a tool", "what does /code do"} {
		if got, on := codingPrefix(in); on || got != in {
			t.Errorf("codingPrefix(%q) must leave the prompt alone, got %q, %v", in, got, on)
		}
	}
	var mu sync.Mutex
	var bodies []string
	a := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		stream(w, true, "done")
	})
	a.conf().CodingContextTokens, a.conf().CodingMaxSteps, a.conf().CodingTokenBudget = 100000, 50, 900000
	if _, _, err := a.Handle("web", "/code rename the helper"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Handle("web", "what time is it"); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 {
		t.Fatalf("want 2 model calls, got %d", len(bodies))
	}
	if !strings.Contains(bodies[0], "CODING MODE") || strings.Contains(bodies[0], "/code rename") {
		t.Errorf("a /code prompt must get the coding instructions and lose its prefix")
	}
	if strings.Contains(bodies[1], "CODING MODE") {
		t.Errorf("the prompt after a coding task must be a normal one again")
	}
	on, off := &Run{Coding: true}, &Run{}
	if a.contextTokens(on) != 100000 || a.maxSteps(on) != 50 || a.tokenBudget(on) != 900000 {
		t.Errorf("coding limits: %d %d %d", a.contextTokens(on), a.maxSteps(on), a.tokenBudget(on))
	}
	if a.contextTokens(off) != 24000 || a.maxSteps(off) != 6 || a.tokenBudget(off) != 200000 {
		t.Errorf("normal limits: %d %d %d", a.contextTokens(off), a.maxSteps(off), a.tokenBudget(off))
	}
}

func TestWalkFollowsOneRelation(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	add := func(kind, title, body string) int64 {
		id, _, err := a.mem.Add(ctx, kind, title, body, "", 0, "agent")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	p := add("person", "Rui fixes bicycles", "He runs a repair shop near the river.")
	shop := add("project", "The repair shop", "A small shop with two benches.")
	city := add("fact", "Rui grew up in Porto", "He moved south ten years ago.")
	a.mem.Link(p, shop, "runs", "agent")
	a.mem.Link(p, city, "born_in", "agent")

	def := a.tools["search_memory"]
	var schema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal([]byte(def.Params), &schema); err != nil {
		t.Fatal(err)
	}
	if _, ok := schema.Properties["relation"]; !ok {
		t.Error("search_memory does not tell the model about relation")
	}

	r := a.startRun("web", "who is Rui", "agent")
	walk := func(rel string) string {
		out, err := def.Fn(ctx, a, r, map[string]any{"node_ids": []any{float64(p)}, "depth": float64(1), "relation": rel})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := walk("runs"); !strings.Contains(out, "The repair shop") || strings.Contains(out, "[hop 1] #"+fmt.Sprint(city)) {
		t.Errorf("relation runs should reach only the shop:\n%s", out)
	}
	if out := walk(""); !strings.Contains(out, "[hop 1] #"+fmt.Sprint(shop)) || !strings.Contains(out, "[hop 1] #"+fmt.Sprint(city)) {
		t.Errorf("no relation should reach both:\n%s", out)
	}
}

func TestLongMemoryShowsSummaryAndReadsWhole(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	long := strings.Repeat("The boiler needs a yearly service in October. ", 40) + "END-OF-NOTES"
	id, _, err := a.mem.AddNode(ctx, NewNode{Kind: "fact", Title: "Boiler maintenance notes", Body: long, Summary: "When and how the boiler is serviced.", By: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := a.mem.Get(id)
	brief := a.mem.Format(*n, 0, 500)
	if !strings.Contains(brief, "summary: When and how the boiler is serviced.") || strings.Contains(brief, "END-OF-NOTES") ||
		!strings.Contains(brief, fmt.Sprintf("search_memory node_ids=[%d] full=true", id)) {
		t.Errorf("a long memory in a list should show its summary and how to read it:\n%s", brief)
	}
	short, _, _ := a.mem.Add(ctx, "fact", "The boiler is in the basement", "Next to the washing machine.", "", 0, "agent")
	sn, _ := a.mem.Get(short)
	if got := a.mem.Format(*sn, 0, 500); !strings.Contains(got, "Next to the washing machine.") || strings.Contains(got, "full=true") {
		t.Errorf("a short memory should be shown whole:\n%s", got)
	}

	r := a.startRun("web", "boiler", "agent")
	search := a.tools["search_memory"].Fn
	out, err := search(ctx, a, r, map[string]any{"node_ids": []any{float64(id)}, "full": true})
	if err != nil || !strings.Contains(out, "END-OF-NOTES") || !strings.Contains(out, "summary: When and how") {
		t.Errorf("full=true should give the whole memory: %v\n%s", err, out)
	}

	// a body longer than one page comes in pages
	huge := strings.Repeat("x", mwPageMax) + "SECOND-PAGE"
	if err := a.mem.Update(ctx, id, NodeEdit{Body: huge}, "longer notes", "agent"); err != nil {
		t.Fatal(err)
	}
	first, _ := search(ctx, a, r, map[string]any{"node_ids": []any{float64(id)}, "full": true})
	next := fmt.Sprintf("full=true from=%d", mwPageMax)
	if strings.Contains(first, "SECOND-PAGE") || !strings.Contains(first, next) {
		t.Errorf("the first page should end with the call for the next one (%s):\n%s", next, first[len(first)-200:])
	}
	second, _ := search(ctx, a, r, map[string]any{"node_ids": []any{float64(id)}, "full": true, "from": float64(mwPageMax)})
	if !strings.Contains(second, "SECOND-PAGE") {
		t.Errorf("the second page should hold the rest:\n%s", second)
	}

	// the summary is changed like any field and its old version is kept
	if err := a.mem.Update(ctx, id, NodeEdit{Summary: "Boiler service notes, by year."}, "clearer", "mindwire"); err != nil {
		t.Fatal(err)
	}
	if n, _ := a.mem.Get(id); n.Summary != "Boiler service notes, by year." || n.Body != huge {
		t.Errorf("summary-only update: summary %q, body kept %v", n.Summary, n.Body == huge)
	}
	var old string
	a.db.QueryRow(`SELECT summary FROM node_history WHERE node_id=? ORDER BY version DESC LIMIT 1`, id).Scan(&old)
	if old != "When and how the boiler is serviced." {
		t.Errorf("history should keep the old summary, has %q", old)
	}

	// without a summary yet: the start of the body, and for a skill, a warning to read it whole first
	sk, _, _ := a.mem.Add(ctx, "skill", "Bleed the radiators", strings.Repeat("Turn the key a quarter turn. ", 40), "", 0, "agent")
	skn, _ := a.mem.Get(sk)
	if got := a.mem.Format(*skn, 0, 700); !strings.Contains(got, "Turn the key") || !strings.Contains(got, "Read it whole before you follow it") {
		t.Errorf("a long skill without a summary should show its start and say to read it whole:\n%s", got)
	}
}

func TestHistoryPagesAndAround(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	add := func(channel, role, content string) int64 {
		res, err := a.db.Exec(`INSERT INTO messages(run_id, channel, role, content, created_at) VALUES(0,?,?,?,?)`, channel, role, content, now())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	add("web", "user", "what is the wifi password")
	add("web", "assistant", "It is on the router sticker.")
	add("mindwire", "assistant", "MIND-WIRE NOTE")
	hit := add("web", "user", "and the guest network?")
	long := add("web", "assistant", strings.Repeat("y", mwPageMax)+"TAIL")
	add("web", "user", "thanks")

	r := a.startRun("web", "history", "agent")
	hist := func(_ context.Context, a *App, r *Run, args map[string]any) (string, error) {
		return a.historyTool(r, args)
	}
	out, err := hist(ctx, a, r, map[string]any{"around": float64(hit), "limit": float64(2)})
	if err != nil {
		t.Fatal(err)
	}
	order := []string{"wifi password", "router sticker", "→ msg " + fmt.Sprint(hit), "mw history --id " + fmt.Sprint(long), "thanks"}
	at := 0
	for _, want := range order {
		i := strings.Index(out[at:], want)
		if i < 0 {
			t.Fatalf("around should show %q after the earlier lines, in order:\n%s", want, out)
		}
		at += i
	}
	if strings.Contains(out, "MIND-WIRE NOTE") {
		t.Errorf("around should leave out mind-wire's messages:\n%s", out)
	}

	page, _ := hist(ctx, a, r, map[string]any{"message_id": float64(long)})
	next := fmt.Sprintf("mw history --id %d --from %d", long, mwPageMax)
	if strings.Contains(page, "TAIL") || !strings.Contains(page, next) {
		t.Errorf("a long message should come in pages, ending with %q", next)
	}
	if rest, _ := hist(ctx, a, r, map[string]any{"message_id": float64(long), "from": float64(mwPageMax)}); !strings.Contains(rest, "TAIL") {
		t.Errorf("the next page should hold the rest:\n%s", rest)
	}
}

// streamCalls writes a streamed answer that calls tools: each pair is a tool name and its JSON arguments.
func streamCalls(w http.ResponseWriter, pairs ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for i := 0; i+1 < len(pairs); i += 2 {
		tc := map[string]any{"index": i / 2, "id": fmt.Sprintf("call_%d", i/2), "type": "function",
			"function": map[string]any{"name": pairs[i], "arguments": pairs[i+1]}}
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{tc}}}}})
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
}

// The memory panel reloads on each tool_end, while the step's other tools may still be running: what a tool
// looked up must already be saved by then, graph walks included.
func TestLookupsShowWhileTheRunGoesOn(t *testing.T) {
	waiting, release := make(chan struct{}), make(chan struct{})
	saved := agentTools
	agentTools = append(append([]string{}, agentTools...), "slow_step")
	t.Cleanup(func() { agentTools = saved })

	var a *App
	var walkFrom int64
	var calls atomic.Int32
	a = newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			streamCalls(w, "search_memory", fmt.Sprintf(`{"node_ids":[%d],"depth":1}`, walkFrom), "slow_step", `{}`)
			return
		}
		stream(w, true, "done")
	})
	a.reg("slow_step", "test: a tool that takes a while", `{"type":"object","properties":{}}`,
		func(ctx context.Context, a *App, r *Run, args map[string]any) (string, error) {
			close(waiting)
			<-release
			return "ok", nil
		})
	ctx := context.Background()
	garden, _, _ := a.mem.Add(ctx, "project", "Garden pond project", "Digging a small pond behind the shed.", "", 0, "agent")
	pump, _, _ := a.mem.Add(ctx, "fact", "Solar pump model", "The pond uses a 20 watt solar pump.", "", 0, "agent")
	a.mem.Link(garden, pump, "uses", "agent")
	walkFrom = garden

	run := a.startRun("web", "Garden pond project", "agent")
	done := make(chan struct{})
	go func() { a.execRun(run, "Garden pond project"); close(done) }()
	<-waiting // the walk has ended and sent tool_end; the step's second tool is still running
	how := map[int64]map[string]any{}
	for _, n := range a.runMemory(run.ID)["nodes"].([]map[string]any) {
		how[n["id"].(int64)] = n
	}
	close(release)
	<-done
	if n := how[pump]; n == nil || n["how"] != "found" {
		t.Errorf("a node reached by a graph walk should show as looked up while the run goes on, got %v", n)
	}
	if n := how[garden]; n == nil || (n["how"] == "recalled") != (n["looked"] == true) {
		t.Errorf("the start of the walk should be looked up, or in the context with the looked-up ring, got %v", n)
	}
}
