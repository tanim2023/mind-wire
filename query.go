package main

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Read-only SQL over the memory graph, for mind-wire (query_graph) and for the agent (GET /api/graph/query):
// the questions about the shape of memory that search cannot answer. It runs on a second connection that
// SQLite itself keeps from writing, and only the tables nodes and edges may be named.

const graphSchemaText = `nodes(id, kind, title, summary, body, status, created_by, created_at, updated_at, recalls, helped, misled) and edges(src, dst, rel, created_by, created_at). An edge goes from node src to node dst; rel is the relation name, e.g. 'works_at'. status is 'active', 'superseded', or for a thread (kind 'thread') 'closed'.`

const (
	queryMaxRows  = 60
	queryMaxChars = 8000
)

var sqlString = regexp.MustCompile(`'(?:[^']|'')*'`)
var sqlStart = regexp.MustCompile(`(?i)^(select|with)\b`)
var sqlBanned = regexp.MustCompile(`(?i)pragma|sqlite_|attach|detach|vacuum|load_extension`)
var sqlWord = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// checkSQL lets through one reading statement over nodes and edges. The connection refuses every write by
// itself; this check adds what that does not cover: several statements in one call, other database files, and
// the other tables of the database (settings, the chat log), which are not memory.
func (m *Memory) checkSQL(q string) (string, error) {
	q = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(q), ";"))
	if q == "" {
		return "", fmt.Errorf("query is required")
	}
	bare := sqlString.ReplaceAllString(q, "''")
	if strings.Contains(bare, ";") {
		return "", fmt.Errorf("one statement per call (no ';')")
	}
	if !sqlStart.MatchString(bare) {
		return "", fmt.Errorf("this tool only reads: write one SELECT (it may start with WITH). Change memory with add_memory and update_memory")
	}
	if w := sqlBanned.FindString(bare); w != "" {
		return "", fmt.Errorf("%s is not allowed here: only SELECT over the tables nodes and edges", strings.ToUpper(w))
	}
	other := map[string]bool{}
	for _, r := range m.app.q(`SELECT name FROM sqlite_master WHERE type IN ('table','view') AND name NOT IN ('nodes','edges')`) {
		other[strings.ToLower(fmt.Sprint(r["name"]))] = true
	}
	for _, w := range sqlWord.FindAllString(bare, -1) {
		if other[strings.ToLower(w)] {
			return "", fmt.Errorf("%q cannot be used here: only the tables nodes and edges can be read", w)
		}
	}
	return q, nil
}

// readOnly is the connection model-written queries run on. SQLite refuses any change made through it.
func (m *Memory) readOnly() (*sql.DB, error) {
	var err error
	m.roOnce.Do(func() {
		path := filepath.Join(m.app.conf().DataDir, "agent.db")
		if m.ro, err = sql.Open("sqlite", path+"?_pragma=query_only(1)&_pragma=busy_timeout(5000)"); err == nil {
			m.ro.SetMaxOpenConns(2)
		}
	})
	if m.ro == nil {
		return nil, fmt.Errorf("the read-only connection could not be opened: %v", err)
	}
	return m.ro, nil
}

// Query runs one read-only SQL statement over the memory graph and gives the result as text.
func (m *Memory) Query(ctx context.Context, q string) (string, error) {
	q, err := m.checkSQL(q)
	if err != nil {
		return "", err
	}
	db, err := m.readOnly()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var sb strings.Builder
	sb.WriteString(strings.Join(cols, " | ") + "\n")
	n := 0
	for rows.Next() {
		if n >= queryMaxRows || sb.Len() > queryMaxChars {
			sb.WriteString("... more rows not shown. Add LIMIT, or count and group instead of listing.\n")
			break
		}
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if rows.Scan(ptrs...) != nil {
			continue
		}
		n++
		cells := make([]string, len(vals))
		for i, v := range vals {
			cells[i] = sqlText(v)
		}
		sb.WriteString(strings.Join(cells, " | ") + "\n")
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("the query took more than 15 seconds and was stopped: make it narrower")
		}
		return "", err
	}
	if n == 0 {
		return "no rows", nil
	}
	return sb.String(), nil
}

// sqlText renders one result value for the model: short, on one line, and without vectors.
func sqlText(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case []byte:
		if !utf8.Valid(x) {
			return fmt.Sprintf("(binary, %d bytes)", len(x))
		}
		return clip(strings.ReplaceAll(string(x), "\n", " "), 300)
	case string:
		return clip(strings.ReplaceAll(x, "\n", " "), 300)
	case float64:
		return strconv.FormatFloat(x, 'g', 6, 64)
	}
	return clip(fmt.Sprint(v), 300)
}

const graphSkillTitle = "Query the memory graph with SQL"

// graphSkill tells the agent, once, that it can ask the graph questions through its own API. A database from
// a version that asked them in Cypher has that skill rewritten.
func (a *App) graphSkill() {
	if a.setting("skill_graph", "") == "2" {
		return
	}
	body := "For questions about the shape of memory that search_memory cannot answer (how two things are connected, what is most connected, counts by kind or by relation), send one read-only SQL SELECT (SQLite):\n" +
		"`curl -sG -H \"Authorization: Bearer $MW_KEY\" \"$MW_URL/api/graph/query\" --data-urlencode \"q=SELECT e.rel, n.id, n.title FROM edges e JOIN nodes n ON n.id = CASE WHEN e.src = 12 THEN e.dst ELSE e.src END WHERE e.src = 12 OR e.dst = 12 LIMIT 20\"`\n" +
		"Tables: " + graphSchemaText + " Only these two tables can be read, one statement per call, and at most 60 rows come back: count and group in the query instead of listing everything.\n" +
		"Most connected: `SELECT n.id, n.title, COUNT(*) AS links FROM nodes n JOIN edges e ON e.src = n.id OR e.dst = n.id GROUP BY n.id ORDER BY links DESC LIMIT 5`.\n" +
		"No connections: `SELECT id, kind, title FROM nodes n WHERE status = 'active' AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.src = n.id OR e.dst = n.id) LIMIT 30`.\n" +
		"Shortest path from #1 to #9, at most 6 steps: `WITH RECURSIVE walk(id, path, hops) AS (SELECT 1, '#1', 0 UNION SELECT CASE WHEN e.src = w.id THEN e.dst ELSE e.src END, w.path || ' -[' || e.rel || ']- #' || CASE WHEN e.src = w.id THEN e.dst ELSE e.src END, w.hops + 1 FROM walk w JOIN edges e ON e.src = w.id OR e.dst = w.id WHERE w.hops < 6) SELECT path, hops FROM walk WHERE id = 9 ORDER BY hops LIMIT 1`.\n" +
		"Change memory only with add_memory and update_memory."
	ctx := context.Background()
	var id int64
	var err error
	if a.db.QueryRow(`SELECT id FROM nodes WHERE kind='skill' AND status='active' AND (title='Query the memory graph with Cypher' OR body LIKE '%/api/graph/query%') ORDER BY id LIMIT 1`).Scan(&id) == nil {
		err = a.mem.Update(ctx, id, NodeEdit{Title: graphSkillTitle, Body: body, Summary: "How to ask the memory graph a question in SQL through the agent's own API, with examples."},
			"the memory graph is now queried in SQL, not in Cypher", "system")
	} else {
		_, _, err = a.mem.Add(ctx, "skill", graphSkillTitle, body, `{"source":"starter"}`, 0, "system")
	}
	if err == nil {
		a.setSetting("skill_graph", "2")
	}
}
