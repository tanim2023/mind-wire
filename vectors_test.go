package main

import (
	"context"
	"math"
	"math/rand"
	"strings"
	"testing"
)

// randVec is a random vector of length 1; near is a copy of v moved a little in a random direction.
func randVec(r *rand.Rand, dim int) []float32 {
	v := make([]float32, dim)
	var n float64
	for i := range v {
		v[i] = float32(r.NormFloat64())
		n += float64(v[i]) * float64(v[i])
	}
	n = math.Sqrt(n)
	for i := range v {
		v[i] = float32(float64(v[i]) / n)
	}
	return v
}

func nearVec(r *rand.Rand, v []float32, noise float64) []float32 {
	out := make([]float32, len(v))
	var n float64
	for i, x := range randVec(r, len(v)) {
		out[i] = v[i] + float32(noise)*x
		n += float64(out[i]) * float64(out[i])
	}
	n = math.Sqrt(n)
	for i := range out {
		out[i] = float32(float64(out[i]) / n)
	}
	return out
}

func anyKind(string) bool { return true }

// The bits must put the true nearest vector among the candidates, and the filters must hold inside the search.
func TestBitIndexFindsTheNearest(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	const dim, total = 256, 30000
	var x bitIndex
	vecs := make([][]float32, total)
	for i := range vecs {
		vecs[i] = randVec(r, dim)
		kind := "fact"
		if i%10 == 0 {
			kind = "skill"
		}
		x.set(int64(i+1), kind, i%7 == 0, vecBits(vecs[i]))
	}
	has := func(ids []int64, id int64) bool {
		for _, v := range ids {
			if v == id {
				return true
			}
		}
		return false
	}
	for _, i := range []int{1, 2, 500, 12345, 29999} { // none of them dead (i%7 != 0)
		q := vecBits(nearVec(r, vecs[i], 0.6))
		got := x.nearest(q, 200, anyKind, false, 0)
		if len(got) != 200 {
			t.Fatalf("asked for 200 candidates, got %d", len(got))
		}
		if !has(got, int64(i+1)) {
			t.Errorf("vector %d is not among the candidates of a query made from it", i+1)
		}
		if has(x.nearest(q, 200, anyKind, false, int64(i+1)), int64(i+1)) {
			t.Errorf("the excluded node %d came back", i+1)
		}
	}
	// a dead node is found only when asked for
	q := vecBits(vecs[7])
	if has(x.nearest(q, 50, anyKind, false, 0), 8) {
		t.Error("a superseded node was among the candidates")
	}
	if !has(x.nearest(q, 50, anyKind, true, 0), 8) {
		t.Error("a superseded node was not found when asked for")
	}
	// a narrow kind is searched inside that kind: all its candidates are of it
	skills := x.nearest(vecBits(vecs[20]), 100, func(k string) bool { return k == "skill" }, true, 0)
	if len(skills) != 100 || !has(skills, 21) {
		t.Fatalf("search inside one kind: %d candidates, the node itself found: %v", len(skills), has(skills, 21))
	}
	for _, id := range skills {
		if (id-1)%10 != 0 {
			t.Fatalf("node %d is not a skill", id)
		}
	}
	// a node that changes kind or dies is filtered by its new state; a replaced vector is found by its new bits
	x.meta(21, "fact", false)
	if has(x.nearest(vecBits(vecs[20]), 100, func(k string) bool { return k == "skill" }, true, 0), 21) {
		t.Error("a node that is no longer a skill was found among the skills")
	}
	x.set(3, "fact", false, vecBits(vecs[20]))
	if !has(x.nearest(vecBits(vecs[20]), 2, anyKind, true, 0), 3) || len(x.ids) != total {
		t.Error("a replaced vector is not found by its new bits")
	}
	// fewer rows than asked for: all of them
	if got := x.nearest(q, total*2, anyKind, true, 0); len(got) != total {
		t.Errorf("asked for more than there is: got %d of %d", len(got), total)
	}
}

// Ids that arrive out of order (two memories written at the same moment) still end up sorted.
func TestBitIndexKeepsOrder(t *testing.T) {
	var x bitIndex
	for _, id := range []int64{5, 2, 9, 1, 7} {
		x.set(id, "fact", false, []uint64{uint64(id)})
	}
	for i, want := range []int64{1, 2, 5, 7, 9} {
		if x.ids[i] != want || x.bits[i] != uint64(want) {
			t.Fatalf("position %d holds id %d with bits %d, want %d", i, x.ids[i], x.bits[i], want)
		}
	}
	x.set(5, "fact", false, []uint64{1, 2}) // a vector of another size takes the node out of the index
	if _, found := x.pos(5); found || len(x.ids) != 4 || len(x.bits) != 4 {
		t.Fatalf("a node with bits of another size stayed: %v", x.ids)
	}
}

// compact puts a test agent in compact mode, as if memory had grown past exact_search_max.
func compact(a *App) {
	a.conf().ExactSearchMax = 0
	a.mem.load()
}

// Search in compact mode gives what exact search gives, with the same scores, also after a restart.
func TestCompactSearchMatchesExact(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	add := func(kind, title, body string) int64 {
		id, _, err := a.mem.Add(ctx, kind, title, body, "", 0, "user")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	coffee := add("preference", "Coffee order", "flat white with oat milk every morning")
	add("fact", "Bicycle", "a blue road bicycle kept in the garage")
	skill := add("skill", "Brew coffee", "grind the beans, pour hot water, wait four minutes")
	old := add("fact", "Old coffee order", "espresso with sugar every morning")
	if err := a.mem.Update(ctx, old, NodeEdit{Status: "superseded"}, "changed", "user"); err != nil {
		t.Fatal(err)
	}
	type row struct {
		id    int64
		score float64
	}
	search := func(f Find) []row {
		got, err := a.mem.Search(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var out []row
		for _, n := range got {
			out = append(out, row{n.ID, math.Round(n.Score*1000) / 1000})
		}
		return out
	}
	finds := []Find{
		{Query: "coffee every morning", K: 10},
		{Query: "coffee every morning", K: 10, Dead: true},
		{Query: "how to brew coffee", K: 10, Kind: "skill"},
		{Query: "coffee", K: 10, NotKind: "skill,preference"},
	}
	var exact [][]row
	for _, f := range finds {
		exact = append(exact, search(f))
	}
	if len(exact[0]) == 0 || exact[0][0].id != coffee || len(exact[2]) != 1 || exact[2][0].id != skill {
		t.Fatalf("exact search did not find what it should: %v", exact)
	}
	check := func(when string) {
		if a.mem.vecsHeld.Load() || len(a.mem.vecs) != 0 {
			t.Fatalf("%s: full vectors are held in RAM in compact mode", when)
		}
		for i, f := range finds {
			got := search(f)
			if len(got) != len(exact[i]) {
				t.Fatalf("%s, search %d: got %v, exact search gave %v", when, i, got, exact[i])
			}
			for j := range got {
				if got[j] != exact[i][j] {
					t.Errorf("%s, search %d: got %v, exact search gave %v", when, i, got, exact[i])
					break
				}
			}
		}
	}
	compact(a)
	check("compact")

	// a memory written in compact mode is found at once, and one whose text changes is found by the new text
	tea := add("preference", "Tea", "green tea in the afternoon, never with milk")
	if got := search(Find{Query: "green tea afternoon", K: 3}); len(got) == 0 || got[0].id != tea {
		t.Fatalf("a memory added in compact mode was not found: %v", got)
	}
	if err := a.mem.Update(ctx, tea, NodeEdit{Body: "rooibos infusion before bed"}, "changed", "user"); err != nil {
		t.Fatal(err)
	}
	if got := search(Find{Query: "rooibos infusion before bed", K: 3}); len(got) == 0 || got[0].id != tea {
		t.Fatalf("a memory changed in compact mode was not found by its new text: %v", got)
	}
	if id, sim := a.mem.nearest(wordVec("preference: Tea\nrooibos infusion before bed"), 0); id != tea || sim < 0.99 {
		t.Errorf("nearest gave #%d at %.3f, want #%d at 1: the similarity must be exact", id, sim, tea)
	}

	// a database made before the bits were kept gets them at the next start
	if _, err := a.db.Exec(`UPDATE nodes SET ebits=NULL`); err != nil {
		t.Fatal(err)
	}
	a.mem.load()
	var missing int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE embedding IS NOT NULL AND ebits IS NULL`).Scan(&missing)
	if missing != 0 || len(a.mem.idx.ids) == 0 {
		t.Fatalf("after a start %d vectors have no bits, and the index holds %d", missing, len(a.mem.idx.ids))
	}
	if got := search(Find{Query: "rooibos infusion before bed", K: 3}); len(got) == 0 || got[0].id != tea {
		t.Fatalf("after a restart the memory was not found: %v", got)
	}
	if s, d := a.mem.vecState(); s != "ok" || !strings.HasPrefix(d, "compact: ") {
		t.Errorf("health says %q %q", s, d)
	}
}

// With many memories the bits still bring the right one to the top, and the score it gets is the exact one.
func TestCompactSearchOverManyVectors(t *testing.T) {
	a := newTestApp(t, nil)
	r := rand.New(rand.NewSource(2))
	const dim, total = 64, 4000
	tx, err := a.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	vecs := make([][]float32, total)
	for i := range vecs {
		vecs[i] = randVec(r, dim)
		tx.Exec(`INSERT INTO nodes(kind,title,embedding,ebits,created_at,updated_at) VALUES('fact',?,?,?,?,?)`,
			"n", vecToBlob(vecs[i]), bitsToBlob(vecBits(vecs[i])), now(), now())
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	compact(a)
	for _, i := range []int{0, 17, 1999, 3999} {
		q := nearVec(r, vecs[i], 0.3)
		top := a.mem.topVec(q, 3, 0, false)
		if len(top) != 3 || top[0].id != int64(i+1) {
			t.Fatalf("query made from vector %d: got %v", i+1, top)
		}
		if want := dot(q, vecs[i]); math.Abs(top[0].sim-want) > 1e-6 {
			t.Errorf("similarity %v, the exact one is %v", top[0].sim, want)
		}
	}
}

func TestQueryGraphReadsOnlyMemory(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	var ids []int64
	for _, title := range []string{"Ana", "Wish And Cook", "Aveiro", "Loose end"} {
		id, _, err := a.mem.Add(ctx, "fact", title, "about "+title, "", 0, "user")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	a.mem.Link(ids[0], ids[1], "works_at", "user")
	a.mem.Link(ids[1], ids[2], "located_in", "user")
	a.setSetting("secret", "do-not-show")

	out, err := a.mem.Query(ctx, `SELECT n.title, COUNT(*) AS links FROM nodes n JOIN edges e ON e.src = n.id OR e.dst = n.id GROUP BY n.id ORDER BY links DESC, n.id LIMIT 1;`)
	if err != nil || !strings.Contains(out, "Wish And Cook | 2") {
		t.Fatalf("most connected: %q, %v", out, err)
	}
	// the examples the agent and mind-wire are given must run
	out, err = a.mem.Query(ctx, `WITH RECURSIVE walk(id, path, hops) AS (SELECT 1, '#1', 0 UNION SELECT CASE WHEN e.src = w.id THEN e.dst ELSE e.src END, w.path || ' -[' || e.rel || ']- #' || CASE WHEN e.src = w.id THEN e.dst ELSE e.src END, w.hops + 1 FROM walk w JOIN edges e ON e.src = w.id OR e.dst = w.id WHERE w.hops < 6) SELECT path, hops FROM walk WHERE id = 3 ORDER BY hops LIMIT 1`)
	if err != nil || !strings.Contains(out, "#1 -[works_at]- #2 -[located_in]- #3 | 2") {
		t.Fatalf("shortest path: %q, %v", out, err)
	}
	out, err = a.mem.Query(ctx, `SELECT id, kind, title FROM nodes n WHERE status = 'active' AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.src = n.id OR e.dst = n.id) LIMIT 30`)
	if err != nil || !strings.Contains(out, "Loose end") || strings.Contains(out, "Aveiro") {
		t.Fatalf("no connections: %q, %v", out, err)
	}
	if out, err = a.mem.Query(ctx, `SELECT e.rel, n.id, n.title FROM edges e JOIN nodes n ON n.id = CASE WHEN e.src = 2 THEN e.dst ELSE e.src END WHERE e.src = 2 OR e.dst = 2 LIMIT 20`); err != nil || !strings.Contains(out, "works_at | 1 | Ana") {
		t.Fatalf("neighbours: %q, %v", out, err)
	}
	if out, err = a.mem.Query(ctx, `SELECT title, embedding FROM nodes WHERE title = 'it''s; fine' OR id = 1`); err != nil || !strings.Contains(out, "(binary, 256 bytes)") {
		t.Fatalf("a vector must come back as a note, not as bytes; a ';' inside a text is not a second statement: %q, %v", out, err)
	}
	if out, err = a.mem.Query(ctx, `SELECT id FROM nodes WHERE id < 0`); err != nil || out != "no rows" {
		t.Fatalf("empty result: %q, %v", out, err)
	}
	for _, q := range []string{
		``,
		`SELECT value FROM settings`,
		`SELECT value FROM "settings"`,
		`SELECT * FROM nodes UNION SELECT key, value FROM [Settings]`,
		`SELECT content FROM messages`,
		`SELECT name FROM sqlite_master`,
		`SELECT * FROM pragma_table_info('settings')`,
		`UPDATE nodes SET title = 'x'`,
		`DELETE FROM edges`,
		`SELECT 1; DELETE FROM edges`,
		`ATTACH DATABASE 'other.db' AS o`,
		`PRAGMA query_only = 0`,
		`WITH x AS (SELECT 1) DELETE FROM edges`,
		`WITH x AS (SELECT 1) INSERT INTO nodes(kind, title) VALUES('fact', 'x')`,
	} {
		if out, err := a.mem.Query(ctx, q); err == nil {
			t.Errorf("%q should be refused, but gave %q", q, out)
		}
	}
	var nodes, edges int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes`).Scan(&nodes)
	a.db.QueryRow(`SELECT COUNT(*) FROM edges`).Scan(&edges)
	if nodes != 4 || edges != 2 {
		t.Fatalf("a refused query changed memory: %d nodes, %d connections", nodes, edges)
	}
}

// A database from a version that queried the graph in Cypher has that skill rewritten for SQL, once.
func TestGraphSkillIsRewrittenForSQL(t *testing.T) {
	a := newTestApp(t, nil)
	ctx := context.Background()
	id, _, err := a.mem.Add(ctx, "skill", "Query the memory graph with Cypher", "curl $MW_URL/api/graph/query with MATCH (a:Memory) RETURN a", "", 0, "system")
	if err != nil {
		t.Fatal(err)
	}
	a.setSetting("skill_graph", "1")
	a.graphSkill()
	a.graphSkill()
	n, _ := a.mem.Get(id)
	if n.Title != graphSkillTitle || strings.Contains(n.Body, "MATCH") || !strings.Contains(n.Body, "SELECT") {
		t.Errorf("the skill was not rewritten: %q\n%s", n.Title, n.Body)
	}
	var skills int
	a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE kind='skill'`).Scan(&skills)
	if skills != 1 || n.Version != 2 {
		t.Errorf("%d skills at version %d, want the one skill changed once", skills, n.Version)
	}
}

// BenchmarkBitScan measures one search over the bits of a million vectors of 1,024 numbers.
func BenchmarkBitScan(b *testing.B) {
	r := rand.New(rand.NewSource(3))
	const words, total = 16, 1000000
	x := bitIndex{w: words, ids: make([]int64, total), bits: make([]uint64, total*words), kinds: make([]uint16, total), dead: make([]bool, total)}
	x.kindCode("fact")
	for i := range x.ids {
		x.ids[i] = int64(i + 1)
	}
	for i := range x.bits {
		x.bits[i] = r.Uint64()
	}
	q := x.bits[:words]
	b.ResetTimer()
	for b.Loop() {
		if got := x.nearest(q, 320, anyKind, false, 0); len(got) != 320 {
			b.Fatal(len(got))
		}
	}
}

// A memory whose text changed while the embedding server was down must not keep the vector of its old text:
// it goes without one (found by its words) until backfill makes the new one.
func TestChangedTextDropsTheOldVector(t *testing.T) {
	for _, mode := range []string{"exact", "compact"} {
		a := newTestApp(t, nil)
		ctx := context.Background()
		if mode == "compact" {
			compact(a)
		}
		id, _, err := a.mem.Add(ctx, "fact", "Pet", "a grey cat called Misty", "", 0, "user")
		if err != nil {
			t.Fatal(err)
		}
		hasVec := func() bool {
			var n int
			a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE id=? AND embedding IS NOT NULL AND ebits IS NOT NULL`, id).Scan(&n)
			_, inIdx := a.mem.idx.pos(id)
			return n == 1 && inIdx && a.mem.vecOf(id) != nil
		}
		if !hasVec() {
			t.Fatalf("%s: a new memory has no vector", mode)
		}
		a.setup()
		url := a.setupCache.Providers[0].BaseURL
		a.setupCache.Providers[0].BaseURL = "http://127.0.0.1:1" // nothing answers here
		if err := a.mem.Update(ctx, id, NodeEdit{Body: "a brown dog called Rex"}, "changed", "user"); err != nil {
			t.Fatal(err)
		}
		a.setupCache.Providers[0].BaseURL = url
		var blobs int
		a.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE id=? AND (embedding IS NOT NULL OR ebits IS NOT NULL)`, id).Scan(&blobs)
		if _, inIdx := a.mem.idx.pos(id); blobs != 0 || inIdx || a.mem.vecOf(id) != nil {
			t.Fatalf("%s: the vector of the old text was kept", mode)
		}
		if got, _ := a.mem.Search(ctx, Find{Query: "brown dog Rex", K: 3, KeywordOnly: true}); len(got) != 1 || got[0].ID != id {
			t.Fatalf("%s: without a vector the memory must still be found by its words: %v", mode, got)
		}
		a.backfill()
		if !hasVec() {
			t.Fatalf("%s: backfill did not make the new vector", mode)
		}
		if got, _ := a.mem.Search(ctx, Find{Query: "a brown dog called Rex", K: 3}); len(got) == 0 || got[0].ID != id || got[0].Score < 50 {
			t.Fatalf("%s: after backfill the memory is not found by its new text: %v", mode, got)
		}
	}
}
