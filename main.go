package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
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
	// coding mode (one task at a time, see Run.Coding): the wider limits a task that reads and changes code needs
	CodingContextTokens int     `json:"coding_context_tokens"`
	CodingMaxSteps      int     `json:"coding_max_steps"`
	CodingTokenBudget   int     `json:"coding_token_budget"`
	BackupKeep          int     `json:"backup_keep"`
	RunTokenBudget      int     `json:"run_token_budget"`       // a run is told to wrap up after this many tokens (0 = no limit)
	MindwireQuietSec    int     `json:"mindwire_quiet_seconds"` // mind-wire waits for this much quiet after the last prompt
	HistoryKeepDays     int     `json:"history_keep_days"`      // raw tool output older than this is trimmed (0 = keep forever)
	RecallMinScore      int     `json:"recall_min_score"`       // lowest match score (0-100) for a memory or skill to be recalled
	RecallTop           int     `json:"recall_top"`             // how many memories, and how many skills, go into a fresh context
	SimFloor            float64 `json:"similarity_floor"`       // raw similarity the embedding model gives unrelated text; counts as a 0% match
	HistoryExchanges    int     `json:"history_exchanges"`      // past user+assistant exchanges shown in a fresh context
	WhisperModel        string  `json:"whisper_model"`
	ExactSearchMax      int     `json:"exact_search_max"` // with fewer memories than this the full vectors are held in RAM and search compares all of them; with more, RAM holds one bit per number and the closest are compared in full from the database
}

type App struct {
	cfgp        atomic.Pointer[Config] // the configuration in use: read it with conf(); the Settings page replaces it
	base        *Config                // config.json laid over the built-in defaults: what the page's changes are laid over
	cfgPath     string
	cfgBase     string     // relative folders are taken from here
	confMu      sync.Mutex // one change of the configuration at a time
	srvMu       sync.Mutex
	handler     http.Handler
	listenErr   atomic.Value // why the page could not move to a new address, as text
	db          *sql.DB
	llm         *LLM
	mem         *Memory
	tools       map[string]*ToolDef
	runMu       sync.Mutex // one agent run at a time
	mwSignal    chan struct{}
	hub         *Hub
	reembed     reembedState
	backfilling atomic.Bool         // backfill is at work
	busy        atomic.Int32        // agent runs queued or running
	cur         atomic.Pointer[Run] // the agent run that is working now: a message that arrives meanwhile is handed to it
	setupMu     sync.Mutex
	setupCache  *Setup       // providers and model choices, see providers.go
	lastRun     atomic.Int64 // unix time of the last agent activity
	mwMu        sync.Mutex
	tgs         tgState             // the Telegram bot connection
	tgNext      map[int64]time.Time // per chat: when the next message may be sent (guarded by tgs.mu)
	tgRuns      sync.Map            // chat id -> the *Run in progress for that chat, for /stop
	localKey    string              // lets the agent's own shell commands reach this server when a password is set
	login       loginGuard          // slows down password guessing
	mwBatch     Event               // what mind-wire is reading in its current (or last) wake-up, for the live window
	mwRun       atomic.Pointer[Run] // the mind-wire run in progress, so that an arriving prompt can make it stop
	closing     atomic.Bool         // the process is shutting down: nothing new starts
	terms       terminals           // the shell commands that are running now, see terminals.go
	srv         *http.Server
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
		MaxSteps: 30, ContextTokens: 24000, BackupKeep: 7, WhisperModel: "small", ExactSearchMax: 20000,
		RunTokenBudget: 500000, MindwireQuietSec: 120, HistoryKeepDays: 30,
		CodingContextTokens: 120000, CodingMaxSteps: 80, CodingTokenBudget: 3000000,
		RecallMinScore: 50, RecallTop: 5, SimFloor: 0.15, HistoryExchanges: 1,
	}
	b, err := os.ReadFile(path)
	if err != nil {
		log.Printf("no %s: using the built-in defaults. Everything can be set on the Settings page", path)
	} else if err := json.Unmarshal(b, c); err != nil {
		log.Fatalf("bad %s: %v", path, err)
	}
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(base, c.DataDir)
	}
	return c // the workspace folder is made absolute by overlay, once the page's own choice is known
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "tool" { // the agent's file commands: `mw read`, `mw edit` ... (filetools.go)
		os.Exit(mwMain(os.Args[2:], os.Stdin, os.Stdout))
	}
	log.SetFlags(log.Ltime)
	cfgPath, cfgBase := findConfig()
	base := loadConfig(cfgPath, cfgBase)
	if err := os.MkdirAll(base.DataDir, 0o755); err != nil {
		log.Fatal(err)
	}
	// the database comes first: it holds what the Settings page changed, the address to listen on included
	db := openDB(filepath.Join(base.DataDir, "agent.db"))
	app := &App{base: base, cfgPath: cfgPath, cfgBase: cfgBase, db: db, mwSignal: make(chan struct{}, 1), hub: newHub(), localKey: randHex(24)}
	saved := app.savedConf()
	cfg, err := app.overlay(saved)
	if err != nil {
		log.Printf("the settings saved by the page cannot be read (%v): using config.json and the defaults", err)
		cfg, _ = app.overlay(nil)
	}
	app.cfgp.Store(cfg)
	if !app.localOnly() && !app.hasPassword() {
		if _, fromPage := saved["listen"]; !fromPage {
			log.Fatalf("not starting: \"listen\" is %s, which other machines can reach, and no password is set. The agent can run any command on this machine, so it does not open to a network without one. Take \"listen\" out of %s, start, set a password on the page (Settings, Sign-in), and open the page to the network there (Settings, Network access).", cfg.Listen, cfgPath)
		}
		// opened to the network on the page, and the password is gone since: stay on this machine until there is one
		c := *cfg
		_, port, _ := net.SplitHostPort(c.Listen)
		c.Listen = net.JoinHostPort("127.0.0.1", port)
		log.Printf("no password is set, so the page listens on %s only, not on the network. Set a password in Settings, Sign-in", c.Listen)
		cfg = &c
		app.cfgp.Store(cfg)
	}
	// take the port before anything runs: a second copy on the same data would double-fire schedules and fight over Telegram
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Fatalf("cannot listen on %s (is another copy already running?): %v", cfg.Listen, err)
	}
	for _, d := range workDirs(cfg) {
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Fatal(err)
		}
	}
	app.lastRun.Store(time.Now().Unix())
	app.llm = &LLM{app: app}
	app.mem = &Memory{app: app, vecs: map[int64][]float32{}}
	removeOldGraphIndex(cfg.DataDir)
	app.mem.load() // what search needs, into RAM
	if _, err := db.Exec(mediaSchema); err != nil {
		log.Fatalf("media schema: %v", err)
	}
	app.initTools()
	app.kinds() // the first time: every kind already in memory counts as approved, new ones from now on are proposals
	app.resetPending()
	app.writeTranscribeScript()
	app.setCmdEnv()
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
	if app.setting("track_since", "") == "" {
		app.setSetting("track_since", now()) // from now on every memory records how often it is recalled
	}
	go app.logHealth()
	go app.stopOnSignal()
	app.serveWeb(ln)
	select {} // stopOnSignal ends the process once everything is closed
}

// stopOnSignal shuts the agent down in order when it is asked to stop (Ctrl+C, or a service manager's stop):
// the running task is cancelled with everything it started, then the database is closed.
// A second signal ends the process at once.
func (a *App) stopOnSignal() {
	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	log.Print("stopping: ending the running task and closing the database (press Ctrl+C again to stop at once)")
	go func() { <-sig; os.Exit(1) }()
	a.closing.Store(true)
	a.hub.cancelAll()
	a.termStopAll() // what was left running in the background goes too
	free := make(chan struct{})
	go func() { a.runMu.Lock(); close(free) }() // held from here on, so nothing new starts
	select {
	case <-free:
	case <-time.After(15 * time.Second):
		log.Print("the running task did not end in time")
	}
	a.srvMu.Lock()
	a.srv.Close()
	a.srvMu.Unlock()
	a.mem.close()
	a.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	a.db.Close()
	log.Print("stopped")
	os.Exit(0)
}
