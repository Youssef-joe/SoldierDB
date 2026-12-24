package btree

import (
	"encoding/binary"
)

// A value larger than MaxInlineValue is stored in a chain of overflow pages:
//
//	| type (2) | used (2) | next page (8) | data |
//
// The leaf keeps a reference: total length (8) and first page (8). A write to
// the leaf copies the reference and leaves the chain alone, so changing a small
// neighbour does not rewrite a large value.
const (
	overflowHeader  = 12
	overflowCap     = PageSize - overflowHeader
	overflowRefSize = 16
)

// writeOverflow stores value and returns the reference to it. It writes the
// last piece first, because each page names the one after it.
func (t *Tree) writeOverflow(value []byte) []byte {
	next := uint64(0)
	for end := len(value); end > 0; {
		start := (end - 1) / overflowCap * overflowCap
		page := make([]byte, overflowHeader+end-start)
		nodeSetHeader(page, TypeOverflow, uint16(end-start))
		binary.LittleEndian.PutUint64(page[4:], next)
		copy(page[overflowHeader:], value[start:end])
		next = t.alloc(page)
		end = start
	}
	ref := make([]byte, overflowRefSize)
	binary.LittleEndian.PutUint64(ref, uint64(len(value)))
	binary.LittleEndian.PutUint64(ref[8:], next)
	return ref
}

// walkOverflow visits the pages of a chain. It panics with a *CorruptError when
// the chain does not add up to the length in the reference, which also ends a
// chain that runs in a circle.
func (t *Tree) walkOverflow(ref []byte, visit func(pageNo uint64, data []byte)) {
	if len(ref) != overflowRefSize {
		panic(corruptf("overflow reference of %d bytes", len(ref)))
	}
	left := binary.LittleEndian.Uint64(ref)
	pageNo := binary.LittleEndian.Uint64(ref[8:])
	for left > 0 {
		page := t.get(pageNo)
		if nodeType(page) != TypeOverflow {
			panic(corruptf("page %d is not an overflow page", pageNo))
		}
		used := uint64(nodeNKeys(page))
		if used == 0 || used > left || used > overflowCap {
			panic(corruptf("overflow page %d holds %d bytes, %d expected", pageNo, used, left))
		}
		next := binary.LittleEndian.Uint64(page[4:])
		visit(pageNo, page[overflowHeader:overflowHeader+used])
		left -= used
		pageNo = next
	}
	if pageNo != 0 {
		panic(corruptf("overflow chain continues at page %d after its last byte", pageNo))
	}
}

// value returns the value of a cell, assembling it if it is in overflow pages.
func (t *Tree) value(c cell) []byte {
	if !c.overflow {
		return c.value
	}
	var value []byte
	if size := binary.LittleEndian.Uint64(c.value); size <= MaxValueSize {
		value = make([]byte, 0, size)
	}
	t.walkOverflow(c.value, func(_ uint64, data []byte) { value = append(value, data...) })
	return value
}

// freeOverflow releases the overflow pages of a cell, if it has any.
func (t *Tree) freeOverflow(c cell) {
	if !c.overflow {
		return
	}
	t.walkOverflow(c.value, func(pageNo uint64, _ []byte) { t.del(pageNo) })
}
