package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Everything config.json can set, the Settings page can set too. What the page saves is kept in the database
// (setting "config", the changed values only) and laid over config.json, which is laid over the built-in
// defaults; so config.json is optional. Only the data folder cannot be set here, since the database that would
// hold the setting is in it. A change takes effect at once, the address the page listens on included.

// confField is one setting the page can change. Key is its name in config.json.
type confField struct {
	Key   string  `json:"key"`
	Group string  `json:"group"`
	Label string  `json:"label"`
	Help  string  `json:"help"`
	Type  string  `json:"type"` // int, float or text
	Min   float64 `json:"min"`
	Max   float64 `json:"max"`
}

var confFields = []confField{
	{"workspace", "Folders and shell", "Workspace folder", "Where the agent works: its shell starts here, and its tools, files and outbox are inside.", "text", 0, 0},
	{"shell", "Folders and shell", "Shell", "The program that runs the agent's commands. Leave empty to have it found (Git Bash on Windows, sh elsewhere).", "text", 0, 0},

	{"max_steps", "One task", "Turns", "How many times the model may act in one task. It is warned 3 turns before the end.", "int", 3, 500},
	{"context_tokens", "One task", "Context size (tokens)", "How much the agent keeps in front of it while working. Older tool output is shortened to stay under it.", "int", 4000, 2000000},
	{"run_token_budget", "One task", "Token budget", "The agent is told to wrap up after this many tokens in one task. 0 means no limit.", "int", 0, 100000000},

	{"coding_max_steps", "One task in coding mode", "Turns", "Coding mode (/code) uses these wider limits, never narrower than the usual ones.", "int", 3, 2000},
	{"coding_context_tokens", "One task in coding mode", "Context size (tokens)", "", "int", 4000, 2000000},
	{"coding_token_budget", "One task in coding mode", "Token budget", "", "int", 0, 1000000000},

	{"recall_top", "What the agent recalls", "Memories of one kind", "At most this many memories of one kind go into a fresh context, and twice this plus 2 in all.", "int", 1, 20},
	{"recall_min_score", "What the agent recalls", "Lowest match (0 to 100)", "A memory is recalled only when it matches the message at least this well.", "int", 0, 100},
	{"similarity_floor", "What the agent recalls", "Similarity counted as no match", "Embedding models give even unrelated text some similarity. Raise this if unrelated memories show up, lower it if relevant ones are missed.", "float", 0, 0.9},
	{"history_exchanges", "What the agent recalls", "Past exchanges shown", "How many of the last question-and-answer pairs the agent sees with a new message.", "int", 0, 10},
	{"exact_search_max", "What the agent recalls", "Exact search up to (memories)", "With fewer memories than this, search compares the full vectors held in RAM. With more, it keeps one bit per number in RAM and reads the closest from the database. 0 means always the second way.", "int", 0, 100000000},

	{"mindwire_quiet_seconds", "Housekeeping", "Mind-wire waits (seconds)", "Quiet time after your last message before mind-wire may wake.", "int", 0, 86400},
	{"history_keep_days", "Housekeeping", "Keep raw tool output (days)", "Tool output and model thinking older than this are trimmed once a day; messages, answers and memories are kept. 0 means keep everything.", "int", 0, 36500},
	{"backup_keep", "Housekeeping", "Backups kept", "One backup is made a day; the newest this many are kept.", "int", 1, 3650},
	{"whisper_model", "Housekeeping", "Speech model size", "The local model that transcribes audio files: tiny, base, small, medium or large-v3. Larger is slower and more accurate.", "text", 0, 0},
}

func (a *App) conf() *Config { return a.cfgp.Load() }

// savedConf is what the page has changed: config.json keys with their values.
func (a *App) savedConf() map[string]any {
	m := map[string]any{}
	json.Unmarshal([]byte(a.setting("config", "")), &m)
	return m
}

// overlay gives the configuration with the saved changes laid over what config.json and the defaults give.
func (a *App) overlay(over map[string]any) (*Config, error) {
	c := *a.base
	b, _ := json.Marshal(over)
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(c.Workspace) {
		c.Workspace = filepath.Join(a.cfgBase, c.Workspace)
	}
	return &c, nil
}

// checkConf checks one value sent by the page and gives it in the form it is saved in.
func checkConf(key string, v any) (any, error) {
	for _, f := range confFields {
		if f.Key != key {
			continue
		}
		switch f.Type {
		case "text":
			s, ok := v.(string)
			if s = strings.TrimSpace(s); !ok || (key == "workspace" && s == "") || len(s) > 500 {
				return nil, fmt.Errorf("%s: a text is needed", f.Label)
			}
			return s, nil
		default:
			n, ok := v.(float64)
			if !ok || math.IsNaN(n) {
				return nil, fmt.Errorf("%s (%s): a number is needed", f.Label, f.Group)
			}
			if f.Type == "int" && n != math.Trunc(n) {
				return nil, fmt.Errorf("%s (%s): a whole number is needed", f.Label, f.Group)
			}
			if n < f.Min || n > f.Max {
				return nil, fmt.Errorf("%s (%s): it must be from %v to %v", f.Label, f.Group, f.Min, f.Max)
			}
			return n, nil
		}
	}
	return nil, fmt.Errorf("%q is not a setting", key)
}

func workDirs(c *Config) []string {
	return []string{c.Workspace, filepath.Join(c.Workspace, "tools"), filepath.Join(c.Workspace, ".tmp"), filepath.Join(c.Workspace, "outbox")}
}

// confJSON is the settings as the page shows them: every field with its value now and the value it has when
// the page has not changed it.
func (a *App) confJSON() map[string]any {
	asMap := func(c *Config) map[string]any {
		m := map[string]any{}
		b, _ := json.Marshal(c)
		json.Unmarshal(b, &m)
		return m
	}
	base, _ := a.overlay(nil)
	now, was := asMap(a.conf()), asMap(base)
	fields := make([]map[string]any, len(confFields))
	for i, f := range confFields {
		fields[i] = map[string]any{"key": f.Key, "group": f.Group, "label": f.Label, "help": f.Help, "type": f.Type, "min": f.Min, "max": f.Max,
			"value": now[f.Key], "base": was[f.Key]}
	}
	host, port, _ := net.SplitHostPort(a.conf().Listen)
	access := "network"
	if isLoopback(host) {
		access = "local"
	}
	file := ""
	if _, err := os.Stat(a.cfgPath); err == nil {
		file = a.cfgPath
	}
	p, _ := strconv.Atoi(port)
	errText, _ := a.listenErr.Load().(string)
	return map[string]any{"fields": fields, "access": access, "port": p, "addresses": lanAddresses(port), "password_set": a.hasPassword(),
		"data_dir": a.conf().DataDir, "config_file": file, "listen_error": errText}
}

// lanAddresses are the addresses other devices on the network can open the page at.
func lanAddresses(port string) []string {
	out := []string{}
	addrs, _ := net.InterfaceAddrs()
	for _, ad := range addrs {
		if n, ok := ad.(*net.IPNet); ok && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() && n.IP.To4() != nil {
			out = append(out, "http://"+net.JoinHostPort(n.IP.String(), port))
		}
	}
	return out
}

// saveConf applies what the page sent: values (a null puts a setting back to what config.json or the default
// gives) and, when access is given, who can reach the page and on which port. Nothing is saved unless all of it
// is valid.
func (a *App) saveConf(m map[string]any) error {
	a.confMu.Lock()
	defer a.confMu.Unlock()
	over, old := a.savedConf(), a.conf()
	if vals, ok := m["values"].(map[string]any); ok {
		for k, v := range vals {
			if v == nil {
				if _, err := checkConf(k, ""); err != nil && strings.HasSuffix(err.Error(), "is not a setting") {
					return err
				}
				delete(over, k)
				continue
			}
			nv, err := checkConf(k, v)
			if err != nil {
				return err
			}
			over[k] = nv
		}
	}
	if access, ok := m["access"].(string); ok {
		_, port, _ := net.SplitHostPort(old.Listen)
		if p, ok := m["port"].(float64); ok {
			if p != math.Trunc(p) || p < 1 || p > 65535 {
				return fmt.Errorf("the port must be a number from 1 to 65535")
			}
			port = strconv.Itoa(int(p))
		}
		host := "127.0.0.1"
		if access == "network" {
			if host = "0.0.0.0"; !a.hasPassword() {
				return fmt.Errorf("set a password first (Settings, Sign-in): the agent can run any command on this machine, so it does not open to the network without one")
			}
		} else if access != "local" {
			return fmt.Errorf("access must be 'local' or 'network'")
		}
		over["listen"] = net.JoinHostPort(host, port)
	}
	c, err := a.overlay(over)
	if err != nil {
		return err
	}
	if c.Workspace != old.Workspace {
		for _, d := range workDirs(c) {
			if err := os.MkdirAll(d, 0o755); err != nil {
				return fmt.Errorf("the workspace folder cannot be made: %v", err)
			}
		}
	}
	if c.Listen != old.Listen {
		if err := a.relisten(old.Listen, c.Listen); err != nil {
			return err
		}
	}
	b, _ := json.Marshal(over)
	a.setSetting("config", string(b))
	a.cfgp.Store(c)
	a.listenErr.Store("")
	a.setCmdEnv()
	if c.ExactSearchMax != old.ExactSearchMax {
		go a.mem.load() // the way vectors are searched depends on it
	}
	return nil
}

// serve answers requests on a listener, until the server made for it is closed.
func (a *App) serve(ln net.Listener) {
	srv := &http.Server{Handler: a.handler, ReadHeaderTimeout: 20 * time.Second}
	a.srvMu.Lock()
	a.srv = srv
	a.srvMu.Unlock()
	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
}

func listenRetry(addr string) (ln net.Listener, err error) {
	for range 30 { // an address that was just closed can take a moment to be free again
		if ln, err = net.Listen("tcp", addr); err == nil {
			return ln, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, err
}

// relisten moves the page from one address to another while the agent runs. On another port the new address is
// opened first, so a port that cannot be used changes nothing. On the same port the old address has to be closed
// before the new one can open; that happens just after the request that asked for it is answered, and if the
// new address then fails the old one is opened again and the setting is put back.
func (a *App) relisten(old, addr string) error {
	_, oldPort, _ := net.SplitHostPort(old)
	_, newPort, _ := net.SplitHostPort(addr)
	a.srvMu.Lock()
	prev := a.srv
	a.srvMu.Unlock()
	if prev == nil {
		return nil // not serving (a test): the setting is all there is to change
	}
	if oldPort != newPort {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("port %s cannot be used: %v", newPort, err)
		}
		a.serve(ln)
		go func() { time.Sleep(1500 * time.Millisecond); prev.Close() }()
		log.Printf("the page moved to http://%s", addr)
		return nil
	}
	go func() {
		time.Sleep(400 * time.Millisecond)
		prev.Close()
		ln, err := listenRetry(addr)
		if err != nil {
			log.Printf("cannot listen on %s (%v): going back to %s", addr, err, old)
			a.confMu.Lock()
			over := a.savedConf()
			over["listen"] = old
			if c, e := a.overlay(over); e == nil {
				b, _ := json.Marshal(over)
				a.setSetting("config", string(b))
				a.cfgp.Store(c)
				a.setCmdEnv()
			}
			a.listenErr.Store(fmt.Sprintf("The page could not be opened on %s: %v. It is back on %s.", addr, err, old))
			a.confMu.Unlock()
			if ln, err = listenRetry(old); err != nil {
				log.Fatalf("cannot listen on %s either: %v", old, err)
			}
		} else {
			log.Printf("the page now listens on http://%s", addr)
		}
		a.serve(ln)
	}()
	return nil
}

func (a *App) confRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, a.confJSON()) })
	mux.HandleFunc("POST /api/config", func(w http.ResponseWriter, r *http.Request) {
		if err := a.saveConf(readJSON(r)); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		writeJSON(w, a.confJSON())
	})
}
