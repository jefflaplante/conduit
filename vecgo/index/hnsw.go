package index

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"

	"github.com/jefflaplante/vecgo/internal/mathutil"
	"github.com/jefflaplante/vecgo/storage"
)

// ErrDimensions is returned for a vector whose length is not that of the
// vectors already in the index.
var ErrDimensions = errors.New("vector dimension mismatch")

// HNSWConfig configures the HNSW index.
type HNSWConfig struct {
	M              int     // Max connections per node (default 16)
	EfConstruction int     // Construction search depth (default 200)
	EfSearch       int     // Query search depth (default 50)
	LevelMult      float64 // Level multiplier (default 1/ln(M))
}

func (c *HNSWConfig) withDefaults() HNSWConfig {
	cfg := *c
	if cfg.M <= 0 {
		cfg.M = 16
	}
	cfg.M = max(cfg.M, 2)
	if cfg.EfConstruction == 0 {
		cfg.EfConstruction = 200
	}
	if cfg.EfSearch == 0 {
		cfg.EfSearch = 50
	}
	if cfg.LevelMult == 0 {
		cfg.LevelMult = 1.0 / math.Log(float64(cfg.M))
	}
	return cfg
}

// hnswNode is a node of the graph. A removed node leaves an empty slot
// (no neighbor lists) that nothing links to and a later node takes.
type hnswNode struct {
	id        string
	vector    []float32 // of length 1, so a dot product is the similarity
	metadata  map[string]string
	neighbors [][]uint32 // neighbors[level] = slots of the neighbors
}

func (n *hnswNode) live() bool { return n.neighbors != nil }

// HNSW is a Hierarchical Navigable Small World graph index over the cosine
// distance.
type HNSW struct {
	nodes      []hnswNode
	free       []uint32 // empty slots
	idToIndex  map[string]uint32
	entryPoint int32 // -1 if empty
	maxLevel   int
	dims       int // length of the vectors, when there are any
	cfg        HNSWConfig
	mu         sync.RWMutex
}

// NewHNSW creates a new HNSW index.
func NewHNSW(cfg HNSWConfig) *HNSW {
	return &HNSW{idToIndex: make(map[string]uint32), entryPoint: -1, cfg: cfg.withDefaults()}
}

// Add inserts vectors into the index. One whose ID is there already
// replaces it. With a vector of the wrong length nothing is added.
func (h *HNSW) Add(vectors []storage.Vector) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.add(vectors)
}

func (h *HNSW) add(vectors []storage.Vector) error {
	if len(vectors) == 0 {
		return nil
	}
	dims := h.dims
	if h.entryPoint < 0 {
		dims = len(vectors[0].Embedding)
	}
	var known []string
	for _, v := range vectors {
		if len(v.Embedding) != dims {
			return fmt.Errorf("%w: %d numbers, not %d", ErrDimensions, len(v.Embedding), dims)
		}
		if _, ok := h.idToIndex[v.ID]; ok {
			known = append(known, v.ID)
		}
	}
	h.remove(known)
	h.dims = dims
	for _, v := range vectors {
		if _, ok := h.idToIndex[v.ID]; ok {
			h.remove([]string{v.ID}) // twice in one call: the last one stays
		}
		h.addOne(v)
	}
	return nil
}

func (h *HNSW) addOne(v storage.Vector) {
	level := h.randomLevel()
	n := hnswNode{
		id:        v.ID,
		vector:    mathutil.Unit(v.Embedding),
		metadata:  v.Metadata,
		neighbors: make([][]uint32, level+1),
	}

	var idx uint32
	if last := len(h.free) - 1; last >= 0 {
		idx = h.free[last]
		h.free = h.free[:last]
		h.nodes[idx] = n
	} else {
		idx = uint32(len(h.nodes))
		h.nodes = append(h.nodes, n)
	}
	h.idToIndex[v.ID] = idx

	if h.entryPoint < 0 {
		h.entryPoint = int32(idx)
		h.maxLevel = level
		return
	}

	// Descend from the top to the node's own level.
	curr := uint32(h.entryPoint)
	for l := h.maxLevel; l > level; l-- {
		curr = h.searchLayerOne(n.vector, curr, l)
	}

	// Connect it at each level from there down to 0.
	for l := min(level, h.maxLevel); l >= 0; l-- {
		near := h.searchLayer(n.vector, curr, h.cfg.EfConstruction, l)
		h.connect(idx, near, l)
		curr = near[0].idx
	}

	if level > h.maxLevel {
		h.maxLevel = level
		h.entryPoint = int32(idx)
	}
}

func (h *HNSW) randomLevel() int {
	return int(-math.Log(1-rand.Float64()) * h.cfg.LevelMult) // 1-r is never 0
}

func (h *HNSW) distance(query []float32, idx uint32) float32 {
	return 1 - mathutil.DotProduct(query, h.nodes[idx].vector)
}

// linkedAt returns idx's neighbors at level, none above its own levels.
func (h *HNSW) linkedAt(idx uint32, level int) []uint32 {
	if level >= len(h.nodes[idx].neighbors) {
		return nil
	}
	return h.nodes[idx].neighbors[level]
}

func (h *HNSW) maxLinks(level int) int {
	if level == 0 {
		return h.cfg.M * 2
	}
	return h.cfg.M
}

func (h *HNSW) searchLayerOne(query []float32, entry uint32, level int) uint32 {
	curr := entry
	currDist := h.distance(query, curr)
	for changed := true; changed; {
		changed = false
		for _, neighbor := range h.linkedAt(curr, level) {
			if dist := h.distance(query, neighbor); dist < currDist {
				curr, currDist, changed = neighbor, dist, true
			}
		}
	}
	return curr
}

// searchLayer returns up to ef nodes near query, nearest first.
func (h *HNSW) searchLayer(query []float32, entry uint32, ef, level int) []distItem {
	visited := make([]bool, len(h.nodes))
	candidates := &distHeap{}         // nearest on top
	results := &distHeap{worst: true} // farthest on top

	start := distItem{idx: entry, dist: h.distance(query, entry)}
	candidates.push(start)
	results.push(start)
	visited[entry] = true

	for len(candidates.items) > 0 {
		curr := candidates.pop()
		if len(results.items) >= ef && curr.dist > results.items[0].dist {
			break
		}
		for _, neighbor := range h.linkedAt(curr.idx, level) {
			if visited[neighbor] {
				continue
			}
			visited[neighbor] = true
			item := distItem{idx: neighbor, dist: h.distance(query, neighbor)}
			if len(results.items) < ef || item.dist < results.items[0].dist {
				candidates.push(item)
				results.push(item)
				if len(results.items) > ef {
					results.pop()
				}
			}
		}
	}

	sortByDistance(results.items)
	return results.items
}

// connect links idx to the best of near (nearest first), both ways.
func (h *HNSW) connect(idx uint32, near []distItem, level int) {
	m := h.maxLinks(level)
	for _, s := range h.choose(near, h.cfg.M) {
		h.nodes[idx].neighbors[level] = append(h.nodes[idx].neighbors[level], s.idx)
		back := append(h.nodes[s.idx].neighbors[level], idx)
		if len(back) > m {
			back = h.chooseFor(s.idx, back, m)
		}
		h.nodes[s.idx].neighbors[level] = back
	}
}

// choose picks up to m of near (nearest first) to link to. One that is
// nearer to a node already picked than to the new node is passed over: it
// can be reached through that one, and the link is better spent on another
// direction. Without this, groups of similar texts end up cut off from each
// other. Links left over go to the nearest passed over.
func (h *HNSW) choose(near []distItem, m int) []distItem {
	if len(near) <= m {
		return near
	}
	picked := make([]distItem, 0, m)
	var passed []distItem
	for _, c := range near {
		if len(picked) == m {
			return picked
		}
		apart := true
		for _, p := range picked {
			if h.distance(h.nodes[c.idx].vector, p.idx) < c.dist {
				apart = false
				break
			}
		}
		if apart {
			picked = append(picked, c)
		} else {
			passed = append(passed, c)
		}
	}
	return append(picked, passed[:min(m-len(picked), len(passed))]...)
}

// chooseFor is choose among slots, for the node at idx.
func (h *HNSW) chooseFor(idx uint32, slots []uint32, m int) []uint32 {
	items := make([]distItem, len(slots))
	for i, s := range slots {
		items[i] = distItem{idx: s, dist: h.distance(h.nodes[idx].vector, s)}
	}
	sortByDistance(items)
	items = h.choose(items, m)
	out := make([]uint32, len(items), m+1)
	for i, it := range items {
		out[i] = it.idx
	}
	return out
}

// Search returns the k nearest neighbors to the query, nearest first.
func (h *HNSW) Search(query []float32, k int) ([]SearchResult, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	if h.entryPoint < 0 || k <= 0 {
		return nil, nil
	}
	if len(query) != h.dims {
		return nil, fmt.Errorf("%w: %d numbers, not %d", ErrDimensions, len(query), h.dims)
	}
	query = mathutil.Unit(query)

	curr := uint32(h.entryPoint)
	for l := h.maxLevel; l > 0; l-- {
		curr = h.searchLayerOne(query, curr, l)
	}
	near := h.searchLayer(query, curr, max(h.cfg.EfSearch, k), 0)

	results := make([]SearchResult, min(k, len(near)))
	for i := range results {
		n := &h.nodes[near[i].idx]
		results[i] = SearchResult{ID: n.id, Distance: near[i].dist, Metadata: n.metadata}
	}
	return results, nil
}

// Remove removes vectors by ID.
func (h *HNSW) Remove(ids []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remove(ids)
	return nil
}

// remove takes nodes out of the graph. A node that linked to one of them is
// linked to what that one led to instead, so no part is cut off.
func (h *HNSW) remove(ids []string) {
	gone := make(map[uint32]bool, len(ids))
	for _, id := range ids {
		if idx, ok := h.idToIndex[id]; ok {
			gone[idx] = true
			delete(h.idToIndex, id)
		}
	}
	if len(gone) == 0 {
		return
	}
	for i := range h.nodes {
		idx := uint32(i)
		if gone[idx] {
			continue
		}
		for level, links := range h.nodes[i].neighbors {
			for _, l := range links {
				if gone[l] {
					h.nodes[i].neighbors[level] = h.relink(idx, level, gone)
					break
				}
			}
		}
	}
	for idx := range gone {
		h.nodes[idx] = hnswNode{}
		h.free = append(h.free, idx)
	}
	if h.entryPoint >= 0 && gone[uint32(h.entryPoint)] {
		h.findEntryPoint()
	}
}

// relink returns the links of idx at level with every gone node replaced by
// the nodes behind it.
func (h *HNSW) relink(idx uint32, level int, gone map[uint32]bool) []uint32 {
	seen := map[uint32]bool{idx: true}
	var keep []uint32
	todo := append([]uint32(nil), h.nodes[idx].neighbors[level]...)
	for len(todo) > 0 {
		n := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[n] {
			continue
		}
		seen[n] = true
		if gone[n] {
			todo = append(todo, h.linkedAt(n, level)...)
		} else {
			keep = append(keep, n)
		}
	}
	return h.chooseFor(idx, keep, h.maxLinks(level))
}

// findEntryPoint makes a node of the highest level the entry point.
func (h *HNSW) findEntryPoint() {
	h.entryPoint, h.maxLevel = -1, 0
	for i := range h.nodes {
		if n := &h.nodes[i]; n.live() && (h.entryPoint < 0 || len(n.neighbors)-1 > h.maxLevel) {
			h.entryPoint, h.maxLevel = int32(i), len(n.neighbors)-1
		}
	}
}

// Len returns the number of vectors in the index.
func (h *HNSW) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.idToIndex)
}

// distItem is a node and its distance from what is looked for.
type distItem struct {
	idx  uint32
	dist float32
}

func sortByDistance(items []distItem) {
	sort.Slice(items, func(i, j int) bool { return items[i].dist < items[j].dist })
}

// distHeap keeps the nearest item on top, or the farthest one if worst is
// set.
type distHeap struct {
	items []distItem
	worst bool
}

func (h *distHeap) above(i, j int) bool {
	if h.worst {
		i, j = j, i
	}
	return h.items[i].dist < h.items[j].dist
}

func (h *distHeap) push(item distItem) {
	h.items = append(h.items, item)
	for i := len(h.items) - 1; i > 0; {
		parent := (i - 1) / 2
		if !h.above(i, parent) {
			return
		}
		h.items[i], h.items[parent] = h.items[parent], h.items[i]
		i = parent
	}
}

func (h *distHeap) pop() distItem {
	top, last := h.items[0], len(h.items)-1
	h.items[0] = h.items[last]
	h.items = h.items[:last]
	for i := 0; ; {
		best := i
		for _, child := range []int{2*i + 1, 2*i + 2} {
			if child < last && h.above(child, best) {
				best = child
			}
		}
		if best == i {
			return top
		}
		h.items[i], h.items[best] = h.items[best], h.items[i]
		i = best
	}
}
