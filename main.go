package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type Config struct {
	BaseURL          string  `json:"base_url"`
	APIKey           string  `json:"api_key"`
	ChatModel        string  `json:"chat_model"`
	MindwireModel    string  `json:"mindwire_model"`
	EmbedModel       string  `json:"embed_model"`
	EmbedDims        int     `json:"embed_dims"`
	EmbedQueryPrefix string  `json:"embed_query_prefix"`
	TelegramToken    string  `json:"telegram_token"`
	TelegramAllowed  []int64 `json:"telegram_allowed_chat_ids"`
	Listen           string  `json:"listen"`
	WebPassword      string  `json:"web_password"`
	DataDir          string  `json:"data_dir"`
	Workspace        string  `json:"workspace"`
	Shell            string  `json:"shell"`
	MaxSteps         int     `json:"max_steps"`
	ContextTokens    int     `json:"context_tokens"`
	BackupKeep       int     `json:"backup_keep"`
	RunTokenBudget   int     `json:"run_token_budget"`       // a run is told to wrap up after this many tokens (0 = no limit)
	MindwireQuietSec int     `json:"mindwire_quiet_seconds"` // mind-wire waits for this much quiet after the last prompt
	HistoryKeepDays  int     `json:"history_keep_days"`      // raw tool output older than this is trimmed (0 = keep forever)
	RecallMinScore   int     `json:"recall_min_score"`       // lowest match score (0-100) for a memory or skill to be recalled
	RecallTop        int     `json:"recall_top"`             // how many memories, and how many skills, go into a fresh context
	SimFloor         float64 `json:"similarity_floor"`       // raw similarity the embedding model gives unrelated text; counts as a 0% match
	HistoryExchanges int     `json:"history_exchanges"`      // past user+assistant exchanges shown in a fresh context
	WhisperModel     string  `json:"whisper_model"`
}

type App struct {
	cfg        *Config
	db         *sql.DB
	llm        *LLM
	mem        *Memory
	tools      map[string]*ToolDef
	runMu      sync.Mutex // one agent run at a time
	mwSignal   chan struct{}
	hub        *Hub
	reembed    reembedState
	busy       atomic.Int32 // agent runs queued or running
	setupMu    sync.Mutex
	setupCache *Setup       // providers and model choices, see providers.go
	lastRun    atomic.Int64 // unix time of the last agent activity
	mwMu       sync.Mutex
	tgs        tgState             // the Telegram bot connection
	tgNext     map[int64]time.Time // per chat: when the next message may be sent (guarded by tgs.mu)
	localKey   string              // lets the agent's own shell commands reach this server when a password is set
	login      loginGuard          // slows down password guessing
	mwBatch    Event               // what mind-wire is reading in its current (or last) wake-up, for the live window
}

type reembedState struct {
	mu          sync.Mutex
	Running     bool
	Done, Total int
	Err         string
}

// findConfig picks the config file and the folder that relative paths start from. Without an argument it
// looks in the current folder, then next to the exe, then one folder above the exe (the app folder mindwire/
// that build.sh makes inside the project), so the agent finds its data wherever it is started from.
func findConfig() (path, base string) {
	if len(os.Args) > 1 {
		path, _ = filepath.Abs(os.Args[1])
		return path, filepath.Dir(path)
	}
	cwd, _ := os.Getwd()
	path = filepath.Join(cwd, "config.json")
	if _, err := os.Stat(path); err == nil {
		return path, cwd
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for _, d := range []string{dir, filepath.Dir(dir)} {
			p := filepath.Join(d, "config.json")
			if _, err := os.Stat(p); err == nil {
				return p, d
			}
		}
		return filepath.Join(dir, "config.json"), dir // a first start: everything is created next to the exe
	}
	return path, cwd
}

func loadConfig(path, base string) *Config {
	c := &Config{
		BaseURL: "http://localhost:11434/v1", ChatModel: "qwen3.8:latest", EmbedModel: "qwen3-embedding:8b",
		EmbedDims: 1024, Listen: "127.0.0.1:8765", DataDir: "data", Workspace: "workspace",
		MaxSteps: 30, ContextTokens: 24000, BackupKeep: 7, WhisperModel: "small",
		RunTokenBudget: 200000, MindwireQuietSec: 120, HistoryKeepDays: 30,
		RecallMinScore: 50, RecallTop: 5, SimFloor: 0.15, HistoryExchanges: 1,
	}
	b, err := os.ReadFile(path)
	if err != nil {
		log.Printf("no %s found, using defaults (copy config.example.json)", path)
	} else if err := json.Unmarshal(b, c); err != nil {
		log.Fatalf("bad %s: %v", path, err)
	}
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(base, c.DataDir)
	}
	if !filepath.IsAbs(c.Workspace) {
		c.Workspace = filepath.Join(base, c.Workspace)
	}
	return c
}

func main() {
	log.SetFlags(log.Ltime)
	cfg := loadConfig(findConfig())
	// take the port first: a second copy on the same data would double-fire schedules and fight over Telegram
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Fatalf("cannot listen on %s (is another copy already running?): %v", cfg.Listen, err)
	}
	for _, d := range []string{cfg.DataDir, cfg.Workspace, filepath.Join(cfg.Workspace, "tools"), filepath.Join(cfg.Workspace, ".tmp"), filepath.Join(cfg.Workspace, "outbox")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Fatal(err)
		}
	}
	db := openDB(filepath.Join(cfg.DataDir, "agent.db"))
	app := &App{cfg: cfg, db: db, mwSignal: make(chan struct{}, 1), hub: newHub(), localKey: randHex(24)}
	app.lastRun.Store(time.Now().Unix())
	app.llm = &LLM{app: app}
	app.mem = &Memory{app: app, vecs: map[int64][]float32{}}
	app.mem.graphStart() // opens the graph index when the exe has one, and loads what search needs into RAM
	if _, err := db.Exec(mediaSchema); err != nil {
		log.Fatalf("media schema: %v", err)
	}
	app.initTools()
	app.resetPending()
	app.writeTranscribeScript()
	_, port, _ := net.SplitHostPort(cfg.Listen)
	cmdEnv = append(cmdEnv, "MW_DATA="+filepath.ToSlash(cfg.DataDir), "MW_WORKSPACE="+filepath.ToSlash(cfg.Workspace),
		"MW_URL=http://127.0.0.1:"+port, "MW_KEY="+app.localKey) // the agent's own API, e.g. for image generation
	db.Exec(`UPDATE runs SET status='interrupted', error='process restarted' WHERE status='running'`)

	// if the embedding model changed since the vectors were made (config edit or web UI), rebuild them
	if sig := app.setting("embedded_with", ""); sig == "" {
		app.setSetting("embedded_with", app.conn().embedSig())
		go func() { app.seedSkills(); app.imageSkill(); app.graphSkill(); app.backfill() }()
	} else if sig != app.conn().embedSig() {
		go func() { app.seedSkills(); app.imageSkill(); app.graphSkill(); app.reembedAll(); app.backfill() }()
	} else {
		go func() { app.seedSkills(); app.imageSkill(); app.graphSkill(); app.backfill() }()
	}
	app.recoverSchedules()
	go app.mindwireLoop()
	go app.schedulerLoop()
	if app.tgToken() != "" {
		app.tgStart()
	}
	log.Printf("mindwire agent: web UI + OpenAI API on http://%s  (chat model %s, data in %s)", cfg.Listen, app.chatModel(), cfg.DataDir)
	go app.logHealth()
	log.Fatal(app.serveWeb(ln))
}
