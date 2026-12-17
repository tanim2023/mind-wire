package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The graph index is a copy of the memory graph inside a graph database (LadybugDB). It does three jobs:
// nearest-vector search through an HNSW index, so vectors need not sit in RAM; filtered vector search; and
// read-only Cypher queries for mind-wire. SQLite stays the record: the copy is checked against it at every
// start and rebuilt whenever it is missing, damaged, or made on another machine. A build without the
// "ladybug" tag has no graph index, and memory search scans the vectors in RAM as before.

// GraphNode is one memory as the graph index stores it. Vec is nil when the node has no usable embedding.
type GraphNode struct {
	ID                                             int64
	Kind, Title, Body, Status, CreatedBy, UpdateAt string
	Sig                                            string // changes whenever the node or its vector changes
	Vec                                            []float32
}

// GraphFilter narrows a vector search inside the index.
type GraphFilter struct {
	Kind, NotKind string // NotKind: one kind, or several separated by commas
	Dead          bool   // include superseded nodes and closed threads
}

type GraphIndex interface {
	Name() string // engine and version, for the health page
	Dim() int
	Sigs() (map[int64]string, error) // every node id with its signature
	Edges() (map[string]bool, error) // every edge as edgeKey
	Upsert(n GraphNode) error        // create or replace one node
	Delete(id int64) error           // remove a node and its edges
	Link(src, dst int64, rel, by string) error
	Unlink(src, dst int64, rel string) error
	Nearest(vec []float32, k int, f GraphFilter) ([]scored, error)
	Query(ctx context.Context, cypher string) (string, error) // read-only, result as text
	Bulk(on bool) error                                       // on: drop the vector index for a large load; off: build it again
	Close()
}

// openGraph is set by the build that includes a graph engine (graph_lbug.go).
var openGraph func(path, extDir string, dim int) (GraphIndex, error)

func edgeKey(src, dst int64, rel string) string { return fmt.Sprintf("%d|%d|%s", src, dst, rel) }

func nodeSig(version int64, vecBytes int) string { return fmt.Sprintf("%d:%d", version, vecBytes) }

func (m *Memory) graphPath() string { return filepath.Join(m.app.cfg.DataDir, "graph.lbug") }

// graphDim is the vector size the index must have: that of the stored vectors, or the configured one when
// nothing is stored yet.
func (m *Memory) graphDim() int {
	var n int
	m.app.db.QueryRow(`SELECT length(embedding)/4 FROM nodes WHERE embedding IS NOT NULL ORDER BY id DESC LIMIT 1`).Scan(&n)
	if n == 0 {
		n = m.app.conn().EmbedDims
	}
	if n == 0 {
		n = m.app.cfg.EmbedDims
	}
	return n
}

func (m *Memory) graphOn() bool { return m.g != nil && m.gready.Load() }

// indexSearch says whether vector search goes through the index. Below graph_search_min memories it does not:
// comparing the query with every vector in RAM gives the same result in well under a millisecond, and it keeps
// the engine, whose crashes take the whole process down and cannot be caught, out of the path of every prompt.
func (m *Memory) indexSearch() bool { return m.graphOn() && !m.inRAM.Load() }

// graphState describes the index for the health page.
func (m *Memory) graphState() (state, detail string) {
	if openGraph == nil {
		return "ok", "not built in: memory search scans the vectors in RAM (fine up to some tens of thousands of memories)"
	}
	scan := "scans the vectors in RAM"
	if !m.vecsHeld.Load() {
		scan = "reads every vector from the database, which is slower"
	}
	if !m.gmu.TryLock() {
		return "warn", "busy building, memory search " + scan + " until it is ready"
	}
	g := m.g
	m.gmu.Unlock()
	e, _ := m.gerr.Load().(string)
	if g == nil {
		return "warn", "could not be opened, memory search " + scan + " instead. " + e
	}
	if !m.gready.Load() {
		return "warn", g.Name() + ": being built from the database, memory search " + scan + " until it is ready"
	}
	var nodes, edges int
	m.app.db.QueryRow(`SELECT COUNT(*) FROM nodes`).Scan(&nodes)
	m.app.db.QueryRow(`SELECT COUNT(*) FROM edges`).Scan(&edges)
	d := fmt.Sprintf("%s, %d memories and %d connections, %d-number vectors", g.Name(), nodes, edges, g.Dim())
	if m.inRAM.Load() {
		d += fmt.Sprintf(". Vector search runs in RAM (under %d memories); the index serves graph queries", m.app.cfg.GraphSearchMin)
	}
	if e != "" {
		return "warn", d + ". Last problem: " + e
	}
	return "ok", d
}

func (m *Memory) graphFail(what string, err error) {
	if err == nil {
		return
	}
	log.Printf("graph index: %s: %v", what, err)
	m.gerr.Store(what + ": " + err.Error())
}

// graphOpen opens the index file, starting a new one when it is missing, unreadable, or sized for other vectors.
func (m *Memory) graphOpen() {
	if openGraph == nil {
		return
	}
	path, dim := m.graphPath(), m.graphDim()
	ext := filepath.Join(m.app.cfg.DataDir, "graph-ext")
	g, err := openGraph(path, ext, dim)
	if err != nil {
		log.Printf("graph index: %v; starting a new one", err)
		removeGraphFiles(path)
		g, err = openGraph(path, ext, dim)
	}
	m.gmu.Lock()
	defer m.gmu.Unlock()
	if err != nil {
		m.g = nil
		m.graphFail("open", err)
		return
	}
	m.g = g
	m.gerr.Store("")
}

// graphClose closes the index file in order (at shutdown); search no longer uses it afterwards.
func (m *Memory) graphClose() {
	m.gready.Store(false)
	m.gmu.Lock()
	defer m.gmu.Unlock()
	if m.g != nil {
		m.g.Close()
		m.g = nil
		os.Remove(m.graphPath() + ".open") // closed in order: the file can be trusted at the next start
	}
}

func removeGraphFiles(path string) {
	for _, p := range []string{path, path + ".wal", path + ".shadow", path + ".tmp"} {
		os.RemoveAll(p)
	}
}

// graphStart opens the index and brings it in line with SQLite. A small difference (the normal case: nothing,
// or a few writes lost in a crash) is fixed at once; a large one (first start, a copied data folder) is built
// in the background. Meanwhile search compares the query with every vector: held in RAM when memory is small,
// read from SQLite row by row when it is large, so a large memory never has all its vectors in RAM at once.
func (m *Memory) graphStart() {
	if openGraph != nil {
		// The engine can crash the whole process on an index file that was left half-written, and such a crash
		// cannot be caught. So the index is only trusted when the last run closed it in order: a marker file is
		// written while it is open and removed on a clean close. Otherwise it is built again from SQLite.
		mark := m.graphPath() + ".open"
		_, err := os.Stat(mark)
		if unclean, first := err == nil, m.app.setting("graph_marker", "") == ""; unclean || first {
			if _, err := os.Stat(m.graphPath()); err == nil {
				log.Printf("graph index: it was not closed in order last time, so it is built again from the database")
			}
			removeGraphFiles(m.graphPath())
			m.app.setSetting("graph_marker", "1")
		}
		os.WriteFile(mark, []byte("the graph index is open; if this file is still here at the next start, the index is rebuilt\n"), 0o644)
	}
	var count int
	m.app.db.QueryRow(`SELECT COUNT(*) FROM nodes`).Scan(&count)
	m.inRAM.Store(count < m.app.cfg.GraphSearchMin)
	m.graphOpen()
	if m.g == nil {
		m.load(true)
		return
	}
	nodes, edges, err := m.graphDiff()
	if err != nil {
		log.Printf("graph index: cannot be read (%v); rebuilding it", err)
		m.g.Close()
		removeGraphFiles(m.graphPath())
		m.g = nil
		m.graphOpen()
		if m.g == nil {
			m.load(true)
			return
		}
		nodes, edges, _ = m.graphDiff()
	}
	if len(nodes)+len(edges) <= 300 {
		m.load(m.inRAM.Load())
		m.graphApply(nodes, edges)
		m.gready.Store(true)
		log.Printf("graph index: %s ready (%d changes applied)", m.g.Name(), len(nodes)+len(edges))
		return
	}
	m.load(m.inRAM.Load())
	go func() {
		t0 := time.Now()
		log.Printf("graph index: building from the database (%d memories, %d connections)...", len(nodes), len(edges))
		m.graphApply(nodes, edges)
		m.graphReady()
		log.Printf("graph index: %s ready, built in %s", m.g.Name(), time.Since(t0).Round(time.Second))
	}()
}

// graphReady switches search over to the index and frees the vectors held in RAM.
func (m *Memory) graphReady() {
	m.gready.Store(true)
	if !m.inRAM.Load() {
		m.mu.Lock()
		m.vecs = map[int64][]float32{}
		m.mu.Unlock()
	}
	m.app.hub.publish(Event{"type": "graph", "ready": true})
}

// graphRebuild throws the index away and builds it again (after every vector was re-made, possibly in a new size).
func (m *Memory) graphRebuild() {
	if openGraph == nil {
		return
	}
	m.gready.Store(false)
	m.gmu.Lock()
	if m.g != nil {
		m.g.Close()
		m.g = nil
	}
	m.gmu.Unlock()
	removeGraphFiles(m.graphPath())
	m.graphOpen()
	if m.g == nil {
		return
	}
	nodes, edges, err := m.graphDiff()
	if err != nil {
		m.gmu.Lock()
		m.graphFail("rebuild", err)
		m.gmu.Unlock()
		return
	}
	m.graphApply(nodes, edges)
	m.graphReady()
	log.Printf("graph index: rebuilt (%d memories, %d connections)", len(nodes), len(edges))
}

// graphDiff lists what differs between SQLite and the index: node ids to copy again (or remove) and edges to
// add or remove.
func (m *Memory) graphDiff() (nodes []int64, edges [][3]any, err error) {
	have, err := m.g.Sigs()
	if err != nil {
		return nil, nil, err
	}
	rows, err := m.app.db.Query(`SELECT id, version, COALESCE(length(embedding),0) FROM nodes ORDER BY id`)
	if err != nil {
		return nil, nil, err
	}
	dim := m.g.Dim()
	for rows.Next() {
		var id, ver int64
		var n int
		rows.Scan(&id, &ver, &n)
		if n != dim*4 {
			n = 0
		}
		if have[id] != nodeSig(ver, n) {
			nodes = append(nodes, id)
		}
		delete(have, id)
	}
	rows.Close()
	for id := range have { // in the index but no longer in SQLite
		nodes = append(nodes, id)
	}
	gEdges, err := m.g.Edges()
	if err != nil {
		return nil, nil, err
	}
	rows, err = m.app.db.Query(`SELECT src, dst, rel FROM edges`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var s, d int64
		var rel string
		rows.Scan(&s, &d, &rel)
		k := edgeKey(s, d, rel)
		if !gEdges[k] {
			edges = append(edges, [3]any{s, d, rel})
		}
		delete(gEdges, k)
	}
	rows.Close()
	for k := range gEdges {
		p := strings.SplitN(k, "|", 3)
		var s, d int64
		fmt.Sscan(p[0], &s)
		fmt.Sscan(p[1], &d)
		edges = append(edges, [3]any{s, d, p[2]})
	}
	return nodes, edges, nil
}

func (m *Memory) graphApply(nodes []int64, edges [][3]any) {
	bulk := len(nodes) > 1000
	if bulk {
		m.gmu.Lock()
		m.graphFail("prepare load", m.g.Bulk(true))
		m.gmu.Unlock()
	}
	for _, id := range nodes {
		m.mirror(id)
	}
	if bulk {
		m.gmu.Lock()
		m.graphFail("build vector index", m.g.Bulk(false))
		m.gmu.Unlock()
	}
	for _, e := range edges {
		m.mirrorEdge(e[0].(int64), e[1].(int64), e[2].(string))
	}
}

// mirror makes the index copy of one node equal to its SQLite row, read now. Because it always copies the
// current row, calls may come in any order and repeat without harm.
func (m *Memory) mirror(id int64) {
	if m.g == nil {
		return
	}
	m.gmu.Lock()
	defer m.gmu.Unlock()
	if m.g == nil {
		return
	}
	n := GraphNode{ID: id}
	var ver int64
	var blob []byte
	err := m.app.db.QueryRow(`SELECT kind,title,body,status,created_by,updated_at,version,embedding FROM nodes WHERE id=?`, id).
		Scan(&n.Kind, &n.Title, &n.Body, &n.Status, &n.CreatedBy, &n.UpdateAt, &ver, &blob)
	if err != nil {
		m.graphFail("remove node", m.g.Delete(id))
		return
	}
	if len(blob) == m.g.Dim()*4 {
		n.Vec = blobToVec(blob)
	} else {
		blob = nil
	}
	n.Sig = nodeSig(ver, len(blob))
	m.graphFail(fmt.Sprintf("copy node #%d", id), m.g.Upsert(n))
}

func (m *Memory) mirrorEdge(src, dst int64, rel string) {
	if m.g == nil {
		return
	}
	m.gmu.Lock()
	defer m.gmu.Unlock()
	if m.g == nil {
		return
	}
	var by string
	if m.app.db.QueryRow(`SELECT created_by FROM edges WHERE src=? AND dst=? AND rel=?`, src, dst, rel).Scan(&by) == nil {
		m.graphFail("copy connection", m.g.Link(src, dst, rel, by))
	} else {
		m.graphFail("remove connection", m.g.Unlink(src, dst, rel))
	}
}

// ---------- read-only Cypher for mind-wire ----------

const graphSchemaText = `(:Memory {id, kind, title, body, status, created_by, updated_at})-[:LINK {rel, created_by}]->(:Memory). status is 'active', 'superseded', or for a thread (kind 'thread') 'closed'. rel is the relation name, e.g. 'works_at'.`

var cypherString = regexp.MustCompile(`'(?:[^'\\]|\\.)*'|"(?:[^"\\]|\\.)*"`)
var cypherBanned = regexp.MustCompile(`(?i)\b(create|merge|set|delete|detach|remove|drop|alter|copy|load|install|uninstall|attach|export|import|use|call|begin|commit|rollback|checkpoint)\b`)

// checkCypher lets through only one reading statement. The engine also runs it in a read-only transaction;
// this check adds what that does not cover: several statements in one call, and statements that read or
// write files outside the database.
func checkCypher(q string) (string, error) {
	q = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(q), ";"))
	if q == "" {
		return "", fmt.Errorf("query is required")
	}
	bare := cypherString.ReplaceAllString(q, "''")
	if strings.Contains(bare, ";") {
		return "", fmt.Errorf("one statement per call (no ';')")
	}
	if w := cypherBanned.FindString(bare); w != "" {
		return "", fmt.Errorf("%s is not allowed: this tool only reads (MATCH ... RETURN). Change memory with add_memory and update_memory", strings.ToUpper(w))
	}
	return q, nil
}

func (m *Memory) Cypher(ctx context.Context, q string) (string, error) {
	if !m.graphOn() {
		return "", fmt.Errorf("the graph index is not ready")
	}
	q, err := checkCypher(q)
	if err != nil {
		return "", err
	}
	return m.g.Query(ctx, q)
}

const graphSkillTitle = "Query the memory graph with Cypher"

// graphSkill tells the agent, once, that it can ask the graph questions through its own API.
func (a *App) graphSkill() {
	if a.mem.g == nil || a.setting("skill_graph", "") == "1" {
		return
	}
	body := "For questions about the shape of memory that search_memory cannot answer (how two things are connected, what has no connections, what is most connected, counts by kind), send one read-only Cypher statement:\n" +
		"`curl -sG -H \"Authorization: Bearer $MW_KEY\" \"$MW_URL/api/graph/query\" --data-urlencode \"q=MATCH (a:Memory)-[l:LINK]-(b:Memory) WHERE a.id = 12 RETURN l.rel, b.id, b.title LIMIT 20\"`\n" +
		"Graph: " + graphSchemaText + " Only MATCH ... RETURN works, one statement per call, and at most 60 rows come back: count and group in the query instead of listing everything. Most connected: `MATCH (a:Memory)-[l:LINK]-() RETURN a.id, a.title, count(l) AS links ORDER BY links DESC LIMIT 5`. No connections: `MATCH (m:Memory) WHERE m.status = 'active' AND NOT (m)-[:LINK]-() RETURN m.id, m.kind, m.title LIMIT 30`. Shortest path: `MATCH p = (a:Memory {id: 1})-[:LINK* SHORTEST 1..6]-(b:Memory {id: 9}) RETURN nodes(p)`. Change memory only with add_memory and update_memory."
	if _, _, err := a.mem.Add(context.Background(), "skill", graphSkillTitle, body, `{"source":"starter"}`, 0, "system"); err == nil {
		a.setSetting("skill_graph", "1")
	}
}
