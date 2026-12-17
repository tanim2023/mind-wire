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

// Memory is the graph store: nodes + edges in SQLite, which is the only place anything is kept. What search
// needs is read into RAM at start (vectors.go says how vectors are searched).
type Memory struct {
	app  *App
	mu   sync.RWMutex
	vecs map[int64][]float32 // every stored vector while vecsHeld; otherwise empty
	idx  bitIndex            // one bit per number of every stored vector
	dead map[int64]bool      // superseded nodes and closed threads: kept, but left out of normal search so they cannot crowd out live ones
	kind map[int64]string
	trk  map[int64]track // what each memory has shown in use, for ranking

	// vecsHeld says that vecs holds every stored vector and search is exact. It is false when memory has
	// exact_search_max memories or more: then the bits pick the candidates and only those are read in full.
	vecsHeld atomic.Bool

	roOnce sync.Once
	ro     *sql.DB // a second, read-only connection for queries written by a model (query.go)
}

type Node struct {
	ID        int64
	Kind      string
	Title     string
	Body      string
	Summary   string // a sentence or two on what the body holds; shown in its place when the body is too long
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

// load reads what search needs about every node into RAM: kind, status and the bits of its vector always, the
// full vectors only when there are fewer than exact_search_max memories.
func (m *Memory) load() {
	m.fillBits()
	var count, words int
	m.app.db.QueryRow(`SELECT COUNT(*) FROM nodes`).Scan(&count)
	// the size of the newest vector is the one searched; older vectors of another size wait to be made again
	m.app.db.QueryRow(`SELECT length(ebits)/8 FROM nodes WHERE ebits IS NOT NULL ORDER BY id DESC LIMIT 1`).Scan(&words)
	withVecs := count < m.app.conf().ExactSearchMax
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dead, m.kind, m.vecs, m.trk = map[int64]bool{}, map[int64]string{}, map[int64][]float32{}, map[int64]track{}
	m.idx = bitIndex{w: words}
	m.vecsHeld.Store(withVecs)
	col := "NULL"
	if withVecs {
		col = "embedding"
	}
	rows, err := m.app.db.Query(`SELECT id, ` + col + `, ebits, status, kind, helped, misled, updated_at FROM nodes ORDER BY id`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var b, eb []byte
		var status, kind, upd string
		var t track
		if rows.Scan(&id, &b, &eb, &status, &kind, &t.helped, &t.misled, &upd) != nil {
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
		m.idx.set(id, kind, status != "active", blobToBits(eb))
	}
}

// close ends what Memory holds open beside the database itself.
func (m *Memory) close() {
	if m.ro != nil {
		m.ro.Close()
	}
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

func nodeText(kind, title, body string) string { return kind + ": " + title + "\n" + body }

func (m *Memory) Get(id int64) (*Node, error) {
	n := &Node{}
	err := m.app.db.QueryRow(`SELECT id,kind,title,body,summary,status,meta,review,version,created_by,updated_at,recalls,helped,misled FROM nodes WHERE id=?`, id).
		Scan(&n.ID, &n.Kind, &n.Title, &n.Body, &n.Summary, &n.Status, &n.Meta, &n.Review, &n.Version, &n.CreatedBy, &n.UpdatedAt, &n.Recalls, &n.Helped, &n.Misled)
	if err != nil {
		return nil, fmt.Errorf("node #%d not found", id)
	}
	return n, nil
}

// Add creates a node unless an equivalent one exists; then it returns the existing id.
func (m *Memory) Add(ctx context.Context, kind, title, body, meta string, srcMsg int64, by string) (id int64, existed bool, err error) {
	return m.AddNode(ctx, NewNode{Kind: kind, Title: title, Body: body, Meta: meta, SrcMsg: srcMsg, By: by})
}

// NewNode is a memory to be added. Summary is optional: mind-wire writes one later for a long body.
type NewNode struct {
	Kind, Title, Body, Summary, Meta, By string
	SrcMsg                               int64
}

// AddNode is Add with every field, the summary included.
func (m *Memory) AddNode(ctx context.Context, nn NewNode) (id int64, existed bool, err error) {
	kind, title, body, summary, meta, srcMsg, by := normKind(nn.Kind), strings.TrimSpace(nn.Title), nn.Body, strings.TrimSpace(nn.Summary), nn.Meta, nn.SrcMsg, nn.By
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
	var blob, eb any
	if embErr == nil {
		blob, eb = vecToBlob(vec), bitsToBlob(vecBits(vec))
	}
	res, err := m.app.db.Exec(`INSERT INTO nodes(kind,title,body,summary,meta,source_msg_id,created_by,review,embedding,ebits,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, kind, title, body, summary, meta, srcMsg, by, reviewFor(by), blob, eb, now(), now())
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
type NodeEdit struct{ Title, Body, Summary, Kind, Meta, Status string }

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
	nsum := strings.TrimSpace(pick(e.Summary, n.Summary))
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
	if nt == n.Title && nb == n.Body && nsum == n.Summary && ns == n.Status && nk == n.Kind && nm == n.Meta {
		return nil
	}
	m.app.db.Exec(`INSERT INTO node_history(node_id,version,title,body,summary,status,reason,changed_by,changed_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		id, n.Version, n.Title, n.Body, n.Summary, n.Status, reason, by, now())
	_, err = m.app.db.Exec(`UPDATE nodes SET title=?, body=?, summary=?, status=?, kind=?, meta=?, version=version+1, review=?, updated_at=? WHERE id=?`,
		nt, nb, nsum, ns, nk, nm, reviewFor(by), now(), id)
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
	m.idx.meta(id, nk, ns != "active")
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
			m.saveVec(id, vec)
		} else {
			// The old vector describes the old text. Without one the memory is still found by its words, and
			// backfill makes the new vector as soon as the embedding server answers again.
			m.dropVec(id)
		}
	}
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
	all := m.near(vec, n, func(kind string) bool { return kind != "working_state" }, withDead, exclude)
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
	f := m.app.conf().SimFloor
	return 100 * min(max((sim-f)/(1-f), 0), 1)
}

// Search ranks nodes by meaning (vector similarity) with a bonus for keyword hits, and keeps those at or above
// the minimum score. Without embeddings (server down) it falls back to keyword order alone.
func (m *Memory) Search(ctx context.Context, f Find) ([]Node, error) {
	if f.K <= 0 {
		f.K = 5
	}
	pass := func(k string) bool {
		return k != "working_state" && (f.Kind == "" || k == f.Kind) && !kindIn(f.NotKind, k)
	}
	keep := func(id int64) bool { return pass(m.kind[id]) && (f.Dead || !m.dead[id]) }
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
		// The closest nodes by vector: all of them in exact mode, the candidates the bits picked in compact mode.
		// Keyword hits that are not among them are scored from their own vectors, so a memory that holds the very
		// words of the query is never missed because of the bits.
		seen := map[int64]bool{}
		for _, s := range m.near(f.Vec, f.K, pass, f.Dead, 0) {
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
		for _, s := range m.sims(f.Vec, extra) {
			add(s.id, s.sim)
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
		s += "\n    " + strings.ReplaceAll(n.Brief(bodyMax), "\n", "\n    ")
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

// summaryAt is the body length from which a memory should have a summary: anything longer is cut somewhere the
// model sees it in a list (threads at 400 characters, recalled memories at 500).
const summaryAt = 400

// Brief is the body as the model sees it in a list: whole when it fits in max characters, otherwise the summary
// (or, until mind-wire has written one, the start of the body) and how to read all of it.
func (n Node) Brief(max int) string {
	r := []rune(n.Body)
	if len(r) <= max {
		return n.Body
	}
	lead := "summary: " + n.Summary
	if n.Summary == "" || len([]rune(n.Summary)) > max {
		lead = string(r[:max]) + "…"
	}
	if n.Kind == "skill" {
		return lead + fmt.Sprintf("\n[this is part of the skill; all %d characters: search_memory node_ids=[%d] full=true. Read it whole before you follow it]", len(r), n.ID)
	}
	return lead + fmt.Sprintf("\n[full text %d characters: search_memory node_ids=[%d] full=true]", len(r), n.ID)
}

// Full gives one memory whole: its summary, meta, connections and the body a page at a time from character
// `from`, with the call for the next page when there is more.
func (m *Memory) Full(id int64, from int) string {
	n, err := m.Get(id)
	if err != nil {
		return fmt.Sprintf("#%d not found", id)
	}
	head := *n
	head.Body, head.Meta = "", ""
	s := m.Format(head, 30, 0)
	if n.Summary != "" {
		s += "\n    summary: " + n.Summary
	}
	if n.Meta != "" && n.Meta != "{}" {
		s += "\n    meta: " + n.Meta
	}
	r := []rune(n.Body)
	from = min(max(from, 0), len(r))
	to := min(from+mwPageMax, len(r))
	s += "\n    full text:\n" + string(r[from:to])
	if from > 0 || to < len(r) {
		s += fmt.Sprintf("\n[characters %d to %d of %d", from, to, len(r))
		if to < len(r) {
			s += fmt.Sprintf("; next page: search_memory node_ids=[%d] full=true from=%d", id, to)
		}
		s += "]"
	}
	return s
}

// Traverse walks the graph breadth-first from the start nodes, both edge directions. It also gives the ids of
// the nodes it showed, so the run can mark them as looked up.
func (m *Memory) Traverse(start []int64, depth int, rel string) (string, []int64) {
	if depth < 1 {
		depth = 1
	}
	if depth > 4 {
		depth = 4
	}
	seen := map[int64]bool{}
	frontier := start
	var sb strings.Builder
	var shown []int64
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
			shown = append(shown, id)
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
		return "no nodes found", nil
	}
	return sb.String(), shown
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
