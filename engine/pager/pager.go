// Package pager implements the on-disk page layer for SoldierDB.
//
// The file is an array of fixed-size pages. Pages 0 and 1 are alternating
// meta pages; the rest hold B+tree nodes and free-list pages. A commit writes
// the inactive meta page last and fsyncs it, so after a crash exactly one meta
// page describes a complete tree. A file that is initialized on open also
// syncs its parent directory, so the directory entry survives a power cut.
package pager

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"slices"
	"sync"

	"github.com/Youssef-joe/SoldierDB/engine/fsutil"
)

const (
	// PageSize is the fixed size of every page in the file.
	PageSize = 4096

	// MetaMagic identifies a SoldierDB file. The bytes spell "YOUS", from the
	// project's original name (YousDB). It is kept so existing files still
	// open; changing it would be an on-disk format change.
	MetaMagic = 0x594F5553 // "YOUS"
	// MetaVersion is the current on-disk format version.
	MetaVersion = 1

	metaChecksumOffset = 40
	metaSize           = 44

	freeNextOffset  = 0
	freeCountOffset = 8
	freeHeaderSize  = 12
	freeCap         = (PageSize - freeHeaderSize) / 8
)

var (
	// ErrCorrupt is returned when no valid meta page can be found.
	ErrCorrupt = errors.New("pager: corrupt or incompatible database file")
	// ErrClosed is returned after the pager has been closed.
	ErrClosed = errors.New("pager: closed")
	// ErrTxActive is returned when a transaction is already in progress.
	ErrTxActive = errors.New("pager: transaction already active")
	// ErrLocked is returned when another handle, in this process or another,
	// already has the file open.
	ErrLocked = fsutil.ErrLocked
	// ErrFailed is returned for every write after a commit failed at a point
	// where the file may or may not hold it. Reopen the database to recover.
	ErrFailed = errors.New("pager: an earlier commit failed, reopen the database")
	// ErrNoTx is returned when a transaction operation is attempted outside one.
	ErrNoTx = errors.New("pager: no active transaction")
)

// File is what the pager needs from its file. *os.File satisfies it through
// osFile; tests pass a file that fails or loses writes at a chosen call.
type File interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Sync() error
	Size() (int64, error)
	Close() error
}

type osFile struct{ *os.File }

func (f osFile) Size() (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// Meta is the committed state of the database.
type Meta struct {
	TxID      uint64
	Root      uint64
	FreeHead  uint64
	PageCount uint64
}

// Pager owns the database file and its page cache.
//
// A Pager is not safe for concurrent use by multiple goroutines; the db
// package serializes access.
type Pager struct {
	mu   sync.Mutex
	file File
	path string

	cache map[uint64][]byte
	dirty map[uint64]struct{}

	meta     Meta
	metaSlot int
	closed   bool
	noSync   bool
	// failed is set when a commit fails after it may have reached the disk.
	failed error

	// freePrev holds pages that are free in the committed meta and may be
	// reused right now. freeNew holds pages that became free during the
	// active transaction (or are free-list pages of the committed meta) and
	// may only be reused after the next successful commit.
	freePrev []uint64
	freeNew  []uint64

	tx         bool
	txSnapshot txState
}

type txState struct {
	root      uint64
	pageCount uint64
	freePrev  []uint64
	freeNew   []uint64
}

// Options configures a Pager.
type Options struct {
	// NoSync skips fsync after writes. It is intended for tests and
	// benchmarks; a real database must sync.
	NoSync bool
}

// Open opens or creates a database file at path.
func Open(path string) (*Pager, error) {
	return OpenWithOptions(path, Options{})
}

// OpenWithOptions opens or creates a database file with explicit options. It
// takes an exclusive lock on the file and holds it until Close: a second
// handle would keep its own copy of the meta page and overwrite commits it
// never saw.
func OpenWithOptions(path string, opts Options) (*Pager, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := fsutil.Lock(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("pager: open %s: %w", path, err)
	}
	p, err := open(osFile{f}, path, opts)
	if err != nil {
		f.Close()
		return nil, err
	}
	return p, nil
}

// OpenFile opens or creates a database in an already open file. It takes no
// lock and syncs no directory. On error the caller still owns f.
func OpenFile(f File, opts Options) (*Pager, error) {
	return open(f, "", opts)
}

func open(f File, path string, opts Options) (*Pager, error) {
	p := &Pager{
		file:   f,
		path:   path,
		cache:  make(map[uint64][]byte),
		dirty:  make(map[uint64]struct{}),
		noSync: opts.NoSync,
	}
	size, err := f.Size()
	if err != nil {
		return nil, err
	}
	fresh, err := p.isUnfinishedInit(size)
	if err != nil {
		return nil, err
	}
	if fresh {
		if err := p.initFile(); err != nil {
			return nil, err
		}
		// initFile synced the data, but the name for it is still only in the
		// directory cache until the directory is synced too. A file left by a
		// crash during creation lands here as well, and its directory entry
		// still needs the sync.
		if path != "" && !opts.NoSync {
			if err := fsutil.SyncDir(path); err != nil {
				return nil, err
			}
		}
		return p, nil
	}

	// The size need not be a whole number of pages. A crash while a commit
	// extends the file can leave a torn page at the end, and the committed meta
	// page does not reference it.
	if size < 2*PageSize {
		return nil, fmt.Errorf("%w: size %d", ErrCorrupt, size)
	}
	if err := p.loadMeta(); err != nil {
		return nil, err
	}
	if err := p.checkRoot(size); err != nil {
		return nil, err
	}
	if err := p.loadFreeList(); err != nil {
		return nil, err
	}
	return p, nil
}

// isUnfinishedInit reports whether the file is empty or was left by a crash
// inside initFile. No commit can have happened in such a file, because initFile
// syncs before it returns. Every byte must be zero or match what initFile
// writes, so that a foreign or damaged file is reported and not overwritten.
func (p *Pager) isUnfinishedInit(size int64) (bool, error) {
	if size == 0 {
		return true, nil
	}
	if size > 2*PageSize {
		return false, nil
	}
	got := make([]byte, size)
	if _, err := p.file.ReadAt(got, 0); err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	want := make([]byte, 2*PageSize)
	encodeMeta(want[:PageSize], initialMeta)
	whole := size == 2*PageSize
	for i, b := range got {
		if b != want[i] {
			whole = false
			if b != 0 {
				return false, nil
			}
		}
	}
	return !whole, nil
}

// checkRoot rejects a root page that is outside the database or that the file
// is too short to hold.
func (p *Pager) checkRoot(size int64) error {
	root := p.meta.Root
	if root == 0 {
		return nil
	}
	if root < 2 || root >= p.meta.PageCount || root >= uint64(size)/PageSize {
		return fmt.Errorf("%w: root page %d out of range", ErrCorrupt, root)
	}
	return nil
}

// initialMeta describes an empty database: just the two meta pages.
var initialMeta = Meta{PageCount: 2}

func (p *Pager) initFile() error {
	p.meta = initialMeta
	p.metaSlot = 0

	if err := p.writeMetaPage(0, p.meta); err != nil {
		return err
	}
	// Make the file exactly two pages long.
	if err := p.file.Truncate(2 * PageSize); err != nil {
		return err
	}
	return p.sync()
}

func (p *Pager) loadMeta() error {
	var best Meta
	bestSlot := -1

	for slot := 0; slot < 2; slot++ {
		page := make([]byte, PageSize)
		if _, err := p.file.ReadAt(page, int64(slot*PageSize)); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				continue
			}
			return err
		}
		meta, ok := decodeMeta(page)
		if !ok {
			continue
		}
		if bestSlot == -1 || meta.TxID > best.TxID {
			best = meta
			bestSlot = slot
		}
	}

	if bestSlot == -1 {
		return ErrCorrupt
	}
	p.meta = best
	p.metaSlot = bestSlot
	return nil
}

func decodeMeta(page []byte) (Meta, bool) {
	if len(page) < metaSize {
		return Meta{}, false
	}
	if binary.LittleEndian.Uint32(page[0:4]) != MetaMagic {
		return Meta{}, false
	}
	if binary.LittleEndian.Uint32(page[4:8]) != MetaVersion {
		return Meta{}, false
	}
	want := binary.LittleEndian.Uint32(page[metaChecksumOffset : metaChecksumOffset+4])
	got := crc32.ChecksumIEEE(page[:metaChecksumOffset])
	if want != got {
		return Meta{}, false
	}
	return Meta{
		TxID:      binary.LittleEndian.Uint64(page[8:16]),
		Root:      binary.LittleEndian.Uint64(page[16:24]),
		FreeHead:  binary.LittleEndian.Uint64(page[24:32]),
		PageCount: binary.LittleEndian.Uint64(page[32:40]),
	}, true
}

func encodeMeta(dst []byte, m Meta) {
	clear(dst)
	binary.LittleEndian.PutUint32(dst[0:4], MetaMagic)
	binary.LittleEndian.PutUint32(dst[4:8], MetaVersion)
	binary.LittleEndian.PutUint64(dst[8:16], m.TxID)
	binary.LittleEndian.PutUint64(dst[16:24], m.Root)
	binary.LittleEndian.PutUint64(dst[24:32], m.FreeHead)
	binary.LittleEndian.PutUint64(dst[32:40], m.PageCount)
	binary.LittleEndian.PutUint32(dst[metaChecksumOffset:metaChecksumOffset+4],
		crc32.ChecksumIEEE(dst[:metaChecksumOffset]))
}

func (p *Pager) writeMetaPage(slot int, m Meta) error {
	page := make([]byte, PageSize)
	encodeMeta(page, m)
	_, err := p.file.WriteAt(page, int64(slot*PageSize))
	return err
}

func (p *Pager) sync() error {
	if p.noSync {
		return nil
	}
	return p.file.Sync()
}

func (p *Pager) loadFreeList() error {
	if p.meta.FreeHead == 0 {
		p.freePrev = nil
		p.freeNew = nil
		return nil
	}

	seen := make(map[uint64]struct{})
	listed := make(map[uint64]struct{})
	var freePages []uint64
	var chain []uint64
	next := p.meta.FreeHead

	for next != 0 {
		if next < 2 || next >= p.meta.PageCount {
			return fmt.Errorf("%w: free-list page %d out of range", ErrCorrupt, next)
		}
		if _, dup := seen[next]; dup {
			return fmt.Errorf("%w: free-list cycle at page %d", ErrCorrupt, next)
		}
		seen[next] = struct{}{}
		chain = append(chain, next)

		page, err := p.readPage(next)
		if err != nil {
			return err
		}
		count := binary.LittleEndian.Uint32(page[freeCountOffset : freeCountOffset+4])
		if count > freeCap {
			return fmt.Errorf("%w: free-list page %d count %d", ErrCorrupt, next, count)
		}
		pos := freeHeaderSize
		for i := uint32(0); i < count; i++ {
			pg := binary.LittleEndian.Uint64(page[pos : pos+8])
			pos += 8
			if pg < 2 || pg >= p.meta.PageCount {
				return fmt.Errorf("%w: free page %d out of range", ErrCorrupt, pg)
			}
			if _, dup := listed[pg]; dup {
				return fmt.Errorf("%w: duplicate free page %d", ErrCorrupt, pg)
			}
			listed[pg] = struct{}{}
			freePages = append(freePages, pg)
		}
		next = binary.LittleEndian.Uint64(page[freeNextOffset : freeNextOffset+8])
	}

	p.freePrev = freePages
	// The chain pages are still referenced by the committed meta. They can be
	// reused only after the next commit replaces that meta page.
	p.freeNew = chain
	return nil
}

func (p *Pager) readPage(pageNo uint64) ([]byte, error) {
	page := make([]byte, PageSize)
	_, err := p.file.ReadAt(page, int64(pageNo*PageSize))
	if err != nil {
		return nil, err
	}
	return page, nil
}

// Begin starts a write transaction. Only one transaction may be active.
func (p *Pager) Begin() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	if p.failed != nil {
		return fmt.Errorf("%w: %w", ErrFailed, p.failed)
	}
	if p.tx {
		return ErrTxActive
	}
	p.tx = true
	p.txSnapshot = txState{
		root:      p.meta.Root,
		pageCount: p.meta.PageCount,
		freePrev:  append([]uint64(nil), p.freePrev...),
		freeNew:   append([]uint64(nil), p.freeNew...),
	}
	return nil
}

// Abort discards all changes made since Begin.
func (p *Pager) Abort() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.tx {
		return
	}
	for pageNo := range p.dirty {
		delete(p.cache, pageNo)
	}
	clear(p.dirty)
	p.meta.Root = p.txSnapshot.root
	p.meta.PageCount = p.txSnapshot.pageCount
	p.freePrev = p.txSnapshot.freePrev
	p.freeNew = p.txSnapshot.freeNew
	p.tx = false
}

// Commit writes all dirty pages, persists the free list, then publishes a new
// meta page and fsyncs it. The meta write is the atomic commit point.
//
// If a sync or the meta write fails, the file may or may not hold the new
// commit, and retrying the sync proves nothing: the kernel may already have
// dropped the pages. If the pager carried on from the old state it would reuse
// pages that the new meta page references. So it refuses further writes.
func (p *Pager) Commit() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	if !p.tx {
		return ErrNoTx
	}

	freeHead, freePrev, freeNew, err := p.writeFreeList()
	if err != nil {
		return err
	}

	// Up to here only free pages were touched, so a failed write is harmless.
	if err := p.flushDirty(); err != nil {
		return err
	}
	if err := p.sync(); err != nil {
		p.failed = err
		return err
	}

	next := Meta{
		TxID:      p.meta.TxID + 1,
		Root:      p.meta.Root,
		FreeHead:  freeHead,
		PageCount: p.meta.PageCount,
	}
	slot := 1 - p.metaSlot
	if err := p.writeMetaPage(slot, next); err != nil {
		p.failed = err
		return err
	}
	if err := p.sync(); err != nil {
		p.failed = err
		return err
	}

	p.meta = next
	p.metaSlot = slot
	p.freePrev = freePrev
	p.freeNew = freeNew
	clear(p.dirty)
	p.tx = false
	return nil
}

// flushDirty writes pages in file order. That is sequential for the disk, and
// it makes a crash test with a fixed seed see the same writes on every run.
func (p *Pager) flushDirty() error {
	for _, pageNo := range slices.Sorted(maps.Keys(p.dirty)) {
		page := p.cache[pageNo]
		if _, err := p.file.WriteAt(page, int64(pageNo*PageSize)); err != nil {
			return err
		}
	}
	return nil
}

// writeFreeList serializes the free list into chain pages and returns the new
// head plus the free sets as they should look after the commit succeeds.
func (p *Pager) writeFreeList() (head uint64, freePrev, freeNew []uint64, err error) {
	pool := append([]uint64(nil), p.freePrev...)
	var chain []uint64

	for {
		remaining := len(pool) + len(p.freeNew)
		need := (remaining + freeCap - 1) / freeCap
		if need <= len(chain) {
			// We took more chain pages than needed; give them back.
			pool = append(pool, chain[need:]...)
			chain = chain[:need]
			break
		}
		if len(pool) > 0 {
			chain = append(chain, pool[len(pool)-1])
			pool = pool[:len(pool)-1]
			continue
		}
		pg := p.meta.PageCount
		p.meta.PageCount++
		p.cache[pg] = make([]byte, PageSize)
		p.dirty[pg] = struct{}{}
		chain = append(chain, pg)
	}

	remaining := make([]uint64, 0, len(pool)+len(p.freeNew))
	remaining = append(remaining, pool...)
	remaining = append(remaining, p.freeNew...)

	if len(remaining) == 0 {
		return 0, nil, chain, nil
	}

	pos := 0
	for i, pg := range chain {
		page, gerr := p.cachePage(pg)
		if gerr != nil {
			return 0, nil, nil, gerr
		}
		clear(page)
		var next uint64
		if i+1 < len(chain) {
			next = chain[i+1]
		}
		binary.LittleEndian.PutUint64(page[freeNextOffset:freeNextOffset+8], next)
		n := len(remaining) - pos
		if n > freeCap {
			n = freeCap
		}
		binary.LittleEndian.PutUint32(page[freeCountOffset:freeCountOffset+4], uint32(n))
		off := freeHeaderSize
		for j := 0; j < n; j++ {
			binary.LittleEndian.PutUint64(page[off:off+8], remaining[pos+j])
			off += 8
		}
		p.markDirty(pg)
		pos += n
	}

	if len(remaining) > 0 {
		return chain[0], remaining, chain, nil
	}
	return 0, nil, chain, nil
}

// Get returns the page contents. The returned slice must not be modified by
// callers; the pager owns the memory.
func (p *Pager) Get(pageNo uint64) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		panic(ErrClosed)
	}
	if pageNo < 2 || pageNo >= p.meta.PageCount {
		panic(fmt.Sprintf("pager: page %d out of range (page count %d)", pageNo, p.meta.PageCount))
	}
	if page, ok := p.cache[pageNo]; ok {
		return page
	}
	page, err := p.readPage(pageNo)
	if err != nil {
		panic(fmt.Errorf("pager: read page %d: %w", pageNo, err))
	}
	p.cache[pageNo] = page
	return page
}

// Put replaces the contents of an allocated page. The write becomes durable at
// Commit.
func (p *Pager) Put(pageNo uint64, data []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		panic(ErrClosed)
	}
	if !p.tx {
		panic(ErrNoTx)
	}
	if len(data) > PageSize {
		panic(fmt.Sprintf("pager: page data too large: %d", len(data)))
	}
	page := make([]byte, PageSize)
	copy(page, data)
	p.cache[pageNo] = page
	p.dirty[pageNo] = struct{}{}
}

// Alloc returns a zeroed page ready to be written. The page is only durable
// after Commit.
func (p *Pager) Alloc() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.tx {
		panic(ErrNoTx)
	}
	pg, err := p.allocPage()
	if err != nil {
		panic(err)
	}
	return pg
}

func (p *Pager) allocPage() (uint64, error) {
	if len(p.freePrev) > 0 {
		pg := p.freePrev[len(p.freePrev)-1]
		p.freePrev = p.freePrev[:len(p.freePrev)-1]
		page := make([]byte, PageSize)
		p.cache[pg] = page
		p.dirty[pg] = struct{}{}
		return pg, nil
	}
	pg := p.meta.PageCount
	p.meta.PageCount++
	page := make([]byte, PageSize)
	p.cache[pg] = page
	p.dirty[pg] = struct{}{}
	return pg, nil
}

func (p *Pager) cachePage(pageNo uint64) ([]byte, error) {
	if page, ok := p.cache[pageNo]; ok {
		return page, nil
	}
	page, err := p.readPage(pageNo)
	if err != nil {
		return nil, err
	}
	p.cache[pageNo] = page
	return page, nil
}

func (p *Pager) markDirty(pageNo uint64) {
	p.dirty[pageNo] = struct{}{}
}

// Free marks pageNo as free. It becomes reusable only after the next commit.
func (p *Pager) Free(pageNo uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.tx {
		panic(ErrNoTx)
	}
	if pageNo < 2 || pageNo >= p.meta.PageCount {
		panic(fmt.Sprintf("pager: free page %d out of range", pageNo))
	}
	delete(p.cache, pageNo)
	delete(p.dirty, pageNo)
	p.freeNew = append(p.freeNew, pageNo)
}

// Root returns the current tree root page, or 0 for an empty tree.
func (p *Pager) Root() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.meta.Root
}

// SetRoot updates the tree root. The new root becomes durable at Commit.
func (p *Pager) SetRoot(root uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.tx {
		panic(ErrNoTx)
	}
	p.meta.Root = root
}

// TxID returns the transaction id of the committed state.
func (p *Pager) TxID() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.meta.TxID
}

// PageCount returns the number of pages in the file.
func (p *Pager) PageCount() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.meta.PageCount
}

// FreeCount returns the number of pages available for reuse after the next
// commit.
func (p *Pager) FreeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.freePrev)
}

// Path returns the file path.
func (p *Pager) Path() string { return p.path }

// Close closes the underlying file. Uncommitted changes are discarded.
func (p *Pager) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	p.cache = nil
	p.dirty = nil
	return p.file.Close()
}
