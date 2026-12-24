package btree

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// Relocate moves every page for which move returns true to a newly allocated
// one, along with the path of pages that lead to it. It returns the number of
// pages written. VACUUM uses it to empty the end of the file.
func (t *Tree) Relocate(move func(pageNo uint64) bool) int {
	if t.root == 0 {
		return 0
	}
	written := 0
	alloc := t.alloc
	t.alloc = func(data []byte) uint64 { written++; return alloc(data) }
	defer func() { t.alloc = alloc }()
	t.root = t.relocate(t.root, 1, move)
	return written
}

func (t *Tree) relocate(pageNo uint64, depth int, move func(uint64) bool) uint64 {
	checkDepth(depth, pageNo)
	node := t.get(pageNo)
	changed := move(pageNo)
	var data []byte
	switch nodeType(node) {
	case TypeLeaf:
		cells := nodeCells(node)
		for i, c := range cells {
			if !c.overflow {
				continue
			}
			moved := false
			t.walkOverflow(c.value, func(pageNo uint64, _ []byte) { moved = moved || move(pageNo) })
			if moved {
				value := t.value(c)
				t.freeOverflow(c)
				cells[i].value = t.writeOverflow(value)
				changed = true
			}
		}
		if changed {
			data = buildLeaf(cells)
		}
	case TypeInternal:
		keys, ptrs := nodeBranches(node)
		for i, child := range ptrs {
			ptrs[i] = t.relocate(child, depth+1, move)
			changed = changed || ptrs[i] != child
		}
		if changed {
			data = buildInternal(keys, ptrs)
		}
	default:
		panic(corruptf("page %d has unknown node type %d", pageNo, nodeType(node)))
	}
	if !changed {
		return pageNo
	}
	t.del(pageNo)
	return t.alloc(data)
}

// Pages calls visit for every page of the tree.
func (t *Tree) Pages(visit func(pageNo uint64)) {
	if t.root != 0 {
		t.pages(t.root, 1, visit)
	}
}

func (t *Tree) pages(pageNo uint64, depth int, visit func(uint64)) {
	checkDepth(depth, pageNo)
	visit(pageNo)
	node := t.get(pageNo)
	if nodeType(node) == TypeInternal {
		_, ptrs := nodeBranches(node)
		for _, child := range ptrs {
			t.pages(child, depth+1, visit)
		}
		return
	}
	for _, c := range nodeCells(node) {
		if c.overflow {
			t.walkOverflow(c.value, func(pageNo uint64, _ []byte) { visit(pageNo) })
		}
	}
}

// Checker verifies the invariants of a tree without trusting any byte of it.
type Checker struct {
	// Read returns a page as it is stored.
	Read func(pageNo uint64) ([]byte, error)
	// Use records that the tree uses a page. It returns an error when the page
	// number is out of range or the page is already in use, which also stops
	// the check from following pages in a circle.
	Use func(pageNo uint64) error
	// Report receives a description of each problem.
	Report func(problem string)

	leafDepth int
}

// Check verifies the tree rooted at root: every node is well formed, keys are
// in order and inside the range that the parent gives them, and all leaves are
// at the same depth.
func (c *Checker) Check(root uint64) {
	c.leafDepth = 0
	if root != 0 {
		c.node(root, 1, nil, nil)
	}
}

func (c *Checker) reportf(format string, args ...any) { c.Report(fmt.Sprintf(format, args...)) }

func (c *Checker) open(pageNo uint64) []byte {
	if err := c.Use(pageNo); err != nil {
		c.reportf("page %d: %v", pageNo, err)
		return nil
	}
	page, err := c.Read(pageNo)
	if err != nil {
		c.reportf("page %d: %v", pageNo, err)
		return nil
	}
	return page
}

func (c *Checker) node(pageNo uint64, depth int, low, high []byte) {
	node := c.open(pageNo)
	if node == nil {
		return
	}
	if err := validateNode(node); err != nil {
		c.reportf("page %d: %v", pageNo, err)
		return
	}
	nkeys := nodeNKeys(node)
	for i := uint16(0); i < nkeys; i++ {
		key := nodeKey(node, i)
		if i > 0 && bytes.Compare(nodeKey(node, i-1), key) >= 0 {
			c.reportf("page %d: keys %d and %d are out of order", pageNo, i-1, i)
		}
		if (low != nil && bytes.Compare(key, low) < 0) || (high != nil && bytes.Compare(key, high) >= 0) {
			c.reportf("page %d: key %d is outside the range given by the parent", pageNo, i)
		}
	}
	if nodeType(node) == TypeInternal {
		if nkeys == 0 {
			c.reportf("page %d: internal node without keys", pageNo)
		}
		for i := uint16(0); i <= nkeys; i++ {
			childLow, childHigh := low, high
			if i > 0 {
				childLow = nodeKey(node, i-1)
			}
			if i < nkeys {
				childHigh = nodeKey(node, i)
			}
			c.node(nodeGetPtr(node, i), depth+1, childLow, childHigh)
		}
		return
	}
	if nkeys == 0 {
		c.reportf("page %d: empty leaf", pageNo)
	}
	if c.leafDepth == 0 {
		c.leafDepth = depth
	} else if depth != c.leafDepth {
		c.reportf("page %d: leaf at depth %d, others are at depth %d", pageNo, depth, c.leafDepth)
	}
	for i := uint16(0); i < nkeys; i++ {
		if entry := nodeCell(node, i); entry.overflow {
			c.overflow(pageNo, i, entry.value)
		}
	}
}

func (c *Checker) overflow(leaf uint64, idx uint16, ref []byte) {
	if len(ref) != overflowRefSize {
		c.reportf("page %d: value %d has a damaged overflow reference", leaf, idx)
		return
	}
	left := binary.LittleEndian.Uint64(ref)
	pageNo := binary.LittleEndian.Uint64(ref[8:])
	for left > 0 {
		page := c.open(pageNo)
		if page == nil {
			return
		}
		used := uint64(nodeNKeys(page))
		if nodeType(page) != TypeOverflow || used == 0 || used > min(left, overflowCap) {
			c.reportf("page %d: not the overflow page that value %d of page %d expects", pageNo, idx, leaf)
			return
		}
		left -= used
		pageNo = binary.LittleEndian.Uint64(page[4:])
	}
	if pageNo != 0 {
		c.reportf("page %d: the overflow chain of value %d is too long", leaf, idx)
	}
}

// validateNode checks that every offset and length of a node stays inside it,
// so that the accessors in node.go can be used safely afterwards.
func validateNode(node []byte) error {
	typ := nodeType(node)
	if typ != TypeInternal && typ != TypeLeaf {
		return fmt.Errorf("unknown node type %d", typ)
	}
	nkeys := nodeNKeys(node)
	start := nodeOffsetPos(nkeys, nkeys)
	if start > len(node) {
		return fmt.Errorf("%d keys do not fit in a page", nkeys)
	}
	head := 2
	if typ == TypeLeaf {
		head = 4
	}
	for i := uint16(0); i < nkeys; i++ {
		pos := nodeKVPos(node, i)
		end := start + int(binary.LittleEndian.Uint16(node[nodeOffsetPos(nkeys, i):]))
		if pos+head > len(node) || end > len(node) {
			return fmt.Errorf("entry %d reaches past the end of the page", i)
		}
		size := head + int(binary.LittleEndian.Uint16(node[pos:]))
		if typ == TypeLeaf {
			size += int(binary.LittleEndian.Uint16(node[pos+2:]) &^ overflowFlag)
		}
		if pos+size != end {
			return fmt.Errorf("entry %d has the wrong length", i)
		}
	}
	return nil
}
