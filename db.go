package main

import (
	"database/sql"
	"fmt"
	"log"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS runs(
  id INTEGER PRIMARY KEY, channel TEXT, prompt TEXT, answer TEXT DEFAULT '',
  status TEXT DEFAULT 'running', error TEXT DEFAULT '', model TEXT DEFAULT '',
  started_at TEXT, finished_at TEXT DEFAULT '', duration_ms INTEGER DEFAULT 0,
  llm_calls INTEGER DEFAULT 0, prompt_tokens INTEGER DEFAULT 0, completion_tokens INTEGER DEFAULT 0,
  context_tokens INTEGER DEFAULT 0, tool_calls INTEGER DEFAULT 0, tool_errors INTEGER DEFAULT 0,
  ctx_nodes INTEGER DEFAULT 0, ctx_tools INTEGER DEFAULT 0, mem_writes INTEGER DEFAULT 0,
  ctx_node_ids TEXT DEFAULT '', mem_nodes TEXT DEFAULT '', raw_request TEXT DEFAULT '', cost REAL DEFAULT 0, cached_tokens INTEGER DEFAULT 0);

CREATE TABLE IF NOT EXISTS messages(
  id INTEGER PRIMARY KEY, run_id INTEGER, channel TEXT, role TEXT,
  content TEXT DEFAULT '', thinking TEXT DEFAULT '',
  tool_calls TEXT DEFAULT '', tool_call_id TEXT DEFAULT '', tool_name TEXT DEFAULT '', tool_args TEXT DEFAULT '',
  ok INTEGER DEFAULT 1, is_final INTEGER DEFAULT 0, duration_ms INTEGER DEFAULT 0,
  prompt_tokens INTEGER DEFAULT 0, completion_tokens INTEGER DEFAULT 0,
  review TEXT DEFAULT 'unchecked', created_at TEXT);
CREATE INDEX IF NOT EXISTS messages_run ON messages(run_id);
CREATE INDEX IF NOT EXISTS messages_review ON messages(review);

CREATE TABLE IF NOT EXISTS nodes(
  id INTEGER PRIMARY KEY, kind TEXT, title TEXT, body TEXT DEFAULT '',
  status TEXT DEFAULT 'active', version INTEGER DEFAULT 1,
  source_msg_id INTEGER DEFAULT 0, created_by TEXT DEFAULT 'agent', meta TEXT DEFAULT '',
  review TEXT DEFAULT 'unchecked', embedding BLOB, created_at TEXT, updated_at TEXT);
-- the newest memories (graph view, memory list) and counts by kind, read without scanning every row
CREATE INDEX IF NOT EXISTS nodes_updated ON nodes(updated_at);
CREATE INDEX IF NOT EXISTS nodes_kind ON nodes(kind);

CREATE TABLE IF NOT EXISTS node_history(
  id INTEGER PRIMARY KEY, node_id INTEGER, version INTEGER, title TEXT, body TEXT, status TEXT,
  reason TEXT DEFAULT '', changed_by TEXT, changed_at TEXT);

CREATE TABLE IF NOT EXISTS edges(
  src INTEGER, dst INTEGER, rel TEXT, created_by TEXT DEFAULT 'agent', created_at TEXT,
  PRIMARY KEY(src, dst, rel));
CREATE INDEX IF NOT EXISTS edges_dst ON edges(dst);

CREATE TABLE IF NOT EXISTS settings(key TEXT PRIMARY KEY, value TEXT);

-- where each conversation began: the first message of it is the one after after_msg
CREATE TABLE IF NOT EXISTS conversations(id INTEGER PRIMARY KEY, channel TEXT, after_msg INTEGER, at TEXT);

CREATE TABLE IF NOT EXISTS schedules(
  id INTEGER PRIMARY KEY, title TEXT, prompt TEXT, next_run TEXT, repeat_minutes INTEGER DEFAULT 0,
  enabled INTEGER DEFAULT 1, last_run TEXT DEFAULT '', last_run_id INTEGER DEFAULT 0, runs INTEGER DEFAULT 0,
  created_by TEXT DEFAULT 'agent', created_at TEXT,
  state TEXT DEFAULT '', attempts INTEGER DEFAULT 0, until TEXT DEFAULT '', max_runs INTEGER DEFAULT 0, fired INTEGER DEFAULT 0,
  model TEXT DEFAULT '', effort TEXT DEFAULT '');

CREATE VIRTUAL TABLE IF NOT EXISTS nodes_fts USING fts5(title, body, content='nodes', content_rowid='id');
CREATE TRIGGER IF NOT EXISTS nodes_ai AFTER INSERT ON nodes BEGIN
  INSERT INTO nodes_fts(rowid, title, body) VALUES (new.id, new.title, new.body); END;
CREATE TRIGGER IF NOT EXISTS nodes_au AFTER UPDATE OF title, body ON nodes BEGIN
  INSERT INTO nodes_fts(nodes_fts, rowid, title, body) VALUES ('delete', old.id, old.title, old.body);
  INSERT INTO nodes_fts(rowid, title, body) VALUES (new.id, new.title, new.body); END;

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(content, content='messages', content_rowid='id');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, content) VALUES (new.id, new.content); END;
`

func openDB(path string) *sql.DB {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	if err != nil {
		log.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		log.Fatalf("schema: %v", err)
	}
	// columns added after the first release (an error means the column is already there)
	db.Exec(`ALTER TABLE runs ADD COLUMN mem_nodes TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE runs ADD COLUMN raw_request TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE runs ADD COLUMN cost REAL DEFAULT 0`)
	db.Exec(`ALTER TABLE runs ADD COLUMN cached_tokens INTEGER DEFAULT 0`) // input tokens served from the provider's cache
	// a memory's record in use: how often it was recalled, and how often it helped or misled
	db.Exec(`ALTER TABLE nodes ADD COLUMN recalls INTEGER DEFAULT 0`)
	db.Exec(`ALTER TABLE nodes ADD COLUMN last_recalled TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE nodes ADD COLUMN helped INTEGER DEFAULT 0`)
	db.Exec(`ALTER TABLE nodes ADD COLUMN misled INTEGER DEFAULT 0`)
	// a short description, shown in place of a body too long to show whole; the body is then read on demand
	db.Exec(`ALTER TABLE nodes ADD COLUMN summary TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE node_history ADD COLUMN summary TEXT DEFAULT ''`)
	// one bit per number of the embedding, for vector search over a large memory (vectors.go)
	db.Exec(`ALTER TABLE nodes ADD COLUMN ebits BLOB`)
	// a reminder may have its own model ("providerID/modelID") and thinking level; empty = the agent's when it is due
	db.Exec(`ALTER TABLE schedules ADD COLUMN model TEXT DEFAULT ''`)
	db.Exec(`ALTER TABLE schedules ADD COLUMN effort TEXT DEFAULT ''`)
	// conversations were not recorded at first: the newest start of each channel is known from its setting
	db.Exec(`INSERT INTO conversations(channel, after_msg, at)
		SELECT substr(key, 7), CAST(value AS INTEGER), COALESCE((SELECT created_at FROM messages WHERE id=CAST(value AS INTEGER)), '')
		FROM settings WHERE key LIKE 'fresh\_%' ESCAPE '\' AND CAST(value AS INTEGER) > 0 AND NOT EXISTS (SELECT 1 FROM conversations)`)
	// the web page and Telegram became one conversation: both start where the later of the two did
	db.Exec(`UPDATE settings SET value=(SELECT MAX(CAST(value AS INTEGER)) FROM settings WHERE key IN ('fresh_web','fresh_telegram'))
		WHERE key IN ('fresh_web','fresh_telegram')`)
	return db
}

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

// q runs a query and returns rows as maps (used by the web API and stats).
func (a *App) q(query string, args ...any) []map[string]any {
	out := []map[string]any{}
	rows, err := a.db.Query(query, args...)
	if err != nil {
		log.Printf("query error: %v\n%s", err, query)
		return out
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if rows.Scan(ptrs...) != nil {
			continue
		}
		m := map[string]any{}
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				m[c] = string(b)
			} else {
				m[c] = vals[i]
			}
		}
		out = append(out, m)
	}
	return out
}

func (a *App) setting(key, def string) string {
	var v string
	if a.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v) != nil || v == "" {
		return def
	}
	return v
}

func (a *App) setSetting(key, val string) {
	a.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, val)
}

// clipEnds keeps the start and the end of a long text (a conclusion or an error is usually at the end) and says
// in the gap how much is left out and how to read all of it.
func clipEnds(s string, n int, how string) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	head, tail := n*2/3, n/3
	return string(r[:head]) + fmt.Sprintf("\n[... %d characters left out here%s ...]\n", len(r)-head-tail, how) + string(r[len(r)-tail:])
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
