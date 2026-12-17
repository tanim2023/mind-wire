package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Vector search without a vector database. SQLite holds every vector in full (nodes.embedding). Search works
// in one of two ways, chosen at start from the number of memories:
//
//   - exact (fewer than exact_search_max memories): the full vectors are held in RAM, about 4 KB each at 1,024
//     numbers, and the query is compared with every one.
//   - compact (more than that): RAM holds one bit per number of each vector (the sign), 128 bytes at 1,024
//     numbers, so a million memories take about 128 MB. The query is compared with every row of bits, which
//     costs a few machine instructions per row; the closest few hundred are then read in full from SQLite and
//     compared exactly. The scores the agent sees are therefore always exact; what the bits can cost is a
//     memory that would have been among the best but was not among the candidates.
//
// The bits are kept in SQLite too (nodes.ebits), so a start reads 128 bytes per memory instead of 4 KB.

// vecBits is a vector as one bit per number: set where the number is above zero.
func vecBits(v []float32) []uint64 {
	b := make([]uint64, (len(v)+63)/64)
	for i, x := range v {
		if x > 0 {
			b[i/64] |= 1 << (i % 64)
		}
	}
	return b
}

func bitsToBlob(b []uint64) []byte {
	out := make([]byte, 8*len(b))
	for i, x := range b {
		binary.LittleEndian.PutUint64(out[i*8:], x)
	}
	return out
}

func blobToBits(b []byte) []uint64 {
	out := make([]uint64, len(b)/8)
	for i := range out {
		out[i] = binary.LittleEndian.Uint64(b[i*8:])
	}
	return out
}

// bitIndex holds the bits of every stored vector in one block, with what a search filters on beside them, so a
// search reads RAM from one end to the other and looks nothing up. Memory.mu guards it.
type bitIndex struct {
	w     int      // 64-bit words per vector; 0 until the first vector arrives
	ids   []int64  // ascending
	bits  []uint64 // w words for each id
	kinds []uint16 // each node's kind, as a position in names
	dead  []bool   // superseded nodes and closed threads
	names []string
	code  map[string]uint16
}

func (x *bitIndex) pos(id int64) (int, bool) {
	i := sort.Search(len(x.ids), func(i int) bool { return x.ids[i] >= id })
	return i, i < len(x.ids) && x.ids[i] == id
}

func (x *bitIndex) kindCode(kind string) uint16 {
	if c, ok := x.code[kind]; ok {
		return c
	}
	if x.code == nil {
		x.code = map[string]uint16{}
	}
	if len(x.names) >= 1<<16-1 {
		return 0 // more kinds than can be told apart: never the case in practice
	}
	c := uint16(len(x.names))
	x.names = append(x.names, kind)
	x.code[kind] = c
	return c
}

// set stores or replaces a node's bits. Bits of another size than the index holds (a vector made by another
// model) are left out: that node is then found by keywords only, as one without a vector is.
func (x *bitIndex) set(id int64, kind string, dead bool, words []uint64) {
	if len(words) == 0 || len(words) > 1000 {
		return
	}
	if x.w == 0 {
		x.w = len(words)
	}
	i, found := x.pos(id)
	if len(words) != x.w {
		if found {
			x.removeAt(i)
		}
		return
	}
	c := x.kindCode(kind)
	if found {
		copy(x.bits[i*x.w:], words)
		x.kinds[i], x.dead[i] = c, dead
		return
	}
	x.ids = slices.Insert(x.ids, i, id)
	x.bits = slices.Insert(x.bits, i*x.w, words...)
	x.kinds = slices.Insert(x.kinds, i, c)
	x.dead = slices.Insert(x.dead, i, dead)
}

func (x *bitIndex) removeAt(i int) {
	x.ids = slices.Delete(x.ids, i, i+1)
	x.bits = slices.Delete(x.bits, i*x.w, (i+1)*x.w)
	x.kinds = slices.Delete(x.kinds, i, i+1)
	x.dead = slices.Delete(x.dead, i, i+1)
}

// meta records a node's new kind or status.
func (x *bitIndex) meta(id int64, kind string, dead bool) {
	if i, found := x.pos(id); found {
		x.kinds[i], x.dead[i] = x.kindCode(kind), dead
	}
}

// nearest returns the ids of the n vectors with the fewest bits different from q, among the nodes whose kind
// passes. Every row is compared, on all processor cores when there are many rows. The distances are counted
// per value (there are only as many values as a vector has numbers), which gives the best n without sorting.
func (x *bitIndex) nearest(q []uint64, n int, pass func(kind string) bool, withDead bool, exclude int64) []int64 {
	total := len(x.ids)
	if total == 0 || n <= 0 || len(q) != x.w {
		return nil
	}
	ok := make([]bool, len(x.names))
	for c, k := range x.names {
		ok[c] = pass(k)
	}
	const out = ^uint16(0) // a row that is not part of this search
	w, maxD := x.w, x.w*64
	dist := make([]uint16, total)
	workers := min(runtime.GOMAXPROCS(0), total/20000+1)
	counts := make([][]int32, workers)
	var wg sync.WaitGroup
	for k := range workers {
		lo, hi := total*k/workers, total*(k+1)/workers
		count := make([]int32, maxD+1)
		counts[k] = count
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				if !ok[x.kinds[i]] || (x.dead[i] && !withDead) || x.ids[i] == exclude {
					dist[i] = out
					continue
				}
				d := 0
				for j, b := range x.bits[i*w : i*w+w] {
					d += bits.OnesCount64(b ^ q[j])
				}
				dist[i] = uint16(d)
				count[d]++
			}
		}()
	}
	wg.Wait()
	// cut is the distance of the last row that still belongs to the best n
	cut, have := 0, 0
	for cut = 0; cut <= maxD; cut++ {
		for _, c := range counts {
			have += int(c[cut])
		}
		if have >= n {
			break
		}
	}
	best := make([]int64, 0, min(have, n))
	for i, d := range dist {
		if int(d) < cut {
			best = append(best, x.ids[i])
		}
	}
	for i, d := range dist {
		if int(d) == cut && len(best) < n {
			best = append(best, x.ids[i])
		}
	}
	return best
}

// candidates is how many vectors the bits pick to be compared in full when the n best are wanted.
func candidates(n int) int { return max(8*n, 200) }

// near gives the nodes closest to vec among those whose kind passes, best first, each with its exact
// similarity. In exact mode that is every node with a vector. In compact mode it is the candidates the bits
// picked for the n best, so it can be more than n and the caller cuts it.
func (m *Memory) near(vec []float32, n int, pass func(kind string) bool, withDead bool, exclude int64) []scored {
	var all []scored
	if m.vecsHeld.Load() {
		m.mu.RLock()
		for id, v := range m.vecs {
			if id != exclude && (withDead || !m.dead[id]) && pass(m.kind[id]) {
				all = append(all, scored{id, dot(vec, v)})
			}
		}
		m.mu.RUnlock()
	} else {
		m.mu.RLock()
		ids := m.idx.nearest(vecBits(vec), candidates(n), pass, withDead, exclude)
		m.mu.RUnlock()
		all = m.sims(vec, ids)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].sim != all[j].sim {
			return all[i].sim > all[j].sim
		}
		return all[i].id < all[j].id
	})
	return all
}

// sims compares vec with the stored vectors of the given nodes: from RAM in exact mode, read from SQLite in
// compact mode. A node without a vector of the same size is left out.
func (m *Memory) sims(vec []float32, ids []int64) []scored {
	out := make([]scored, 0, len(ids))
	if m.vecsHeld.Load() {
		m.mu.RLock()
		defer m.mu.RUnlock()
		for _, id := range ids {
			if v := m.vecs[id]; len(v) == len(vec) {
				out = append(out, scored{id, dot(vec, v)})
			}
		}
		return out
	}
	for len(ids) > 0 {
		part := ids[:min(len(ids), 500)]
		ids = ids[len(part):]
		in := make([]string, len(part))
		for i, id := range part {
			in[i] = fmt.Sprint(id)
		}
		rows, err := m.app.db.Query(`SELECT id, embedding FROM nodes WHERE id IN (` + strings.Join(in, ",") + `)`)
		if err != nil {
			continue
		}
		for rows.Next() {
			var id int64
			var b []byte
			if rows.Scan(&id, &b) == nil && len(b) == 4*len(vec) {
				out = append(out, scored{id, dot(vec, blobToVec(b))})
			}
		}
		rows.Close()
	}
	return out
}

// saveVec stores a node's new vector, with its bits, and makes search use it.
func (m *Memory) saveVec(id int64, vec []float32) {
	m.app.db.Exec(`UPDATE nodes SET embedding=?, ebits=? WHERE id=?`, vecToBlob(vec), bitsToBlob(vecBits(vec)), id)
	m.setVec(id, vec)
}

// dropVec removes a node's vector, when it no longer fits the node's text and a new one could not be made.
func (m *Memory) dropVec(id int64) {
	m.app.db.Exec(`UPDATE nodes SET embedding=NULL, ebits=NULL WHERE id=?`, id)
	m.mu.Lock()
	delete(m.vecs, id)
	if i, found := m.idx.pos(id); found {
		m.idx.removeAt(i)
	}
	m.mu.Unlock()
}

// setVec makes search use a node's new vector (already saved in SQLite).
func (m *Memory) setVec(id int64, vec []float32) {
	if vec == nil {
		return
	}
	m.mu.Lock()
	if m.vecsHeld.Load() {
		m.vecs[id] = vec
	}
	m.idx.set(id, m.kind[id], m.dead[id], vecBits(vec))
	m.mu.Unlock()
}

// fillBits gives every stored vector its bits: once for a database made before they were kept, and afterwards
// for any vector that was written without them.
func (m *Memory) fillBits() {
	var last int64
	for {
		rows, err := m.app.db.Query(`SELECT id, embedding FROM nodes WHERE embedding IS NOT NULL AND ebits IS NULL AND id > ? ORDER BY id LIMIT 500`, last)
		if err != nil {
			return
		}
		type item struct {
			id   int64
			bits []byte
		}
		var part []item
		for rows.Next() {
			var id int64
			var b []byte
			if rows.Scan(&id, &b) == nil {
				part = append(part, item{id, bitsToBlob(vecBits(blobToVec(b)))})
				last = id
			}
		}
		rows.Close()
		if len(part) == 0 {
			return
		}
		tx, err := m.app.db.Begin()
		if err != nil {
			return
		}
		for _, it := range part {
			tx.Exec(`UPDATE nodes SET ebits=? WHERE id=?`, it.bits, it.id)
		}
		tx.Commit()
	}
}

// vecState describes vector search for the health page.
func (m *Memory) vecState() (state, detail string) {
	m.mu.RLock()
	n, dim, held := len(m.idx.ids), m.idx.w*64, m.vecsHeld.Load()
	if held {
		n = len(m.vecs)
		for _, v := range m.vecs {
			dim = len(v)
			break
		}
	}
	m.mu.RUnlock()
	if n == 0 {
		return "ok", "no vectors yet"
	}
	if held {
		return "ok", fmt.Sprintf("exact: %d vectors of %d numbers held in RAM (about %s)", n, dim, sizeText(int64(n)*int64(dim)*4))
	}
	return "ok", fmt.Sprintf("compact: %d vectors held in RAM as %d bits each (about %s); the closest are then compared in full from the database", n, dim, sizeText(int64(n)*int64(dim)/8))
}

// removeOldGraphIndex deletes what the LadybugDB graph index of earlier versions left in the data folder. It
// was a copy of what SQLite holds, so nothing is lost with it.
func removeOldGraphIndex(dataDir string) {
	base := filepath.Join(dataDir, "graph.lbug")
	for _, p := range []string{base, base + ".wal", base + ".shadow", base + ".tmp", base + ".open", filepath.Join(dataDir, "graph-ext")} {
		if _, err := os.Stat(p); err == nil {
			if err := os.RemoveAll(p); err == nil {
				log.Printf("removed %s: the graph index of an earlier version, which memory search no longer uses", p)
			}
		}
	}
}
