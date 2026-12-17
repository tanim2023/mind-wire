package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// Memory is the graph store: nodes + edges in SQLite. Vectors are searched through the graph index when the
// exe has one (graph.go), and otherwise from a copy held in RAM.
type Memory struct {
	app  *App
	mu   sync.RWMutex
	vecs map[int64][]float32 // every stored vector while vecsHeld; otherwise empty, and vectors are read from SQLite
	dead map[int64]bool      // superseded nodes and closed threads: kept, but left out of normal search so they cannot crowd out live ones
	kind map[int64]string
	trk  map[int64]track // what each memory has shown in use, for ranking

	g      GraphIndex   // nil when there is none
	gmu    sync.Mutex   // one writer to the index at a time
	gready atomic.Bool  // the index agrees with SQLite and search may use it
	inRAM  atomic.Bool  // vectors are kept in RAM and searched there even though there is an index (see graphStart)
	gerr   atomic.Value // last problem with the index, as text

	// vecsHeld says that vecs holds every stored vector. It is false whenever memory is too large to keep them in
	// RAM (graph_search_min or more, with a graph index): then the index searches them, and while it is being built
	// search reads them from SQLite, one row at a time.
	vecsHeld atomic.Bool
}

type Node struct {
	ID        int64
	Kind      string
	Title     string
	Body      string
	Status    string
	Meta      string // optional extra fields as JSON text
	Review    string // mind-wire's status for this node: unchecked, pending, done
	Version   int
	CreatedBy string
	UpdatedAt string
	Recalls   int     // how often it was placed in a context or found by a search
	Helped    int     // times it was part of work that went well
	Misled    int     // times it was found to have caused a mistake
	Sim       float64 // raw vector similarity to the query (search only)
	Score     float64 // match score 0-100 shown to the agent (search only); -1 when only keywords were available
	FTS       bool    // keyword hit (search only)
}

// track is a memory's record in use. It moves the memory up or down in search: one that keeps helping rises a
// little, one that misled sinks a lot, and among equals the more recently written one goes first.
type track struct {
	helped, misled int
	updated        int64 // unix time of the last change
}

// bonus is added to the match score (0-100).
func (t track) bonus() float64 {
	return float64(min(max(t.helped-3*t.misled, -15), 5))
}

// fresh only orders results that score the same; it never lifts a memory over the recall bar.
func (t track) fresh(now int64) float64 {
	days := float64(now-t.updated) / 86400
	switch {
	case t.updated == 0 || days >= 180:
		return 0
	case days <= 30:
		return 3
	}
	return 3 * (180 - days) / 150
}

func unixOf(ts string) int64 {
	t, err := time.Parse(tsLayout, ts)
	if err != nil {
		return 0
	}
	return t.Unix()
}

func vecToBlob(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(x))
	}
	return b
}

func blobToVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v
}

func dot(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

// load reads what search needs about every node into RAM: kind and status always, the vectors only when
// withVecs (no graph index, or memory small enough that search runs in RAM).
func (m *Memory) load(withVecs bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dead, m.kind, m.vecs, m.trk = map[int64]bool{}, map[int64]string{}, map[int64][]float32{}, map[int64]track{}
	m.vecsHeld.Store(withVecs)
	col := "NULL"
	if withVecs {
		col = "embedding"
	}
	rows, err := m.app.db.Query(`SELECT id, ` + col + `, status, kind, helped, misled, updated_at FROM nodes`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var b []byte
		var status, kind, upd string
		var t track
		if rows.Scan(&id, &b, &status, &kind, &t.helped, &t.misled, &upd) != nil {
			continue
		}
		t.updated = unixOf(upd)
		m.kind[id], m.trk[id] = kind, t
		if len(b) > 0 {
			m.vecs[id] = blobToVec(b)
		}
		if status != "active" {
			m.dead[id] = true
		}
	}
}

// setVec records a node's new vector (already saved in SQLite) for search.
func (m *Memory) setVec(id int64, vec []float32) {
	if vec != nil && m.vecsHeld.Load() {
		m.mu.Lock()
		m.vecs[id] = vec
		m.mu.Unlock()
	}
	m.mirror(id)
}

// vecOf returns a node's stored vector.
func (m *Memory) vecOf(id int64) []float32 {
	m.mu.RLock()
	v := m.vecs[id]
	m.mu.RUnlock()
	if v == nil && !m.vecsHeld.Load() {
		var b []byte
		if m.app.db.QueryRow(`SELECT embedding FROM nodes WHERE id=?`, id).Scan(&b) == nil && len(b) > 0 {
			v = blobToVec(b)
		}
	}
	return v
}

// eachVec calls fn for every stored vector: from RAM, or straight from SQLite when the vectors are not held in
// RAM (while the graph index is being built, or if it fails in the middle of a search).
func (m *Memory) eachVec(fn func(id int64, v []float32)) {
	if m.vecsHeld.Load() {
		m.mu.RLock()
		defer m.mu.RUnlock()
		for id, v := range m.vecs {
			fn(id, v)
		}
		return
	}
	rows, err := m.app.db.Query(`SELECT id, embedding FROM nodes WHERE embedding IS NOT NULL`)
	if err != nil {
		return
	}
	defer rows.Close()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for rows.Next() {
		var id int64
		var b []byte
		if rows.Scan(&id, &b) == nil {
			fn(id, blobToVec(b))
		}
	}
}

func nodeText(kind, title, body string) string { return kind + ": " + title + "\n" + body }

func (m *Memory) Get(id int64) (*Node, error) {
	n := &Node{}
	err := m.app.db.QueryRow(`SELECT id,kind,title,body,status,meta,review,version,created_by,updated_at,recalls,helped,misled FROM nodes WHERE id=?`, id).
		Scan(&n.ID, &n.Kind, &n.Title, &n.Body, &n.Status, &n.Meta, &n.Review, &n.Version, &n.CreatedBy, &n.UpdatedAt, &n.Recalls, &n.Helped, &n.Misled)
	if err != nil {
		return nil, fmt.Errorf("node #%d not found", id)
	}
	return n, nil
}

// Add creates a node unless an equivalent one exists; then it returns the existing id.
func (m *Memory) Add(ctx context.Context, kind, title, body, meta string, srcMsg int64, by string) (id int64, existed bool, err error) {
	kind = normKind(kind)
	title = strings.TrimSpace(title)
	if kind == "" {
		kind = "fact"
	}
	if title == "" {
		return 0, false, fmt.Errorf("node title is required")
	}
	if m.app.db.QueryRow(`SELECT id FROM nodes WHERE kind=? AND lower(title)=lower(?) AND status='active'`, kind, title).Scan(&id) == nil {
		return id, true, nil
	}
	vec, embErr := m.app.llm.EmbedOne(ctx, nodeText(kind, title, body))
	if embErr == nil {
		if best, sim := m.nearest(vec, 0); best != 0 && sim >= 0.93 {
			if n, e := m.Get(best); e == nil && n.Kind == kind && n.Status == "active" {
				return best, true, nil
			}
		}
	}
	var blob any
	if embErr == nil {
		blob = vecToBlob(vec)
	}
	res, err := m.app.db.Exec(`INSERT INTO nodes(kind,title,body,meta,source_msg_id,created_by,review,embedding,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, kind, title, body, meta, srcMsg, by, reviewFor(by), blob, now(), now())
	if err != nil {
		return 0, false, err
	}
	id, _ = res.LastInsertId()
	m.mu.Lock()
	m.kind[id], m.trk[id] = kind, track{updated: time.Now().Unix()}
	m.mu.Unlock()
	m.setVec(id, vec) // vec is nil when the embedding failed; backfill makes it later
	m.app.hub.publish(Event{"type": "node", "action": "created", "id": id, "kind": kind, "title": title, "by": by})
	return id, false, nil
}

// reviewFor is the review status of something just written: mind-wire's own work needs no second look.
func reviewFor(by string) string {
	if by == "mindwire" || by == "system" {
		return "done"
	}
	return "unchecked"
}

// NodeEdit holds the fields to change on a node; empty fields are left as they are.
type NodeEdit struct{ Title, Body, Kind, Meta, Status string }

// Update changes a node and keeps the previous version in node_history. Nothing is ever deleted.
func (m *Memory) Update(ctx context.Context, id int64, e NodeEdit, reason, by string) error {
	n, err := m.Get(id)
	if err != nil {
		return err
	}
	pick := func(new, old string) string {
		if strings.TrimSpace(new) != "" {
			return new
		}
		return old
	}
	nt, nb, ns, nm := pick(e.Title, n.Title), pick(e.Body, n.Body), pick(e.Status, n.Status), pick(e.Meta, n.Meta)
	nk := pick(normKind(e.Kind), n.Kind)
	if n.Kind == "working_state" {
		nk = n.Kind
	}
	// a thread is open while active and closed when done; closed is not a judgement on its truth, so only threads have it
	switch {
	case ns == "closed" && nk != "thread":
		return fmt.Errorf("only a thread can be closed: set status 'superseded' when a memory is no longer true")
	case ns != "active" && ns != "superseded" && ns != "closed":
		return fmt.Errorf("status must be 'active', 'superseded' or (for a thread) 'closed'")
	}
	if nt == n.Title && nb == n.Body && ns == n.Status && nk == n.Kind && nm == n.Meta {
		return nil
	}
	m.app.db.Exec(`INSERT INTO node_history(node_id,version,title,body,status,reason,changed_by,changed_at) VALUES(?,?,?,?,?,?,?,?)`,
		id, n.Version, n.Title, n.Body, n.Status, reason, by, now())
	_, err = m.app.db.Exec(`UPDATE nodes SET title=?, body=?, status=?, kind=?, meta=?, version=version+1, review=?, updated_at=? WHERE id=?`,
		nt, nb, ns, nk, nm, reviewFor(by), now(), id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.kind[id] = nk
	t := m.trk[id]
	t.updated = time.Now().Unix()
	m.trk[id] = t
	if ns == "active" {
		delete(m.dead, id)
	} else {
		m.dead[id] = true
	}
	m.mu.Unlock()
	action := "updated"
	if ns != n.Status {
		switch {
		case ns == "superseded" || ns == "closed":
			action = ns
		case n.Status == "closed":
			action = "reopened"
		}
	}
	m.app.hub.publish(Event{"type": "node", "action": action, "id": id, "kind": n.Kind, "title": nt, "by": by})
	if nt != n.Title || nb != n.Body || nk != n.Kind {
		if vec, e := m.app.llm.EmbedOne(ctx, nodeText(nk, nt, nb)); e == nil {
			m.app.db.Exec(`UPDATE nodes SET embedding=? WHERE id=?`, vecToBlob(vec), id)
			m.setVec(id, vec)
			return nil
		}
	}
	m.mirror(id)
	return nil
}

func (m *Memory) Link(src, dst int64, rel, by string) error {
	rel = strings.ToLower(strings.TrimSpace(rel))
	if rel == "" {
		rel = "related_to"
	}
	if src == dst {
		return fmt.Errorf("cannot link a node to itself")
	}
	for _, id := range []int64{src, dst} {
		if _, err := m.Get(id); err != nil {
			return err
		}
	}
	_, err := m.app.db.Exec(`INSERT OR IGNORE INTO edges(src,dst,rel,created_by,created_at) VALUES(?,?,?,?,?)`, src, dst, rel, by, now())
	m.mirrorEdge(src, dst, rel)
	m.app.hub.publish(Event{"type": "edge", "src": src, "dst": dst, "rel": rel, "by": by})
	return err
}

// Unlink removes one connection.
func (m *Memory) Unlink(src, dst int64, rel string) error {
	rel = strings.ToLower(strings.TrimSpace(rel))
	res, err := m.app.db.Exec(`DELETE FROM edges WHERE src=? AND dst=? AND rel=?`, src, dst, rel)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no connection #%d -[%s]-> #%d", src, rel, dst)
	}
	m.mirrorEdge(src, dst, rel)
	m.app.hub.publish(Event{"type": "edge", "src": src, "dst": dst, "rel": rel, "by": "removed"})
	return nil
}

func (m *Memory) nearest(vec []float32, exclude int64) (int64, float64) {
	if top := m.topVec(vec, 1, exclude, false); len(top) > 0 {
		return top[0].id, top[0].sim
	}
	return 0, -1
}

type scored struct {
	id  int64
	sim float64
}

// topVec returns the n nodes whose vectors are closest to vec, best first.
func (m *Memory) topVec(vec []float32, n int, exclude int64, withDead bool) []scored {
	if m.indexSearch() {
		if got, err := m.g.Nearest(vec, n+1, GraphFilter{Dead: withDead}); err == nil {
			out := got[:0]
			for _, s := range got {
				if s.id != exclude && len(out) < n {
					out = append(out, s)
				}
			}
			return out
		} else {
			m.graphFail("search", err)
		}
	}
	var all []scored
	m.eachVec(func(id int64, v []float32) {
		if id != exclude && (withDead || !m.dead[id]) && m.kind[id] != "working_state" {
			all = append(all, scored{id, dot(vec, v)})
		}
	})
	sort.Slice(all, func(i, j int) bool { return all[i].sim > all[j].sim })
	if len(all) > n {
		all = all[:n]
	}
	return all
}

// stopWords are too common to say anything about a memory; with them in the query nearly every node is a keyword hit.
var stopWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a about after all also am an and any are as at be because been but by can could did do does for from
		get give go had has have he her here him his how i if in into is it its just know let like me more my no not now of on one only
		or our out please she should so some tell than that the their them then there these they this to up us was we were what when
		where which who why will with would you your hi hello hey thanks thank ok okay yes
		o os as um uma de do da dos das e em no na que para por com se eu tu ele ela me meu minha`) {
		stopWords[w] = true
	}
}

func ftsQuery(q string) string {
	words := strings.FieldsFunc(q, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	var parts, all []string
	for _, w := range words {
		if len(w) < 2 || len(all) >= 16 {
			continue
		}
		all = append(all, `"`+w+`"`)
		if !stopWords[strings.ToLower(w)] {
			parts = append(parts, `"`+w+`"`)
		}
	}
	if len(parts) == 0 {
		parts = all // a query made only of common words is still searched as written
	}
	return strings.Join(parts, " OR ")
}

// Find describes one memory search.
type Find struct {
	Query         string
	Vec           []float32 // the query's embedding, if the caller already has it
	K             int       // how many results
	Kind, NotKind string    // only this kind / every kind except these (one kind, or several separated by commas)
	Dead          bool      // include superseded nodes and closed threads
	Min           float64   // lowest match score (0-100) to return
	KeywordOnly   bool      // do not try to embed the query (the caller already knows embeddings are unavailable)
}

// score turns a raw cosine similarity into the 0-100 match score the agent works with. Embedding models give
// even unrelated text a fair similarity, so everything at or below the configured floor counts as 0.
func (m *Memory) score(sim float64) float64 {
	f := m.app.cfg.SimFloor
	return 100 * min(max((sim-f)/(1-f), 0), 1)
}

// Search ranks nodes by meaning (vector similarity) with a bonus for keyword hits, and keeps those at or above
// the minimum score. Without embeddings (server down) it falls back to keyword order alone.
func (m *Memory) Search(ctx context.Context, f Find) ([]Node, error) {
	if f.K <= 0 {
		f.K = 5
	}
	keep := func(id int64) bool {
		k := m.kind[id]
		return k != "working_state" && (f.Kind == "" || k == f.Kind) && !kindIn(f.NotKind, k) && (f.Dead || !m.dead[id])
	}
	if f.Vec == nil && !f.KeywordOnly {
		f.Vec, _ = m.app.llm.EmbedQuery(ctx, f.Query)
	}
	var fts []int64 // keyword hits, best first
	if fq := ftsQuery(f.Query); fq != "" {
		if rows, err := m.app.db.Query(`SELECT rowid FROM nodes_fts WHERE nodes_fts MATCH ? ORDER BY rank LIMIT 200`, fq); err == nil {
			for rows.Next() {
				var id int64
				rows.Scan(&id)
				fts = append(fts, id)
			}
			rows.Close()
		}
	}
	type hit struct {
		id               int64
		sim, score, rank float64
		fts              bool
	}
	var hits []hit
	if f.Vec != nil {
		isFTS := map[int64]bool{}
		for _, id := range fts {
			isFTS[id] = true
		}
		add := func(id int64, sim float64) {
			h := hit{id: id, sim: sim, fts: isFTS[id]}
			h.score = m.score(h.sim)
			if h.fts {
				h.score = min(h.score+10, 100) // the words themselves appear in the memory
			}
			if h.score+5 >= f.Min { // 5 is the most a good track record can add
				hits = append(hits, h)
			}
		}
		var near []scored
		var err error = fmt.Errorf("no index")
		if m.indexSearch() {
			// the index gives the closest nodes; keyword hits outside them are scored from their own vectors,
			// so the result is the same as scoring every node
			if near, err = m.g.Nearest(f.Vec, max(f.K*4, 40), GraphFilter{Kind: f.Kind, NotKind: f.NotKind, Dead: f.Dead}); err != nil {
				m.graphFail("search", err)
			}
		}
		if err == nil {
			seen := map[int64]bool{}
			for _, s := range near {
				seen[s.id] = true
				add(s.id, s.sim)
			}
			m.mu.RLock()
			var extra []int64
			for _, id := range fts {
				if !seen[id] && keep(id) {
					extra = append(extra, id)
				}
			}
			m.mu.RUnlock()
			for _, id := range extra {
				if v := m.vecOf(id); len(v) == len(f.Vec) {
					add(id, dot(f.Vec, v))
				}
			}
		} else {
			m.eachVec(func(id int64, v []float32) {
				if keep(id) {
					add(id, dot(f.Vec, v))
				}
			})
		}
		// what a memory has shown in use moves it up or down; among equals the fresher one goes first
		kept, nowU := hits[:0], time.Now().Unix()
		m.mu.RLock()
		for _, h := range hits {
			t := m.trk[h.id]
			if h.score = min(max(h.score+t.bonus(), 0), 100); h.score >= f.Min {
				h.rank = h.score + t.fresh(nowU)
				kept = append(kept, h)
			}
		}
		m.mu.RUnlock()
		hits = kept
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].rank > hits[j].rank })
	} else {
		m.mu.RLock()
		for _, id := range fts {
			if keep(id) {
				hits = append(hits, hit{id: id, score: -1, fts: true})
			}
		}
		m.mu.RUnlock()
	}
	var out []Node
	for _, h := range hits {
		n, err := m.Get(h.id)
		if err != nil {
			continue
		}
		n.Sim, n.Score, n.FTS = h.sim, h.score, h.fts
		out = append(out, *n)
		if len(out) >= f.K {
			break
		}
	}
	return out, nil
}

// kindIn reports whether kind k is in list, one kind or several separated by commas.
func kindIn(list, k string) bool {
	for _, x := range strings.Split(list, ",") {
		if x = strings.TrimSpace(x); x != "" && x == k {
			return true
		}
	}
	return false
}

// Similar returns nodes close to an existing node (used by mind-wire).
func (m *Memory) Similar(id int64, k int, minSim float64) []Node {
	vec := m.vecOf(id)
	if vec == nil {
		return nil
	}
	var out []Node
	for _, s := range m.topVec(vec, k, id, false) {
		if s.sim < minSim {
			break
		}
		if n, err := m.Get(s.id); err == nil {
			n.Sim = s.sim
			out = append(out, *n)
		}
	}
	return out
}

func (m *Memory) edgeLines(id int64, limit int) []string {
	rows, err := m.app.db.Query(`SELECT e.src, e.dst, e.rel, n.id, n.kind, n.title FROM edges e
		JOIN nodes n ON n.id = CASE WHEN e.src=?1 THEN e.dst ELSE e.src END
		WHERE e.src=?1 OR e.dst=?1 LIMIT ?2`, id, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var src, dst, oid int64
		var rel, kind, title string
		rows.Scan(&src, &dst, &rel, &oid, &kind, &title)
		if src == id {
			out = append(out, fmt.Sprintf("    -[%s]-> #%d [%s] %s", rel, oid, kind, title))
		} else {
			out = append(out, fmt.Sprintf("    <-[%s]- #%d [%s] %s", rel, oid, kind, title))
		}
	}
	return out
}

// Format renders a node as text for the model, with at most `edges` of its connections.
func (m *Memory) Format(n Node, edges int, bodyMax int) string {
	s := fmt.Sprintf("#%d [%s] %s", n.ID, n.Kind, n.Title)
	if n.Score > 0 {
		s += fmt.Sprintf(" (%.0f%% match)", n.Score)
	}
	if n.Status != "active" {
		s += " (" + strings.ToUpper(n.Status) + ")"
	}
	if n.Body != "" {
		s += "\n    " + strings.ReplaceAll(clip(n.Body, bodyMax), "\n", "\n    ")
	}
	if n.Meta != "" && n.Meta != "{}" {
		s += "\n    meta: " + clip(n.Meta, 200)
	}
	if n.Helped+n.Misled > 0 {
		s += fmt.Sprintf("\n    track record: helped %d times, misled %d times", n.Helped, n.Misled)
		if n.Misled >= 3 && n.Misled > n.Helped {
			s += " (OFTEN MISLEADING: check it before relying on it)"
		}
	}
	if len(n.UpdatedAt) >= 10 {
		s += "\n    (v" + fmt.Sprint(n.Version) + ", updated " + n.UpdatedAt[:10] + ")"
	}
	if edges > 0 {
		if el := m.edgeLines(n.ID, edges); len(el) > 0 {
			s += "\n" + strings.Join(el, "\n")
		}
	}
	return s
}

// Traverse walks the graph breadth-first from the start nodes, both edge directions.
func (m *Memory) Traverse(start []int64, depth int, rel string) string {
	if depth < 1 {
		depth = 1
	}
	if depth > 4 {
		depth = 4
	}
	seen := map[int64]bool{}
	frontier := start
	var sb strings.Builder
	count := 0
	for d := 0; d <= depth && len(frontier) > 0 && count < 30; d++ {
		var next []int64
		for _, id := range frontier {
			if seen[id] || count >= 30 {
				continue
			}
			seen[id] = true
			n, err := m.Get(id)
			if err != nil {
				fmt.Fprintf(&sb, "#%d not found\n", id)
				continue
			}
			count++
			fmt.Fprintf(&sb, "[hop %d] %s\n", d, m.Format(*n, 12, 600))
			var rows *sql.Rows
			if rel != "" {
				rows, err = m.app.db.Query(`SELECT src,dst FROM edges WHERE (src=?1 OR dst=?1) AND rel=?2`, id, rel)
			} else {
				rows, err = m.app.db.Query(`SELECT src,dst FROM edges WHERE src=?1 OR dst=?1`, id)
			}
			if err != nil {
				continue
			}
			for rows.Next() {
				var s, t int64
				rows.Scan(&s, &t)
				if s == id {
					next = append(next, t)
				} else {
					next = append(next, s)
				}
			}
			rows.Close()
		}
		frontier = next
	}
	if count == 0 {
		return "no nodes found"
	}
	return sb.String()
}

// normKind writes a kind the one way it is stored: lower case, words joined by "_", at most 40 characters.
// Kinds are not a fixed list: the agent may use a new one, which mind-wire then approves or folds into another.
func normKind(k string) string {
	k = strings.Join(strings.FieldsFunc(strings.ToLower(k), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), "_")
	if r := []rune(k); len(r) > 40 {
		k = string(r[:40])
	}
	return k
}

// Recalled notes that these memories were put in front of the agent (in a starting context or by a search).
func (m *Memory) Recalled(ids []int64) {
	if len(ids) == 0 {
		return
	}
	in := make([]string, len(ids))
	for i, id := range ids {
		in[i] = fmt.Sprint(id)
	}
	m.app.db.Exec(`UPDATE nodes SET recalls=recalls+1, last_recalled=? WHERE id IN (`+strings.Join(in, ",")+`)`, now())
}

// Rate records that a memory helped, or misled, by the given weight. This is its track record: it does not
// change the memory's text or version, only how it ranks in search and what mind-wire is told about it.
func (m *Memory) Rate(id int64, helped bool, weight int) error {
	col := "misled"
	if helped {
		col = "helped"
	}
	res, err := m.app.db.Exec(`UPDATE nodes SET `+col+`=`+col+`+? WHERE id=?`, weight, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("node #%d not found", id)
	}
	m.mu.Lock()
	t := m.trk[id]
	if helped {
		t.helped += weight
	} else {
		t.misled += weight
	}
	m.trk[id] = t
	m.mu.Unlock()
	return nil
}
