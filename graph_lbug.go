//go:build ladybug

package main

import (
	"context"
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	lbug "github.com/LadybugDB/go-ladybug"
)

// LadybugDB as the graph index. The library is linked through cgo (see build.sh); its vector add-on
// for this operating system is packed into the exe and unpacked into the data folder on first use.

//go:embed lbext
var lbExt embed.FS

const lbVectorFile = "libvector.lbug_extension"

func init() { openGraph = openLadybug }

type lbGraph struct {
	mu      sync.Mutex // the writing connection
	db      *lbug.Database
	conn    *lbug.Connection
	qmu     sync.Mutex // the read-only connection for Cypher from the model
	qconn   *lbug.Connection
	dim     int
	version string
	stmts   map[string]*lbug.PreparedStatement
	views   map[string]string // filter text -> projected graph name
	bulk    bool
	pending int
}

func openLadybug(path, extDir string, dim int) (GraphIndex, error) {
	if dim <= 0 {
		return nil, fmt.Errorf("the vector size is not known yet")
	}
	cfg := lbug.DefaultSystemConfig()
	cfg.BufferPoolSize = 512 << 20 // the default is 80% of the machine's memory
	db, err := lbug.OpenDatabase(filepath.ToSlash(path), cfg)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	conn, err := lbug.OpenConnection(db)
	if err != nil {
		db.Close()
		return nil, err
	}
	g := &lbGraph{db: db, conn: conn, dim: dim, stmts: map[string]*lbug.PreparedStatement{}, views: map[string]string{}}
	fail := func(err error) (GraphIndex, error) {
		g.Close()
		return nil, err
	}
	if rows, err := g.rows("CALL db_version() RETURN *", nil); err == nil && len(rows) > 0 {
		g.version = fmt.Sprint(rows[0][0])
	}
	if err := g.loadVector(extDir); err != nil {
		return fail(err)
	}
	// a file made for other vectors is of no use: the caller deletes it and starts again
	tables, err := g.rows("CALL show_tables() RETURN name", nil)
	if err != nil {
		return fail(err)
	}
	has := map[string]bool{}
	for _, t := range tables {
		has[fmt.Sprint(t[0])] = true
	}
	if !has["Memory"] {
		for _, q := range []string{
			"CREATE NODE TABLE Meta(k STRING PRIMARY KEY, v STRING)",
			fmt.Sprintf("CREATE NODE TABLE Memory(id INT64 PRIMARY KEY, kind STRING, title STRING, body STRING, status STRING, created_by STRING, updated_at STRING, sig STRING, emb FLOAT[%d])", dim),
			"CREATE REL TABLE LINK(FROM Memory TO Memory, rel STRING, created_by STRING)",
			fmt.Sprintf("CREATE (:Meta {k: 'dim', v: '%d'})", dim),
		} {
			if _, err := g.rows(q, nil); err != nil {
				return fail(err)
			}
		}
	} else {
		rows, err := g.rows("MATCH (m:Meta {k: 'dim'}) RETURN m.v", nil)
		if err != nil || len(rows) == 0 || fmt.Sprint(rows[0][0]) != strconv.Itoa(dim) {
			return fail(fmt.Errorf("the index was made for vectors of another size"))
		}
	}
	if err := g.ensureIndex(); err != nil {
		return fail(err)
	}
	if g.qconn, err = lbug.OpenConnection(db); err != nil {
		return fail(err)
	}
	g.qconn.SetTimeout(15000)
	return g, nil
}

// loadVector loads the vector add-on: from the copy packed into the exe, or, for a build made without it,
// by letting the engine download it once.
func (g *lbGraph) loadVector(extDir string) error {
	if b, err := lbExt.ReadFile("lbext/" + lbVectorFile); err == nil && len(b) > 0 {
		dir := filepath.Join(extDir, fmt.Sprintf("%s-%s-%s", g.version, runtime.GOOS, runtime.GOARCH))
		p := filepath.Join(dir, lbVectorFile)
		if st, err := os.Stat(p); err != nil || st.Size() != int64(len(b)) {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(p, b, 0o755); err != nil {
				return err
			}
		}
		if _, err := g.rows("LOAD EXTENSION '"+filepath.ToSlash(p)+"'", nil); err != nil {
			return fmt.Errorf("vector add-on: %w", err)
		}
		return nil
	}
	if _, err := g.rows("LOAD EXTENSION vector", nil); err == nil {
		return nil
	}
	if _, err := g.rows("INSTALL vector", nil); err != nil {
		return fmt.Errorf("vector add-on is not packed into this exe and could not be downloaded: %w", err)
	}
	_, err := g.rows("LOAD EXTENSION vector", nil)
	return err
}

func (g *lbGraph) ensureIndex() error {
	rows, err := g.rows("CALL show_indexes() RETURN *", nil)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if len(r) > 1 && fmt.Sprint(r[1]) == "mem_vec" {
			return nil
		}
	}
	_, err = g.rows("CALL CREATE_VECTOR_INDEX('Memory', 'mem_vec', 'emb', metric := 'cosine')", nil)
	return err
}

// rows runs a statement on the writing connection. Callers hold g.mu, except during open.
func (g *lbGraph) rows(q string, args map[string]any) ([][]any, error) {
	return lbRows(g.conn, g.stmts, q, args, 0)
}

func lbRows(conn *lbug.Connection, cache map[string]*lbug.PreparedStatement, q string, args map[string]any, limit int) ([][]any, error) {
	var res *lbug.QueryResult
	var err error
	if args == nil {
		res, err = conn.Query(q)
	} else {
		st := cache[q]
		if st == nil {
			if st, err = conn.Prepare(q); err != nil {
				return nil, err
			}
			cache[q] = st
		}
		res, err = conn.Execute(st, args)
	}
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var out [][]any
	for res.HasNext() {
		t, err := res.Next()
		if err != nil {
			return out, err
		}
		row, err := t.GetAsSlice()
		t.Close()
		if err != nil {
			return out, err
		}
		out = append(out, row)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (g *lbGraph) Name() string { return "LadybugDB " + g.version }
func (g *lbGraph) Dim() int     { return g.dim }

func (g *lbGraph) Sigs() (map[int64]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rows, err := g.rows("MATCH (m:Memory) RETURN m.id, m.sig", nil)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(rows))
	for _, r := range rows {
		id, _ := r[0].(int64)
		out[id] = fmt.Sprint(r[1])
	}
	return out, nil
}

func (g *lbGraph) Edges() (map[string]bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rows, err := g.rows("MATCH (a:Memory)-[l:LINK]->(b:Memory) RETURN a.id, b.id, l.rel", nil)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(rows))
	for _, r := range rows {
		s, _ := r[0].(int64)
		d, _ := r[1].(int64)
		out[edgeKey(s, d, fmt.Sprint(r[2]))] = true
	}
	return out, nil
}

const lbSet = "SET m.kind = $kind, m.title = $title, m.body = $body, m.status = $status, m.created_by = $by, m.updated_at = $at, m.sig = $sig"

func (g *lbGraph) Upsert(n GraphNode) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	args := map[string]any{"id": n.ID, "kind": n.Kind, "title": n.Title, "body": n.Body, "status": n.Status, "by": n.CreatedBy, "at": n.UpdateAt, "sig": n.Sig}
	q := "MERGE (m:Memory {id: $id}) " + lbSet + ", m.emb = NULL"
	if len(n.Vec) == g.dim {
		q = "MERGE (m:Memory {id: $id}) " + lbSet + ", m.emb = $emb"
		args["emb"] = n.Vec
	}
	_, err := g.rows(q, args)
	if g.bulk && err == nil {
		if g.pending++; g.pending >= 1000 {
			g.pending = 0
			g.rows("COMMIT", nil)
			g.rows("BEGIN TRANSACTION", nil)
		}
	}
	return err
}

func (g *lbGraph) Delete(id int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, err := g.rows("MATCH (m:Memory {id: $id}) DETACH DELETE m", map[string]any{"id": id})
	return err
}

func (g *lbGraph) Link(src, dst int64, rel, by string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, err := g.rows("MATCH (a:Memory {id: $a}), (b:Memory {id: $b}) MERGE (a)-[l:LINK {rel: $rel}]->(b) SET l.created_by = $by",
		map[string]any{"a": src, "b": dst, "rel": rel, "by": by})
	return err
}

func (g *lbGraph) Unlink(src, dst int64, rel string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, err := g.rows("MATCH (a:Memory {id: $a})-[l:LINK {rel: $rel}]->(b:Memory {id: $b}) DELETE l", map[string]any{"a": src, "b": dst, "rel": rel})
	return err
}

// Bulk prepares for, and finishes, a large load: adding to a live vector index costs about 50 ms a node,
// building it once at the end is many times faster.
func (g *lbGraph) Bulk(on bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if on {
		g.rows("CALL DROP_VECTOR_INDEX('Memory', 'mem_vec')", nil)
		g.bulk, g.pending = true, 0
		_, err := g.rows("BEGIN TRANSACTION", nil)
		return err
	}
	if g.bulk {
		g.bulk = false
		if _, err := g.rows("COMMIT", nil); err != nil {
			return err
		}
	}
	for _, st := range g.stmts { // statements prepared against the old index must not be reused
		st.Close()
	}
	g.stmts = map[string]*lbug.PreparedStatement{}
	return g.ensureIndex()
}

var lbWord = regexp.MustCompile(`^[a-z0-9_ -]{1,40}$`)

// view returns the name of the part of the graph a filter selects. The engine searches the vector index
// inside that part, so a narrow filter (one kind among many) still finds its best matches.
func (g *lbGraph) view(f GraphFilter) (string, error) {
	cond := []string{"n.kind <> 'working_state'"}
	if !f.Dead {
		cond = append(cond, "n.status = 'active'")
	}
	pairs := [][2]string{{f.Kind, "="}}
	for _, k := range strings.Split(f.NotKind, ",") {
		pairs = append(pairs, [2]string{strings.TrimSpace(k), "<>"})
	}
	for _, k := range pairs {
		if k[0] == "" {
			continue
		}
		if !lbWord.MatchString(k[0]) {
			return "", fmt.Errorf("kind %q cannot be used as a filter", k[0])
		}
		cond = append(cond, fmt.Sprintf("n.kind %s '%s'", k[1], k[0]))
	}
	where := strings.Join(cond, " AND ")
	if name, ok := g.views[where]; ok {
		return name, nil
	}
	name := fmt.Sprintf("view%d", len(g.views)+1)
	q := fmt.Sprintf("CALL PROJECT_GRAPH('%s', {'Memory': '%s'}, [])", name, strings.ReplaceAll(where, "'", `\'`))
	if _, err := g.rows(q, nil); err != nil {
		return "", err
	}
	g.views[where] = name
	return name, nil
}

func (g *lbGraph) Nearest(vec []float32, k int, f GraphFilter) ([]scored, error) {
	if len(vec) != g.dim {
		return nil, fmt.Errorf("query vector has %d numbers, the index has %d", len(vec), g.dim)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.bulk {
		return nil, fmt.Errorf("the index is being built")
	}
	name, err := g.view(f)
	if err != nil {
		return nil, err
	}
	rows, err := g.rows(fmt.Sprintf("CALL QUERY_VECTOR_INDEX('%s', 'mem_vec', $v, $k) RETURN node.id, distance ORDER BY distance", name),
		map[string]any{"v": vec, "k": int64(k)})
	if err != nil {
		return nil, err
	}
	out := make([]scored, 0, len(rows))
	for _, r := range rows {
		id, _ := r[0].(int64)
		d, _ := r[1].(float64)
		out = append(out, scored{id, 1 - d}) // cosine distance back to similarity
	}
	return out, nil
}

// Query runs one statement from the model inside a read-only transaction and returns the rows as text.
func (g *lbGraph) Query(ctx context.Context, cypher string) (string, error) {
	g.qmu.Lock()
	defer g.qmu.Unlock()
	if _, err := lbRows(g.qconn, nil, "BEGIN TRANSACTION READ ONLY", nil, 0); err != nil {
		return "", err
	}
	defer lbRows(g.qconn, nil, "ROLLBACK", nil, 0)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			g.qconn.Interrupt()
		case <-stop:
		}
	}()
	res, err := g.qconn.Query(cypher)
	if err != nil {
		return "", fmt.Errorf("%s", clip(err.Error(), 600))
	}
	defer res.Close()
	const maxRows, maxChars = 60, 8000
	var sb strings.Builder
	sb.WriteString(strings.Join(res.GetColumnNames(), " | ") + "\n")
	n := 0
	for res.HasNext() {
		t, err := res.Next()
		if err != nil {
			break
		}
		row, err := t.GetAsSlice()
		t.Close()
		if err != nil {
			break
		}
		if n >= maxRows || sb.Len() > maxChars {
			sb.WriteString("... more rows not shown. Add LIMIT, or count and group instead of listing.\n")
			break
		}
		n++
		cells := make([]string, len(row))
		for i, v := range row {
			cells[i] = lbText(v)
		}
		sb.WriteString(strings.Join(cells, " | ") + "\n")
	}
	if n == 0 {
		return "no rows", nil
	}
	return sb.String(), nil
}

// lbText renders one result value for the model: short, and without vectors.
func lbText(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return clip(strings.ReplaceAll(x, "\n", " "), 300)
	case float64:
		return strconv.FormatFloat(x, 'g', 6, 64)
	case lbug.Node:
		p := x.Properties
		s := fmt.Sprintf("#%v [%v] %v", p["id"], p["kind"], p["title"])
		if st := fmt.Sprint(p["status"]); st != "active" && p["status"] != nil {
			s += " (" + strings.ToUpper(st) + ")"
		}
		if b, _ := p["body"].(string); b != "" {
			s += ": " + clip(strings.ReplaceAll(b, "\n", " "), 160)
		}
		return s
	case lbug.Relationship:
		return fmt.Sprintf("-[%v]->", x.Properties["rel"])
	case lbug.RecursiveRelationship:
		var parts []string
		for _, n := range x.Nodes {
			parts = append(parts, fmt.Sprintf("#%v %v", n.Properties["id"], n.Properties["title"]))
		}
		var rels []string
		for _, r := range x.Relationships {
			rels = append(rels, fmt.Sprint(r.Properties["rel"]))
		}
		return fmt.Sprintf("path of %d steps [%s] through [%s]", len(x.Relationships), strings.Join(rels, ", "), strings.Join(parts, "; "))
	case []any:
		if len(x) > 40 {
			return fmt.Sprintf("[list of %d values]", len(x))
		}
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = lbText(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			if k != "emb" && k != "sig" && !strings.HasPrefix(k, "_") {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + ": " + lbText(x[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return clip(fmt.Sprint(v), 300)
}

func (g *lbGraph) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.qmu.Lock()
	defer g.qmu.Unlock()
	for _, s := range g.stmts {
		s.Close()
	}
	g.stmts = map[string]*lbug.PreparedStatement{}
	if g.qconn != nil {
		g.qconn.Close()
	}
	if g.conn != nil {
		g.conn.Close()
	}
	if g.db != nil {
		g.db.Close()
	}
}
