package btree

import (
	"bytes"
	"encoding/binary"
	"sort"

	"github.com/Youssef-joe/SoldierDB/engine/pager"
)

const (
	// PageSize is the number of bytes a node may use. It is a little less than
	// a page of the file, because the pager keeps a checksum at the end.
	PageSize = pager.PageDataSize
	// MaxKeySize is the largest key the tree accepts.
	MaxKeySize = 1000
	// MaxInlineValue is the largest value stored inside a leaf. A larger one
	// goes to a chain of overflow pages, and the leaf keeps a reference.
	MaxInlineValue = 3000
	// MaxValueSize is the largest value the tree accepts.
	MaxValueSize = 64 << 20

	// minFill is the size below which a node is merged with a neighbour or
	// takes entries from it. It is counted in bytes, like a split. A quarter of
	// a page leaves a gap between the two: a node that was just split or merged
	// is far from the next merge or split, so alternating inserts and deletes
	// do not reshape the tree every time.
	minFill = PageSize / 4

	headerSize = 4

	// TypeInternal marks an internal (branch) node.
	TypeInternal uint16 = 1
	// TypeLeaf marks a leaf node.
	TypeLeaf uint16 = 2
	// TypeOverflow marks a page that holds a piece of a large value.
	TypeOverflow uint16 = 3
)

// cell is one entry of a leaf. When overflow is set, value is not the value
// itself but a reference to the pages that hold it.
type cell struct {
	key      []byte
	value    []byte
	overflow bool
}

// overflowFlag is set in the stored value length of an overflow cell. Inline
// values are at most MaxInlineValue bytes long, so the bit is free.
const overflowFlag = 0x8000

// Node layout:
//
//	| type (2) | nkeys (2) | ptrs (8*(nkeys+1)) | offsets (2*nkeys) | kvs |
//
// For leaf nodes a key-value is | klen (2) | vlen (2) | key | value |.
// For internal nodes a key-value is | klen (2) | key | and child pointers live
// in the ptrs array. Internal key i is the smallest key in subtree ptrs[i+1].
// The top bit of vlen marks a reference to overflow pages, see overflow.go.
func nodeType(node []byte) uint16 {
	return binary.LittleEndian.Uint16(node[0:2])
}

func nodeNKeys(node []byte) uint16 {
	return binary.LittleEndian.Uint16(node[2:4])
}

func nodeSetHeader(node []byte, typ, nkeys uint16) {
	binary.LittleEndian.PutUint16(node[0:2], typ)
	binary.LittleEndian.PutUint16(node[2:4], nkeys)
}

func nodePtrPos(idx uint16) int {
	return headerSize + 8*int(idx)
}

func nodeGetPtr(node []byte, idx uint16) uint64 {
	return binary.LittleEndian.Uint64(node[nodePtrPos(idx):])
}

func nodeSetPtr(node []byte, idx uint16, ptr uint64) {
	binary.LittleEndian.PutUint64(node[nodePtrPos(idx):], ptr)
}

func nodeOffsetPos(nkeys, idx uint16) int {
	return headerSize + 8*(int(nkeys)+1) + 2*int(idx)
}

func nodeGetOffset(node []byte, idx uint16) uint16 {
	if idx == 0 {
		return 0
	}
	nkeys := nodeNKeys(node)
	return binary.LittleEndian.Uint16(node[nodeOffsetPos(nkeys, idx-1):])
}

func nodeSetOffset(node []byte, idx, offset uint16) {
	nkeys := nodeNKeys(node)
	binary.LittleEndian.PutUint16(node[nodeOffsetPos(nkeys, idx):], offset)
}

func nodeKVPos(node []byte, idx uint16) int {
	nkeys := nodeNKeys(node)
	return headerSize + 8*(int(nkeys)+1) + 2*int(nkeys) + int(nodeGetOffset(node, idx))
}

func nodeKey(node []byte, idx uint16) []byte {
	pos := nodeKVPos(node, idx)
	klen := int(binary.LittleEndian.Uint16(node[pos:]))
	pos += 2
	if nodeType(node) == TypeLeaf {
		pos += 2 // vlen
	}
	return node[pos : pos+klen]
}

// nodeCell returns entry idx of a leaf.
func nodeCell(node []byte, idx uint16) cell {
	pos := nodeKVPos(node, idx)
	klen := int(binary.LittleEndian.Uint16(node[pos:]))
	vlen := binary.LittleEndian.Uint16(node[pos+2:])
	pos += 4
	size := int(vlen &^ overflowFlag)
	return cell{
		key:      node[pos : pos+klen],
		value:    node[pos+klen : pos+klen+size],
		overflow: vlen&overflowFlag != 0,
	}
}

// nodeCells returns all entries of a leaf.
func nodeCells(node []byte) []cell {
	cells := make([]cell, nodeNKeys(node), nodeNKeys(node)+1)
	for i := range cells {
		cells[i] = nodeCell(node, uint16(i))
	}
	return cells
}

// nodeBranches returns the separator keys and children of an internal node.
func nodeBranches(node []byte) (keys [][]byte, ptrs []uint64) {
	keys = make([][]byte, nodeNKeys(node))
	ptrs = make([]uint64, len(keys)+1)
	for i := range keys {
		keys[i] = nodeKey(node, uint16(i))
	}
	for i := range ptrs {
		ptrs[i] = nodeGetPtr(node, uint16(i))
	}
	return keys, ptrs
}

// nodeUsed returns the number of bytes used by the node.
func nodeUsed(node []byte) int {
	nkeys := nodeNKeys(node)
	if nkeys == 0 {
		return headerSize + 8
	}
	last := nkeys - 1
	pos := nodeKVPos(node, last)
	klen := int(binary.LittleEndian.Uint16(node[pos:]))
	pos += 2
	if nodeType(node) == TypeLeaf {
		vlen := int(binary.LittleEndian.Uint16(node[pos:]) &^ overflowFlag)
		pos += 2 + klen + vlen
	} else {
		pos += klen
	}
	return pos
}

// emptyNodeSize is the header plus the one child pointer that every node
// carries. Each entry adds its own size on top.
const emptyNodeSize = headerSize + 8

// leafEntrySize is what one pair adds to a leaf: pointer, offset, two lengths,
// key and value.
func leafEntrySize(c cell) int {
	return 8 + 2 + 4 + len(c.key) + len(c.value)
}

// internalEntrySize is what one key adds to an internal node: pointer, offset,
// length and key.
func internalEntrySize(key []byte) int {
	return 8 + 2 + 2 + len(key)
}

// leafCuts chooses where to divide an overfull leaf. It returns one or two
// indexes; a page starts at each of them. at is the entry that was just
// written.
//
// Dividing by entry count is not enough: with entries of mixed size one half
// can still be larger than a page. So it takes the most even division by bytes
// in which both halves fit. When there is none, the new entry gets a page of
// its own. The entries before it and after it came out of one page, so each
// side fits.
func leafCuts(cells []cell, at int) []int {
	total := 0
	for _, c := range cells {
		total += leafEntrySize(c)
	}
	best, bestSize := 0, PageSize+1
	left := 0
	for cut := 1; cut < len(cells); cut++ {
		left += leafEntrySize(cells[cut-1])
		if size := emptyNodeSize + max(left, total-left); size < bestSize {
			best, bestSize = cut, size
		}
	}
	if best > 0 {
		return []int{best}
	}
	return []int{at, at + 1}
}

// internalCut chooses the key to promote out of an overfull internal node: the
// one that crosses the middle by bytes. Neither side then holds more than half
// of the entries' bytes, and a node overflows by at most two keys, so both
// sides fit.
func internalCut(keys [][]byte) int {
	total := 0
	for _, key := range keys {
		total += internalEntrySize(key)
	}
	left := 0
	for i, key := range keys {
		left += internalEntrySize(key)
		if 2*left > total {
			return i
		}
	}
	return len(keys) - 1
}

func buildLeaf(cells []cell) []byte {
	nkeys := len(cells)
	used := emptyNodeSize
	for _, c := range cells {
		used += leafEntrySize(c)
	}
	buf := make([]byte, used)
	nodeSetHeader(buf, TypeLeaf, uint16(nkeys))
	kvStart := headerSize + 8*(nkeys+1) + 2*nkeys
	pos := kvStart
	for i, c := range cells {
		vlen := uint16(len(c.value))
		if c.overflow {
			vlen |= overflowFlag
		}
		binary.LittleEndian.PutUint16(buf[pos:], uint16(len(c.key)))
		binary.LittleEndian.PutUint16(buf[pos+2:], vlen)
		pos += 4
		pos += copy(buf[pos:], c.key)
		pos += copy(buf[pos:], c.value)
		nodeSetOffset(buf, uint16(i), uint16(pos-kvStart))
	}
	return buf
}

func buildInternal(keys [][]byte, ptrs []uint64) []byte {
	nkeys := len(keys)
	if len(ptrs) != nkeys+1 {
		panic("btree: internal node needs nkeys+1 pointers")
	}
	used := emptyNodeSize
	for _, key := range keys {
		used += internalEntrySize(key)
	}
	buf := make([]byte, used)
	nodeSetHeader(buf, TypeInternal, uint16(nkeys))
	for i, ptr := range ptrs {
		nodeSetPtr(buf, uint16(i), ptr)
	}
	kvStart := headerSize + 8*(nkeys+1) + 2*nkeys
	pos := kvStart
	for i, key := range keys {
		binary.LittleEndian.PutUint16(buf[pos:], uint16(len(key)))
		pos += 2
		copy(buf[pos:], key)
		pos += len(key)
		nodeSetOffset(buf, uint16(i), uint16(pos-kvStart))
	}
	return buf
}

// upperBound returns the number of keys <= key, i.e. the first index whose key
// is strictly greater than the target.
func upperBound(node []byte, key []byte) uint16 {
	nkeys := int(nodeNKeys(node))
	idx := sort.Search(nkeys, func(i int) bool {
		return bytes.Compare(nodeKey(node, uint16(i)), key) > 0
	})
	return uint16(idx)
}

// lowerBound returns the first index whose key is >= target.
func lowerBound(node []byte, key []byte) uint16 {
	nkeys := int(nodeNKeys(node))
	idx := sort.Search(nkeys, func(i int) bool {
		return bytes.Compare(nodeKey(node, uint16(i)), key) >= 0
	})
	return uint16(idx)
}

// cloneKey copies a key so it survives reuse of the source page.
func cloneKey(key []byte) []byte {
	return append([]byte(nil), key...)
}
