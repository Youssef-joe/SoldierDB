package btree

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
)

var (
	// ErrKeyTooLarge is returned for keys larger than MaxKeySize.
	ErrKeyTooLarge = errors.New("btree: key too large")
	// ErrValueTooLarge is returned for values larger than MaxValueSize.
	ErrValueTooLarge = errors.New("btree: value too large")
)

// maxDepth is far above any tree that fits in a file: every internal level at
// least doubles the number of leaves. Only a damaged file, where pages point in
// a circle, goes deeper.
const maxDepth = 64

// CorruptError describes a damaged tree. The tree code has no error path for
// reads, so it panics with a *CorruptError, and the db package turns that back
// into an error.
type CorruptError struct{ Reason string }

func (e *CorruptError) Error() string { return "btree: " + e.Reason }

func corruptf(format string, args ...any) *CorruptError {
	return &CorruptError{Reason: fmt.Sprintf(format, args...)}
}

// checkDepth panics when a descent goes deeper than any valid tree. Without it
// a cycle of pages would loop forever or overflow the stack, and a Go program
// cannot recover from a stack overflow.
func checkDepth(depth int, pageNo uint64) {
	if depth > maxDepth {
		panic(corruptf("more than %d levels at page %d: the pages form a cycle", maxDepth, pageNo))
	}
}

// Tree is a copy-on-write B+tree over a page store.
//
// get returns the bytes of a page. alloc stores a node and returns its page
// number. del releases a page that is no longer reachable from the new tree.
type Tree struct {
	root  uint64
	get   func(uint64) []byte
	alloc func([]byte) uint64
	del   func(uint64)
}

// New creates a tree rooted at root. Callbacks must be non-nil except del.
func New(root uint64, get func(uint64) []byte, alloc func([]byte) uint64, del func(uint64)) *Tree {
	if del == nil {
		del = func(uint64) {}
	}
	return &Tree{root: root, get: get, alloc: alloc, del: del}
}

// Root returns the current root page, or 0 for an empty tree.
func (t *Tree) Root() uint64 { return t.root }

// SetRoot replaces the root page number.
func (t *Tree) SetRoot(root uint64) { t.root = root }

// split describes the pages that replace a node that no longer fits in one
// page. keys[i] is the smallest key reachable through pages[i+1], so there is
// always one key fewer than there are pages.
type split struct {
	pages []uint64
	keys  [][]byte
}

// Insert adds or replaces a key.
func (t *Tree) Insert(key, value []byte) error {
	if len(key) > MaxKeySize {
		return fmt.Errorf("%w: %d > %d", ErrKeyTooLarge, len(key), MaxKeySize)
	}
	if len(value) > MaxValueSize {
		return fmt.Errorf("%w: %d > %d", ErrValueTooLarge, len(value), MaxValueSize)
	}

	c := cell{key: key, value: value}
	if len(value) > MaxInlineValue {
		c.value = t.writeOverflow(value)
		c.overflow = true
	}
	if t.root == 0 {
		t.root = t.alloc(buildLeaf([]cell{c}))
		return nil
	}

	newRoot, sp := t.insertNode(t.root, 1, c)
	t.del(t.root)
	if sp != nil {
		newRoot = t.alloc(buildInternal(sp.keys, sp.pages))
	}
	t.root = newRoot
	return nil
}

func (t *Tree) insertNode(pageNo uint64, depth int, c cell) (uint64, *split) {
	checkDepth(depth, pageNo)
	node := t.get(pageNo)
	switch nodeType(node) {
	case TypeLeaf:
		return t.insertLeaf(node, c)
	case TypeInternal:
		return t.insertInternal(node, depth, c)
	default:
		panic(corruptf("page %d has unknown node type %d", pageNo, nodeType(node)))
	}
}

func (t *Tree) insertLeaf(node []byte, c cell) (uint64, *split) {
	cells := nodeCells(node)
	at := int(upperBound(node, c.key))
	if at > 0 && bytes.Equal(cells[at-1].key, c.key) {
		at--
		t.freeOverflow(cells[at])
		cells[at] = c
	} else {
		cells = slices.Insert(cells, at, c)
	}

	data := buildLeaf(cells)
	if len(data) <= PageSize {
		return t.alloc(data), nil
	}

	sp := &split{}
	start := 0
	for _, end := range append(leafCuts(cells, at), len(cells)) {
		if start > 0 {
			sp.keys = append(sp.keys, cloneKey(cells[start].key))
		}
		sp.pages = append(sp.pages, t.alloc(buildLeaf(cells[start:end])))
		start = end
	}
	return 0, sp
}

func (t *Tree) insertInternal(node []byte, depth int, c cell) (uint64, *split) {
	idx := int(upperBound(node, c.key))
	child := nodeGetPtr(node, uint16(idx))
	newChild, sp := t.insertNode(child, depth+1, c)
	t.del(child)

	keys, ptrs := nodeBranches(node)
	if sp == nil {
		ptrs[idx] = newChild
	} else {
		keys = slices.Insert(keys, idx, sp.keys...)
		ptrs = slices.Replace(ptrs, idx, idx+1, sp.pages...)
	}

	data := buildInternal(keys, ptrs)
	if len(data) <= PageSize {
		return t.alloc(data), nil
	}

	left, right, promoted := splitInternal(keys, ptrs)
	return 0, &split{
		pages: []uint64{t.alloc(left), t.alloc(right)},
		keys:  [][]byte{promoted},
	}
}

// splitInternal divides an internal node in two. The key between the halves
// moves up to the parent.
func splitInternal(keys [][]byte, ptrs []uint64) (left, right, promoted []byte) {
	mid := internalCut(keys)
	left = buildInternal(keys[:mid], ptrs[:mid+1])
	right = buildInternal(keys[mid+1:], ptrs[mid+1:])
	return left, right, cloneKey(keys[mid])
}

// Get returns the value for key. The slice may point into a page, so the caller
// must not modify it.
func (t *Tree) Get(key []byte) ([]byte, bool) {
	if t.root == 0 {
		return nil, false
	}
	pageNo := t.root
	for depth := 1; ; depth++ {
		checkDepth(depth, pageNo)
		node := t.get(pageNo)
		switch nodeType(node) {
		case TypeLeaf:
			idx := upperBound(node, key)
			if idx == 0 || !bytes.Equal(nodeKey(node, idx-1), key) {
				return nil, false
			}
			return t.value(nodeCell(node, idx-1)), true
		case TypeInternal:
			pageNo = nodeGetPtr(node, upperBound(node, key))
		default:
			panic(corruptf("page %d has unknown node type %d", pageNo, nodeType(node)))
		}
	}
}

// Scan visits keys in [start, end). A nil start or end means unbounded. The
// callback receives slices owned by the tree and must not retain them; it
// returns false to stop the scan.
func (t *Tree) Scan(start, end []byte, fn func(key, value []byte) bool) {
	c := t.Cursor(start)
	for {
		key, ok := c.Next()
		if !ok || (end != nil && bytes.Compare(key, end) >= 0) || !fn(key, c.Value()) {
			return
		}
	}
}

// Depth returns the number of levels in the tree (0 for an empty tree).
func (t *Tree) Depth() int {
	if t.root == 0 {
		return 0
	}
	pageNo := t.root
	for depth := 1; ; depth++ {
		checkDepth(depth, pageNo)
		node := t.get(pageNo)
		if nodeType(node) == TypeLeaf {
			return depth
		}
		pageNo = nodeGetPtr(node, 0)
	}
}
