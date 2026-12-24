package btree

import (
	"bytes"
	"slices"
)

// Deleting a key can leave a node nearly empty. When a node falls below minFill
// it is combined with a neighbour: if both fit in one page they are merged,
// otherwise the neighbour hands over entries until both hold about the same
// number of bytes. Internal nodes follow the same rule, with the separator from
// the parent moving down between them, so the tree also gets shallower again.
//
// Merging comes first because it frees a page. A tree with entries close to the
// page size can still end up with a small node: its neighbour may hold a single
// entry that is too large to share a page with anything.

// remainder is what is left of a node after a delete, before it is stored. It
// holds no node when the subtree became empty. It holds two, divided by key,
// when a longer separator no longer fitted in the page.
type remainder struct {
	nodes [][]byte
	key   []byte
}

// Delete removes key from the tree and reports whether it was present.
func (t *Tree) Delete(key []byte) bool {
	if t.root == 0 {
		return false
	}
	rest, removed := t.deleteNode(t.root, 1, key)
	if !removed {
		return false
	}
	t.del(t.root)
	switch {
	case len(rest.nodes) == 0:
		t.root = 0
	case len(rest.nodes) == 2:
		pages := []uint64{t.alloc(rest.nodes[0]), t.alloc(rest.nodes[1])}
		t.root = t.alloc(buildInternal([][]byte{rest.key}, pages))
	case nodeType(rest.nodes[0]) == TypeInternal && nodeNKeys(rest.nodes[0]) == 0:
		// The root has a single child left, so the child takes its place.
		t.root = nodeGetPtr(rest.nodes[0], 0)
	default:
		t.root = t.alloc(rest.nodes[0])
	}
	return true
}

func (t *Tree) deleteNode(pageNo uint64, depth int, key []byte) (remainder, bool) {
	checkDepth(depth, pageNo)
	node := t.get(pageNo)
	switch nodeType(node) {
	case TypeLeaf:
		return t.deleteLeaf(node, key)
	case TypeInternal:
		return t.deleteInternal(node, depth, key)
	default:
		panic(corruptf("page %d has unknown node type %d", pageNo, nodeType(node)))
	}
}

func (t *Tree) deleteLeaf(node, key []byte) (remainder, bool) {
	idx := int(upperBound(node, key)) - 1
	if idx < 0 || !bytes.Equal(nodeKey(node, uint16(idx)), key) {
		return remainder{}, false
	}
	cells := nodeCells(node)
	t.freeOverflow(cells[idx])
	cells = slices.Delete(cells, idx, idx+1)
	if len(cells) == 0 {
		return remainder{}, true
	}
	return remainder{nodes: [][]byte{buildLeaf(cells)}}, true
}

func (t *Tree) deleteInternal(node []byte, depth int, key []byte) (remainder, bool) {
	idx := int(upperBound(node, key))
	child := nodeGetPtr(node, uint16(idx))
	rest, removed := t.deleteNode(child, depth+1, key)
	if !removed {
		return remainder{}, false
	}
	t.del(child)
	keys, ptrs := nodeBranches(node)

	switch len(rest.nodes) {
	case 0:
		// Drop the child and the separator next to it.
		ptrs = slices.Delete(ptrs, idx, idx+1)
		if len(keys) > 0 {
			sep := max(idx-1, 0)
			keys = slices.Delete(keys, sep, sep+1)
		}
		if len(ptrs) == 0 {
			return remainder{}, true
		}
	case 1:
		if nodeUsed(rest.nodes[0]) < minFill && len(ptrs) > 1 {
			keys, ptrs = t.rebalance(keys, ptrs, idx, rest.nodes[0])
		} else {
			ptrs[idx] = t.alloc(rest.nodes[0])
		}
	case 2:
		ptrs = slices.Replace(ptrs, idx, idx+1, t.alloc(rest.nodes[0]), t.alloc(rest.nodes[1]))
		keys = slices.Insert(keys, idx, rest.key)
	}

	data := buildInternal(keys, ptrs)
	if len(data) <= PageSize {
		return remainder{nodes: [][]byte{data}}, true
	}
	left, right, promoted := splitInternal(keys, ptrs)
	return remainder{nodes: [][]byte{left, right}, key: promoted}, true
}

// rebalance stores node, the new contents of child idx, together with one of
// its neighbours. It returns the updated separators and children.
func (t *Tree) rebalance(keys [][]byte, ptrs []uint64, idx int, node []byte) ([][]byte, []uint64) {
	// Merge with a neighbour if the result fits in one page.
	for _, left := range []int{idx - 1, idx} {
		if left < 0 || left+1 >= len(ptrs) {
			continue
		}
		l, r := t.pair(ptrs, left, idx, node)
		if merged := merge(l, r, keys[left]); len(merged) <= PageSize {
			t.del(ptrs[left+left+1-idx]) // the neighbour; the child itself is already gone
			ptrs = slices.Replace(ptrs, left, left+2, t.alloc(merged))
			return slices.Delete(keys, left, left+1), ptrs
		}
	}

	// Otherwise take entries from one of them.
	left := max(idx-1, 0)
	l, r := t.pair(ptrs, left, idx, node)
	newLeft, newRight, sep := share(l, r, keys[left])
	if newLeft == nil {
		ptrs[idx] = t.alloc(node)
		return keys, ptrs
	}
	t.del(ptrs[left+left+1-idx])
	ptrs[left], ptrs[left+1] = t.alloc(newLeft), t.alloc(newRight)
	keys[left] = sep
	return keys, ptrs
}

// pair returns the contents of children left and left+1, one of which is node.
func (t *Tree) pair(ptrs []uint64, left, idx int, node []byte) (l, r []byte) {
	if left == idx {
		return node, t.get(ptrs[left+1])
	}
	return t.get(ptrs[left]), node
}

// merge combines two neighbours. The result may be larger than a page.
func merge(l, r, sep []byte) []byte {
	checkSiblings(l, r)
	if nodeType(l) == TypeLeaf {
		return buildLeaf(append(nodeCells(l), nodeCells(r)...))
	}
	keys, ptrs := mergeBranches(l, r, sep)
	return buildInternal(keys, ptrs)
}

func mergeBranches(l, r, sep []byte) ([][]byte, []uint64) {
	keys, ptrs := nodeBranches(l)
	rightKeys, rightPtrs := nodeBranches(r)
	keys = append(append(keys, sep), rightKeys...)
	return keys, append(ptrs, rightPtrs...)
}

// share divides the entries of two neighbours evenly by bytes. It returns nil
// when the best division is the one they already have.
func share(l, r, sep []byte) (left, right, newSep []byte) {
	if nodeType(l) == TypeInternal {
		return splitInternal(mergeBranches(l, r, sep))
	}
	cells := append(nodeCells(l), nodeCells(r)...)
	cut := leafCuts(cells, 0)[0]
	if cut == int(nodeNKeys(l)) {
		return nil, nil, nil
	}
	return buildLeaf(cells[:cut]), buildLeaf(cells[cut:]), cloneKey(cells[cut].key)
}

func checkSiblings(l, r []byte) {
	if nodeType(l) != nodeType(r) {
		panic(corruptf("neighbouring nodes have types %d and %d", nodeType(l), nodeType(r)))
	}
}
