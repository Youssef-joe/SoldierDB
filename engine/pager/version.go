package pager

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
)

// version is a published state of the database. Everything reachable from its
// root stays unchanged while a reader has it pinned.
type version struct {
	txid      uint64
	root      uint64
	pageCount uint64
	readers   [readerStripes]stripe
}

// readerStripes spreads the reader count over several cache lines. With one
// counter, readers on different cores would spend their time passing its cache
// line around, even though they share nothing else.
const readerStripes = 16

type stripe struct {
	count atomic.Int64
	_     [56]byte
}

func (v *version) idle() bool {
	for i := range v.readers {
		if v.readers[i].count.Load() != 0 {
			return false
		}
	}
	return true
}

// publish makes a committed state visible to new readers. The caller holds mu,
// or is still opening the file.
func (p *Pager) publish(m Meta) {
	p.cache.grow(m.PageCount)
	v := &version{txid: m.TxID, root: m.Root, pageCount: m.PageCount}
	p.versions = append(p.versions, v)
	p.current.Store(v)
}

// Snapshot is a pinned version of the database. Its methods are safe for
// concurrent use, except that nothing may be called after Release.
type Snapshot struct {
	pager   *Pager
	version *version
	stripe  uint32
}

// Acquire pins the current version. It takes no lock.
//
// The writer retires a version in two steps: it publishes a newer one, then it
// checks that the old one has no readers. A reader does the opposite: it counts
// itself in, then checks that the version is still the current one. Whichever
// comes second notices the other, so a version is never retired under a reader.
func (p *Pager) Acquire() Snapshot {
	i := rand.Uint32() % readerStripes
	for {
		v := p.current.Load()
		v.readers[i].count.Add(1)
		if p.current.Load() == v {
			return Snapshot{pager: p, version: v, stripe: i}
		}
		v.readers[i].count.Add(-1)
	}
}

// Release unpins the version, so that pages only it can reach may be reused.
func (s Snapshot) Release() { s.version.readers[s.stripe].count.Add(-1) }

// TxID returns the transaction id of the version.
func (s Snapshot) TxID() uint64 { return s.version.txid }

// Root returns the tree root of the version, or 0 for an empty tree.
func (s Snapshot) Root() uint64 { return s.version.root }

// PageCount returns the number of pages in the file as of the version.
func (s Snapshot) PageCount() uint64 { return s.version.pageCount }

// Get returns the contents of a page that is reachable from the root. The
// caller must not modify it. It panics with a *PageError when the page cannot
// be read.
func (s Snapshot) Get(pageNo uint64) []byte {
	return s.pager.load(pageNo, s.version.pageCount)
}

// Idle reports whether no snapshot is pinned.
func (p *Pager) Idle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, v := range p.versions {
		if !v.idle() {
			return false
		}
	}
	return true
}

type page [PageSize]byte

const (
	chunkBits = 10
	chunkSize = 1 << chunkBits
)

type chunk [chunkSize]atomic.Pointer[page]

// pageCache maps page numbers to page contents. Lookups take no lock: the table
// is an array of chunks, both reached through atomic pointers. It only grows;
// pages are not evicted.
type pageCache struct {
	mu     sync.Mutex // serializes grow and reset
	chunks atomic.Pointer[[]*chunk]
}

// grow makes room for page numbers below pageCount.
func (c *pageCache) grow(pageCount uint64) {
	need := int((pageCount + chunkSize - 1) >> chunkBits)
	c.mu.Lock()
	defer c.mu.Unlock()
	var old []*chunk
	if chunks := c.chunks.Load(); chunks != nil {
		old = *chunks
	}
	if len(old) >= need {
		return
	}
	// Readers may be using the old slice, so extend a copy.
	grown := make([]*chunk, need)
	for i := copy(grown, old); i < need; i++ {
		grown[i] = new(chunk)
	}
	c.chunks.Store(&grown)
}

func (c *pageCache) slot(pageNo uint64) *atomic.Pointer[page] {
	chunks := c.chunks.Load()
	if chunks == nil || pageNo>>chunkBits >= uint64(len(*chunks)) {
		return nil
	}
	return &(*chunks)[pageNo>>chunkBits][pageNo%chunkSize]
}

func (c *pageCache) get(pageNo uint64) *page {
	if slot := c.slot(pageNo); slot != nil {
		return slot.Load()
	}
	return nil
}

func (c *pageCache) put(pageNo uint64, pg *page) {
	if slot := c.slot(pageNo); slot != nil {
		slot.Store(pg)
	}
}

func (c *pageCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.chunks.Store(nil)
}
