package sql

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"container/heap"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// This file implements an HNSW index (hierarchical navigable small world, Malkov
// and Yashunin 2018) for approximate nearest neighbour search.
//
// Every vector is a node in a graph and is linked to nodes close to it. A search
// starts at a fixed entry point and keeps moving to whichever neighbour is
// closest to the query. To cover long distances quickly there are several
// layers: all nodes are in layer 0, about one in M also in layer 1, one in M² in
// layer 2, and so on. The search descends from the sparse top layer to the full
// bottom one.
//
// The graph lives in the same key space as the tables, one key per node and one
// per node and layer for the links. A search reads the few hundred nodes it
// visits and nothing else, so nothing has to be loaded or rebuilt on open, and
// the graph takes part in transactions, snapshots and crash recovery for free.

const (
	metricEuclidean    = "euclidean"
	metricCosine       = "cosine"
	metricInnerProduct = "inner_product"

	defaultM              = 16
	defaultEfConstruction = 100
	defaultEfSearch       = 64

	maxLayer = 32

	// descentWidth is how many nodes a search takes along on its way down. The
	// paper takes one. If that one is in a local minimum, the search starts in the
	// wrong region of the bottom layer and may not get out, even with a large
	// ef_search: 2 of the 100 queries of the small SIFT set found not a single true
	// neighbour. The upper layers are small, so that more nodes cost little.
	descentWidth = 16
)

// Key kinds below the index prefix.
const (
	graphMetaKey  = 'm'
	graphNodeKey  = 'n'
	graphLinksKey = 'l'
	graphRowKey   = 'r' // primary key to node id
)

func (idx *Index) setHNSWOptions(options map[string]int) error {
	idx.M, idx.EfConstruction = defaultM, defaultEfConstruction
	for name, value := range options {
		switch name {
		case "m":
			if value < 2 || value > 100 {
				return fmt.Errorf("sql: m must be between 2 and 100")
			}
			idx.M = value
		case "ef_construction":
			if value < 4 || value > 10000 {
				return fmt.Errorf("sql: ef_construction must be between 4 and 10000")
			}
			idx.EfConstruction = value
		default:
			return fmt.Errorf("sql: unknown hnsw option %q, expected m or ef_construction", name)
		}
	}
	return nil
}

type graphMeta struct {
	entry   uint64 // id of the node where searches start, 0 if there is none
	layer   uint64 // the entry's top layer
	last    uint64 // the highest id given out
	live    uint64
	deleted uint64
	nulls   uint64 // rows without a vector, which are not in the graph
}

type graphNode struct {
	id      uint64
	parent  uint64 // see attach; 0 for the first node
	layer   int
	deleted bool
	pk      []byte
	vec     []float32
}

type linkKey struct {
	id    uint64
	layer int
}

// graph is an HNSW index opened inside a transaction. It caches what it reads
// and buffers what it writes until flush.
type graph struct {
	tx     *db.Tx
	idx    *Index
	prefix []byte
	dist   func(a, b []float32) float32

	meta       graphMeta
	nodes      map[uint64]*graphNode
	links      map[linkKey][]uint64
	dirtyMeta  bool
	dirtyNodes map[uint64]bool
	dirtyLinks map[linkKey]bool
}

func openGraph(tx *db.Tx, table *Table, idx *Index) (*graph, error) {
	g := &graph{
		tx:         tx,
		idx:        idx,
		prefix:     indexKeyPrefix(table.Name, idx.ID),
		nodes:      make(map[uint64]*graphNode),
		links:      make(map[linkKey][]uint64),
		dirtyNodes: make(map[uint64]bool),
		dirtyLinks: make(map[linkKey]bool),
	}
	g.dist = negativeDot
	if idx.Metric == metricEuclidean {
		g.dist = squaredDistance
	}
	data, err := tx.Get(g.key(graphMetaKey))
	if errors.Is(err, db.ErrNotFound) {
		return g, nil
	}
	if err != nil {
		return nil, err
	}
	fields := []*uint64{&g.meta.entry, &g.meta.layer, &g.meta.last, &g.meta.live, &g.meta.deleted, &g.meta.nulls}
	if len(data) != 8*len(fields) {
		return nil, g.corrupt("meta record of %d bytes", len(data))
	}
	for i, field := range fields {
		*field = binary.LittleEndian.Uint64(data[8*i:])
	}
	if g.meta.layer > maxLayer {
		return nil, g.corrupt("entry point in layer %d", g.meta.layer)
	}
	return g, nil
}

func (g *graph) corrupt(format string, args ...any) error {
	return fmt.Errorf("sql: index %s is damaged: %s", g.idx.Name, fmt.Sprintf(format, args...))
}

func (g *graph) key(kind byte, rest ...byte) []byte {
	return slices.Concat(g.prefix, []byte{kind}, rest)
}

func (g *graph) nodeKey(id uint64) []byte {
	return binary.BigEndian.AppendUint64(g.key(graphNodeKey), id)
}

func (g *graph) linksKey(k linkKey) []byte {
	return append(binary.BigEndian.AppendUint64(g.key(graphLinksKey), k.id), byte(k.layer))
}

// flush writes the changes to the transaction.
func (g *graph) flush() error {
	for id := range g.dirtyNodes {
		if err := g.tx.Set(g.nodeKey(id), encodeNode(g.nodes[id])); err != nil {
			return err
		}
	}
	for k := range g.dirtyLinks {
		buf := make([]byte, 0, 8*len(g.links[k]))
		for _, id := range g.links[k] {
			buf = binary.LittleEndian.AppendUint64(buf, id)
		}
		if err := g.tx.Set(g.linksKey(k), buf); err != nil {
			return err
		}
	}
	clear(g.dirtyNodes)
	clear(g.dirtyLinks)
	if !g.dirtyMeta {
		return nil
	}
	g.dirtyMeta = false
	var buf []byte
	for _, field := range []uint64{g.meta.entry, g.meta.layer, g.meta.last, g.meta.live, g.meta.deleted, g.meta.nulls} {
		buf = binary.LittleEndian.AppendUint64(buf, field)
	}
	return g.tx.Set(g.key(graphMetaKey), buf)
}

const nodeHeader = 14

// Node record: | deleted (1) | layer (1) | key length (4) | parent (8) | key | vector |.
func encodeNode(n *graphNode) []byte {
	buf := make([]byte, 0, nodeHeader+len(n.pk)+4*len(n.vec))
	deleted := byte(0)
	if n.deleted {
		deleted = 1
	}
	buf = append(buf, deleted, byte(n.layer))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(n.pk)))
	buf = binary.LittleEndian.AppendUint64(buf, n.parent)
	buf = append(buf, n.pk...)
	for _, x := range n.vec {
		buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(x))
	}
	return buf
}

func (g *graph) node(id uint64) (*graphNode, error) {
	if n, ok := g.nodes[id]; ok {
		return n, nil
	}
	data, err := g.tx.Get(g.nodeKey(id))
	if errors.Is(err, db.ErrNotFound) {
		return nil, g.corrupt("node %d is missing", id)
	}
	if err != nil {
		return nil, err
	}
	if len(data) < nodeHeader || uint64(len(data)-nodeHeader) < uint64(binary.LittleEndian.Uint32(data[2:])) {
		return nil, g.corrupt("node %d is too short", id)
	}
	end := nodeHeader + int(binary.LittleEndian.Uint32(data[2:]))
	n := &graphNode{id: id, deleted: data[0] != 0, layer: int(data[1]), parent: binary.LittleEndian.Uint64(data[6:]), pk: data[nodeHeader:end]}
	if n.parent >= id {
		return nil, g.corrupt("node %d has the parent %d", id, n.parent)
	}
	n.vec = make([]float32, (len(data)-end)/4)
	for i := range n.vec {
		n.vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[end+4*i:]))
	}
	g.nodes[id] = n
	return n, nil
}

func (g *graph) neighbours(id uint64, layer int) ([]uint64, error) {
	k := linkKey{id, layer}
	if links, ok := g.links[k]; ok {
		return links, nil
	}
	data, err := g.tx.Get(g.linksKey(k))
	if err != nil && !errors.Is(err, db.ErrNotFound) {
		return nil, err
	}
	links := make([]uint64, len(data)/8)
	for i := range links {
		links[i] = binary.LittleEndian.Uint64(data[8*i:])
	}
	g.links[k] = links
	return links, nil
}

func (g *graph) setNeighbours(id uint64, layer int, links []uint64) {
	k := linkKey{id, layer}
	g.links[k] = links
	g.dirtyLinks[k] = true
}

func squaredDistance(a, b []float32) float32 {
	var sum float32
	for i, x := range a {
		d := x - b[i]
		sum += d * d
	}
	return sum
}

// negativeDot turns "largest inner product" into "smallest distance". For
// vectors of length 1 it gives the same order as the cosine distance.
func negativeDot(a, b []float32) float32 {
	var sum float32
	for i, x := range a {
		sum += x * b[i]
	}
	return -sum
}

// prepare returns the form of a vector that the graph stores and compares.
func (g *graph) prepare(vec []float32) ([]float32, error) {
	if g.idx.Metric != metricCosine {
		return vec, nil
	}
	var sum float64
	for _, x := range vec {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return nil, fmt.Errorf("sql: index %s: a zero vector has no cosine distance", g.idx.Name)
	}
	scale := 1 / math.Sqrt(sum)
	unit := make([]float32, len(vec))
	for i, x := range vec {
		unit[i] = float32(float64(x) * scale)
	}
	return unit, nil
}

// layerOf picks the top layer of a node: 0 for most, and each further layer M
// times less likely. The choice is a function of the id, not a random number, so
// that the same statements always build the same graph.
func (g *graph) layerOf(id uint64) int {
	// The mixing step of splitmix64.
	z := id * 0x9e3779b97f4a7c15
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	z ^= z >> 31
	uniform := (float64(z>>11) + 0.5) / (1 << 53)
	return min(int(-math.Log(uniform)/math.Log(float64(g.idx.M))), maxLayer)
}

type scored struct {
	node *graphNode
	dist float32
}

// scoredHeap is a binary heap with the closest node on top, or the farthest.
type scoredHeap struct {
	items    []scored
	farthest bool
}

func (h *scoredHeap) Len() int { return len(h.items) }
func (h *scoredHeap) Less(i, j int) bool {
	if h.farthest {
		return h.items[i].dist > h.items[j].dist
	}
	return h.items[i].dist < h.items[j].dist
}
func (h *scoredHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *scoredHeap) Push(x any)    { h.items = append(h.items, x.(scored)) }
func (h *scoredHeap) Pop() any {
	last := h.items[len(h.items)-1]
	h.items = h.items[:len(h.items)-1]
	return last
}

// searchLayer finds up to ef nodes close to q in one layer, closest first. It
// expands the closest node not yet expanded, until that is farther away than the
// worst of the ef best results. Deleted nodes are passed through but not
// returned, unless withDeleted is set.
func (g *graph) searchLayer(q []float32, entry []scored, ef, layer int, withDeleted bool) ([]scored, error) {
	visited := make(map[uint64]bool, 4*ef)
	candidates := &scoredHeap{}
	best := &scoredHeap{farthest: true}
	add := func(s scored) {
		heap.Push(candidates, s)
		if withDeleted || !s.node.deleted {
			heap.Push(best, s)
			if best.Len() > ef {
				heap.Pop(best)
			}
		}
	}
	for _, s := range entry {
		visited[s.node.id] = true
		add(s)
	}
	for candidates.Len() > 0 {
		c := heap.Pop(candidates).(scored)
		if best.Len() >= ef && c.dist > best.items[0].dist {
			break
		}
		links, err := g.neighbours(c.node.id, layer)
		if err != nil {
			return nil, err
		}
		for _, id := range links {
			if visited[id] {
				continue
			}
			visited[id] = true
			n, err := g.node(id)
			if err != nil {
				return nil, err
			}
			if len(n.vec) != len(q) {
				return nil, g.corrupt("node %d has %d dimensions", id, len(n.vec))
			}
			if d := g.dist(q, n.vec); best.Len() < ef || d < best.items[0].dist {
				add(scored{n, d})
			}
		}
	}
	found := best.items
	slices.SortFunc(found, func(a, b scored) int {
		switch {
		case a.dist < b.dist:
			return -1
		case a.dist > b.dist:
			return 1
		}
		return 0
	})
	return found, nil
}

// descend walks from the entry point down to the layer above stop, and returns the
// closest nodes that it found there.
func (g *graph) descend(q []float32, stop int) ([]scored, error) {
	n, err := g.node(g.meta.entry)
	if err != nil {
		return nil, err
	}
	if len(n.vec) != len(q) {
		return nil, g.corrupt("node %d has %d dimensions", n.id, len(n.vec))
	}
	at := []scored{{n, g.dist(q, n.vec)}}
	for layer := int(g.meta.layer); layer > stop; layer-- {
		if at, err = g.searchLayer(q, at, descentWidth, layer, true); err != nil {
			return nil, err
		}
	}
	return at, nil
}

// search returns the primary keys of about ef nodes near vec, closest first.
func (g *graph) search(vec []float32, ef int) ([][]byte, error) {
	if g.meta.entry == 0 {
		return nil, nil
	}
	q, err := g.prepare(vec)
	if err != nil {
		return nil, err
	}
	at, err := g.descend(q, 0)
	if err != nil {
		return nil, err
	}
	found, err := g.searchLayer(q, at, ef, 0, false)
	if err != nil {
		return nil, err
	}
	keys := make([][]byte, len(found))
	for i, s := range found {
		keys[i] = s.node.pk
	}
	return keys, nil
}

// pick adds links from candidates, which are sorted by distance, to chosen until
// there are m. A candidate that is closer to an already chosen node than to the
// new one is skipped: it can be reached through that node, and a link in another
// direction is worth more. Without this rule, tight clusters lose their links to
// the rest of the graph. The same goes for a copy of a chosen node, or else rows
// with equal vectors would use up all links for each other.
func (g *graph) pick(chosen, candidates []scored, m int) []scored {
	var skipped []scored
	for _, c := range candidates {
		if len(chosen) >= m {
			break
		}
		if slices.ContainsFunc(chosen, func(s scored) bool {
			return g.dist(c.node.vec, s.node.vec) < c.dist || slices.Equal(c.node.vec, s.node.vec)
		}) {
			skipped = append(skipped, c)
		} else {
			chosen = append(chosen, c)
		}
	}
	return append(chosen, skipped[:min(len(skipped), max(0, m-len(chosen)))]...)
}

// attach chooses the parent of a new node.
//
// A node that has too many links drops some, and whether anything else links to
// the dropped neighbour is not checked by the algorithm in the paper. Parts of the
// graph can so become unreachable, and their rows are never found, however wide the
// search. Here every node but the first has a parent, which is an older node, and
// the links between the two are never dropped. So the bottom layer contains a tree
// of all nodes, and every node can be reached from every other.
//
// The parent is the closest of the nodes near the new one that has less than M
// children, which leaves the parent enough links to choose freely. If all are full,
// one of their descendants takes the node.
func (g *graph) attach(n *graphNode, near []scored) (*graphNode, error) {
	queue := make([]*graphNode, len(near))
	for i, s := range near {
		queue[i] = s.node
	}
	for ; len(queue) > 0; queue = queue[1:] {
		links, err := g.neighbours(queue[0].id, 0)
		if err != nil {
			return nil, err
		}
		var children []*graphNode
		for _, id := range links {
			c, err := g.node(id)
			if err != nil {
				return nil, err
			}
			if c.parent == queue[0].id {
				children = append(children, c)
			}
		}
		if len(children) < g.idx.M {
			return queue[0], nil
		}
		queue = append(queue, children...)
	}
	return nil, g.corrupt("node %d finds no parent", n.id)
}

func (g *graph) insert(pk []byte, value Value) error {
	g.dirtyMeta = true
	if value.Null {
		g.meta.nulls++
		return nil
	}
	vec, err := g.prepare(value.Vector)
	if err != nil {
		return err
	}
	g.meta.last++
	n := &graphNode{id: g.meta.last, layer: g.layerOf(g.meta.last), pk: slices.Clone(pk), vec: vec}
	g.nodes[n.id] = n
	g.dirtyNodes[n.id] = true
	if err := g.tx.Set(g.key(graphRowKey, shortPK(pk)...), binary.LittleEndian.AppendUint64(nil, n.id)); err != nil {
		return err
	}
	g.meta.live++

	if g.meta.entry == 0 {
		g.meta.entry, g.meta.layer = n.id, uint64(n.layer)
		return nil
	}
	at, err := g.descend(vec, n.layer)
	if err != nil {
		return err
	}
	for layer := min(n.layer, int(g.meta.layer)); layer >= 0; layer-- {
		if at, err = g.searchLayer(vec, at, g.idx.EfConstruction, layer, true); err != nil {
			return err
		}
		var chosen []scored
		if layer == 0 {
			parent, err := g.attach(n, at)
			if err != nil {
				return err
			}
			n.parent = parent.id
			chosen = append(chosen, scored{parent, g.dist(vec, parent.vec)})
		}
		others := slices.DeleteFunc(slices.Clone(at), func(s scored) bool { return layer == 0 && s.node.id == n.parent })
		chosen = g.pick(chosen, others, g.idx.M)
		links := make([]uint64, len(chosen))
		for i, s := range chosen {
			links[i] = s.node.id
			if err := g.link(s.node, n, layer); err != nil {
				return err
			}
		}
		g.setNeighbours(n.id, layer, links)
	}
	if n.layer > int(g.meta.layer) {
		g.meta.entry, g.meta.layer = n.id, uint64(n.layer)
	}
	return nil
}

// link adds a link from one node to another, and drops the least useful one if
// the node has too many.
func (g *graph) link(from, to *graphNode, layer int) error {
	links, err := g.neighbours(from.id, layer)
	if err != nil {
		return err
	}
	limit := g.idx.M
	if layer == 0 {
		limit *= 2 // the bottom layer holds everything and decides the recall
	}
	links = append(slices.Clone(links), to.id)
	if len(links) > limit {
		var kept, candidates []scored
		for _, id := range links {
			n, err := g.node(id)
			if err != nil {
				return err
			}
			s := scored{n, g.dist(from.vec, n.vec)}
			if layer == 0 && (n.parent == from.id || from.parent == n.id) {
				kept = append(kept, s)
			} else {
				candidates = append(candidates, s)
			}
		}
		slices.SortStableFunc(candidates, func(a, b scored) int {
			switch {
			case a.dist < b.dist:
				return -1
			case a.dist > b.dist:
				return 1
			}
			return 0
		})
		links = links[:0]
		for _, s := range g.pick(kept, candidates, limit) {
			links = append(links, s.node.id)
		}
	}
	g.setNeighbours(from.id, layer, links)
	return nil
}

// remove takes a row out of the index. The node stays in the graph as a stepping
// stone, because other nodes may only be reachable through it. When more than
// half of the graph is dead weight it is built anew.
func (g *graph) remove(pk []byte, value Value) error {
	g.dirtyMeta = true
	if value.Null {
		g.meta.nulls--
		return nil
	}
	key := g.key(graphRowKey, shortPK(pk)...)
	id, err := g.idOf(key)
	if err != nil {
		return err
	}
	n, err := g.node(id)
	if err != nil {
		return err
	}
	g.tx.Delete(key)
	gone := *n
	gone.deleted = true
	g.nodes[id] = &gone
	g.dirtyNodes[id] = true
	g.meta.live--
	g.meta.deleted++
	if g.meta.deleted > max(g.meta.live, 100) {
		return g.rebuild()
	}
	return nil
}

func (g *graph) idOf(key []byte) (uint64, error) {
	data, err := g.tx.Get(key)
	if errors.Is(err, db.ErrNotFound) || (err == nil && len(data) != 8) {
		return 0, g.corrupt("a row has no node")
	}
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(data), nil
}

func (g *graph) rebuild() error {
	if err := g.flush(); err != nil {
		return err
	}
	var live []*graphNode
	for id := uint64(1); id <= g.meta.last; id++ {
		n, err := g.node(id)
		if err != nil {
			return err
		}
		if !n.deleted {
			live = append(live, n)
		}
	}
	if err := deletePrefix(g.tx, g.prefix); err != nil {
		return err
	}
	g.meta = graphMeta{nulls: g.meta.nulls}
	clear(g.nodes)
	clear(g.links)
	for _, n := range live {
		// The stored vector is already in the form that prepare returns, and
		// preparing it again does not change it.
		if err := g.insert(n.pk, VectorValue(n.vec)); err != nil {
			return err
		}
	}
	g.dirtyMeta = true
	return nil
}

// checkGraphRow verifies that a row with a vector has a live node of its own.
func checkGraphRow(tx *db.Tx, table *Table, idx *Index, pk []byte, value Value) error {
	if value.Null {
		return nil
	}
	g, err := openGraph(tx, table, idx)
	if err != nil {
		return err
	}
	id, err := g.idOf(g.key(graphRowKey, shortPK(pk)...))
	if err != nil {
		return err
	}
	n, err := g.node(id)
	if err != nil {
		return err
	}
	if n.deleted || !slices.Equal(n.pk, pk) {
		return g.corrupt("node %d does not belong to the row", id)
	}
	return nil
}

// checkGraph verifies that every node is linked with its parent, in both
// directions. Parents are older than their children, so all lead to node 1.
func checkGraph(tx *db.Tx, table *Table, idx *Index) error {
	g, err := openGraph(tx, table, idx)
	if err != nil {
		return err
	}
	for id := uint64(1); id <= g.meta.last; id++ {
		if id%10000 == 0 {
			clear(g.nodes)
			clear(g.links)
		}
		n, err := g.node(id)
		if err != nil {
			return err
		}
		if n.parent == 0 {
			if id != 1 {
				return g.corrupt("node %d has no parent", id)
			}
			continue
		}
		down, err := g.neighbours(n.parent, 0)
		if err != nil {
			return err
		}
		up, err := g.neighbours(id, 0)
		if err != nil {
			return err
		}
		if !slices.Contains(down, id) || !slices.Contains(up, n.parent) {
			return g.corrupt("node %d is not linked with its parent", id)
		}
	}
	return nil
}
