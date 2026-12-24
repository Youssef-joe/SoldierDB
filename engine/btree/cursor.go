package btree

// Cursor walks the keys of a tree in order. The pages of a committed tree never
// change, so a cursor stays valid for as long as its snapshot does.
type Cursor struct {
	tree *Tree
	// path holds the internal nodes from the root down, each with the index of
	// the next child to visit.
	path  []frame
	leaf  []byte
	idx   int
	entry cell
}

type frame struct {
	node []byte
	next int
}

// Cursor returns a cursor positioned before the first key >= start. A nil start
// means the first key of the tree.
func (t *Tree) Cursor(start []byte) *Cursor {
	c := &Cursor{tree: t}
	if t.root != 0 {
		c.descend(t.root, start)
	}
	return c
}

func (c *Cursor) descend(pageNo uint64, start []byte) {
	for {
		checkDepth(len(c.path)+1, pageNo)
		node := c.tree.get(pageNo)
		switch nodeType(node) {
		case TypeLeaf:
			c.leaf, c.idx = node, 0
			if start != nil {
				c.idx = int(lowerBound(node, start))
			}
			return
		case TypeInternal:
			child := 0
			if start != nil {
				child = int(upperBound(node, start))
			}
			c.path = append(c.path, frame{node: node, next: child + 1})
			pageNo = nodeGetPtr(node, uint16(child))
		default:
			panic(corruptf("page %d has unknown node type %d", pageNo, nodeType(node)))
		}
	}
}

// Next moves to the next key and returns it. ok is false at the end. The slice
// points into a page and must not be modified.
func (c *Cursor) Next() (key []byte, ok bool) {
	for c.leaf != nil {
		if c.idx < int(nodeNKeys(c.leaf)) {
			c.entry = nodeCell(c.leaf, uint16(c.idx))
			c.idx++
			return c.entry.key, true
		}
		c.leaf = nil
		for len(c.path) > 0 {
			top := &c.path[len(c.path)-1]
			if top.next <= int(nodeNKeys(top.node)) {
				child := nodeGetPtr(top.node, uint16(top.next))
				top.next++
				c.descend(child, nil)
				break
			}
			c.path = c.path[:len(c.path)-1]
		}
	}
	return nil, false
}

// Value returns the value of the key that Next returned last. It is a separate
// step because the value may have to be collected from overflow pages.
func (c *Cursor) Value() []byte { return c.tree.value(c.entry) }
