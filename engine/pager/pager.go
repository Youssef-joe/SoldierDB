// Package pager implements the on-disk page layer for SoldierDB.
//
// The file is an array of fixed-size pages. Pages 0 and 1 are alternating
// meta pages; the rest hold B+tree nodes, overflow pages and free-list pages.
// A commit writes the inactive meta page last and fsyncs it, so after a crash
// exactly one meta page describes a complete tree. A file that is initialized
// on open also syncs its parent directory, so the directory entry survives a
// power cut.
//
// # Readers and the writer
//
// A committed page never changes: a transaction writes new pages and leaves the
// old ones alone. A reader therefore only needs to know which root it started
// from. Each commit publishes a version (transaction id, root, page count), a
// reader pins the current one with Acquire, and from then on it reads without
// taking any lock. The one thing the writer must not do is hand out a page that
// a pinned version can still reach, so a page freed by transaction T waits
// until every version older than T has been released.
//
// # Durable and in-memory commits
//
// Commit is the shadow-paging commit described above. CommitMemory publishes a
// version without touching the file, for callers that made the change durable
// elsewhere, such as in a write-ahead log. Checkpoint later writes everything
// that accumulated. Until then the last durable tree must stay intact on disk,
// so pages freed from it are also held back until the checkpoint.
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
	"sync/atomic"

	"github.com/Youssef-joe/SoldierDB/engine/fsutil"
)

const (
	// PageSize is the fixed size of every page in the file.
	PageSize = 4096
	// PageDataSize is the part of a page that callers may use. The last four
	// bytes hold the page checksum.
	PageDataSize = PageSize - pageChecksumSize

	pageChecksumSize = 4

	// MetaMagic identifies a SoldierDB file. The bytes spell "YOUS", from the
	// project's original name (YousDB). It is kept so existing files still
	// open; changing it would be an on-disk format change.
	MetaMagic = 0x594F5553 // "YOUS"
	// FormatVersion is the on-disk format this package writes.
	//
	//	1  the original format
	//	2  page checksums, overflow pages for large values
	FormatVersion = 2
	// OldestFormatVersion is the oldest format this package can still read.
	OldestFormatVersion = 1

	metaChecksumOffset = 40
	metaSize           = 44

	freeNextOffset  = 0
	freeCountOffset = 8
	freeHeaderSize  = 12
	freeCap         = (PageDataSize - freeHeaderSize) / 8

	// maxPages bounds the page count of a file (16 TiB), so that a damaged
	// meta page cannot make the page table allocate without limit.
	maxPages = 1 << 32
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

var (
	// ErrCorrupt is returned when the file is damaged or is not a database.
	ErrCorrupt = errors.New("pager: corrupt or incompatible database file")
	// ErrNewerFormat is returned for a file written by a newer SoldierDB.
	ErrNewerFormat = errors.New("pager: the file uses a newer format than this version of SoldierDB supports")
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

// PageError reports a page that could not be read. Get panics with it, because
// the tree code has no error path; the db package turns it back into an error.
type PageError struct {
	Page uint64
	Err  error
}

func (e *PageError) Error() string { return fmt.Sprintf("pager: page %d: %v", e.Page, e.Err) }

// Unwrap returns the cause, ErrCorrupt for a checksum mismatch.
func (e *PageError) Unwrap() error { return e.Err }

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

// OSFile adapts an operating system file.
func OSFile(f *os.File) File { return osFile{f} }

// Meta is the committed state of the database.
type Meta struct {
	TxID      uint64
	Root      uint64
	FreeHead  uint64
	PageCount uint64
}

// Pager owns the database file and its page cache.
//
// Acquire and the Snapshot methods are safe for concurrent use. The methods
// that change the database are not: one goroutine at a time may be between
// Begin and Commit or Abort, and the db package makes sure of that.
type Pager struct {
	file   File
	path   string
	noSync bool

	cache   pageCache
	current atomic.Pointer[version]
	closed  atomic.Bool
	// format is the version of the file. It is older than FormatVersion only
	// between opening an old file and the commit that upgrades it.
	format atomic.Uint32

	// mu guards everything below.
	mu sync.Mutex
	// versions holds the published versions that may still have readers, oldest
	// first. The last one is current.
	versions []*version
	// durable is the meta page on disk. It lags behind the current version
	// after CommitMemory.
	durable  Meta
	metaSlot int
	// failed is set when a commit fails after it may have reached the disk.
	failed error

	// free holds the pages that can be reused right now, in ascending order.
	free []uint64
	// pending holds freed pages that a reader or the durable tree still needs.
	pending []freed
	// chain holds the pages that store the durable free list.
	chain []uint64
	// unflushed holds pages of the current version that are not in the file yet.
	unflushed map[uint64]*page

	tx *txState
}

// freed is a set of pages that one commit removed from the tree.
type freed struct {
	txid  uint64
	pages []uint64
	// durable says that the pages belong to the tree on disk, so they must
	// survive until a newer meta page is durable.
	durable bool
}

// txState is the working state of a write transaction. Nothing outside it
// changes before the commit, so Abort only has to drop it.
type txState struct {
	root      uint64
	pageCount uint64
	// taken counts the pages used from the front of Pager.free.
	taken int
	// reuse holds pages that this transaction allocated and freed again. No
	// committed tree ever referenced them, so they can be handed out at once.
	reuse []uint64
	// fresh holds the pages allocated by this transaction.
	fresh map[uint64]struct{}
	// freed holds pages of the committed tree that this transaction dropped.
	freed []uint64
	dirty map[uint64]*page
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
		file:      f,
		path:      path,
		noSync:    opts.NoSync,
		unflushed: make(map[uint64]*page),
	}
	p.format.Store(FormatVersion)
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
		p.publish(p.durable)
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
	p.publish(p.durable)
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
	for version := uint32(OldestFormatVersion); version <= FormatVersion; version++ {
		want := make([]byte, 2*PageSize)
		encodeMetaVersion(want[:PageSize], initialMeta, version)
		if isPartialCopy(got, want) {
			return true, nil
		}
	}
	return false, nil
}

// isPartialCopy reports whether got is an incomplete copy of want: every byte
// either matches or is zero, and something is missing.
func isPartialCopy(got, want []byte) bool {
	whole := len(got) == len(want)
	for i, b := range got {
		if b != want[i] {
			if b != 0 {
				return false
			}
			whole = false
		}
	}
	return !whole
}

// checkRoot rejects a page count or root page that the file cannot hold.
func (p *Pager) checkRoot(size int64) error {
	if p.durable.PageCount < 2 || p.durable.PageCount > maxPages {
		return fmt.Errorf("%w: page count %d out of range", ErrCorrupt, p.durable.PageCount)
	}
	root := p.durable.Root
	if root == 0 {
		return nil
	}
	if root < 2 || root >= p.durable.PageCount || root >= uint64(size)/PageSize {
		return fmt.Errorf("%w: root page %d out of range", ErrCorrupt, root)
	}
	return nil
}

// initialMeta describes an empty database: just the two meta pages.
var initialMeta = Meta{PageCount: 2}

func (p *Pager) initFile() error {
	p.durable = initialMeta
	p.metaSlot = 0

	if err := p.writeMetaPage(0, p.durable); err != nil {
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
	var bestVersion, newer uint32
	bestSlot := -1

	for slot := 0; slot < 2; slot++ {
		page := make([]byte, PageSize)
		if _, err := p.file.ReadAt(page, int64(slot*PageSize)); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				continue
			}
			return err
		}
		meta, version, ok := decodeMetaVersion(page)
		if !ok {
			continue
		}
		if version > FormatVersion {
			newer = version
			continue
		}
		if bestSlot == -1 || meta.TxID > best.TxID {
			best, bestSlot, bestVersion = meta, slot, version
		}
	}

	// Refuse even if the other slot is readable. That slot is an older state,
	// and writing on top of it would destroy the newer one.
	if newer != 0 {
		return fmt.Errorf("%w: file format %d, supported up to %d", ErrNewerFormat, newer, FormatVersion)
	}
	if bestSlot == -1 {
		return ErrCorrupt
	}
	p.durable = best
	p.metaSlot = bestSlot
	p.format.Store(bestVersion)
	return nil
}

// decodeMeta reads a meta page of a format this package supports.
func decodeMeta(page []byte) (Meta, bool) {
	meta, version, ok := decodeMetaVersion(page)
	return meta, ok && version >= OldestFormatVersion && version <= FormatVersion
}

// decodeMetaVersion reads a meta page of any format. Later formats must keep
// this layout for the first 44 bytes, so that older programs can recognize
// them and refuse.
func decodeMetaVersion(page []byte) (Meta, uint32, bool) {
	if len(page) < metaSize {
		return Meta{}, 0, false
	}
	if binary.LittleEndian.Uint32(page[0:4]) != MetaMagic {
		return Meta{}, 0, false
	}
	want := binary.LittleEndian.Uint32(page[metaChecksumOffset : metaChecksumOffset+4])
	if want != crc32.ChecksumIEEE(page[:metaChecksumOffset]) {
		return Meta{}, 0, false
	}
	version := binary.LittleEndian.Uint32(page[4:8])
	if version < OldestFormatVersion {
		return Meta{}, 0, false
	}
	return Meta{
		TxID:      binary.LittleEndian.Uint64(page[8:16]),
		Root:      binary.LittleEndian.Uint64(page[16:24]),
		FreeHead:  binary.LittleEndian.Uint64(page[24:32]),
		PageCount: binary.LittleEndian.Uint64(page[32:40]),
	}, version, true
}

func encodeMetaVersion(dst []byte, m Meta, version uint32) {
	clear(dst)
	binary.LittleEndian.PutUint32(dst[0:4], MetaMagic)
	binary.LittleEndian.PutUint32(dst[4:8], version)
	binary.LittleEndian.PutUint64(dst[8:16], m.TxID)
	binary.LittleEndian.PutUint64(dst[16:24], m.Root)
	binary.LittleEndian.PutUint64(dst[24:32], m.FreeHead)
	binary.LittleEndian.PutUint64(dst[32:40], m.PageCount)
	binary.LittleEndian.PutUint32(dst[metaChecksumOffset:metaChecksumOffset+4],
		crc32.ChecksumIEEE(dst[:metaChecksumOffset]))
}

func (p *Pager) writeMetaPage(slot int, m Meta) error {
	page := make([]byte, PageSize)
	encodeMetaVersion(page, m, FormatVersion)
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
	seen := make(map[uint64]struct{})
	listed := make(map[uint64]struct{})
	next := p.durable.FreeHead

	for next != 0 {
		if next < 2 || next >= p.durable.PageCount {
			return fmt.Errorf("%w: free-list page %d out of range", ErrCorrupt, next)
		}
		if _, dup := seen[next]; dup {
			return fmt.Errorf("%w: free-list cycle at page %d", ErrCorrupt, next)
		}
		seen[next] = struct{}{}
		p.chain = append(p.chain, next)

		page, err := p.readPage(next)
		if err != nil {
			return &PageError{Page: next, Err: err}
		}
		count := binary.LittleEndian.Uint32(page[freeCountOffset : freeCountOffset+4])
		if count > freeCap {
			return fmt.Errorf("%w: free-list page %d count %d", ErrCorrupt, next, count)
		}
		pos := freeHeaderSize
		for i := uint32(0); i < count; i++ {
			pg := binary.LittleEndian.Uint64(page[pos : pos+8])
			pos += 8
			if pg < 2 || pg >= p.durable.PageCount {
				return fmt.Errorf("%w: free page %d out of range", ErrCorrupt, pg)
			}
			if _, dup := listed[pg]; dup {
				return fmt.Errorf("%w: duplicate free page %d", ErrCorrupt, pg)
			}
			listed[pg] = struct{}{}
			p.free = append(p.free, pg)
		}
		next = binary.LittleEndian.Uint64(page[freeNextOffset : freeNextOffset+8])
	}
	slices.Sort(p.free)
	return nil
}

// checksum covers the page number as well as the contents, so that a page
// written to the wrong place is caught too.
func checksum(pageNo uint64, page *page) uint32 {
	var no [8]byte
	binary.LittleEndian.PutUint64(no[:], pageNo)
	return crc32.Update(crc32.Checksum(no[:], castagnoli), castagnoli, page[:PageDataSize])
}

func stamp(pageNo uint64, page *page) {
	binary.LittleEndian.PutUint32(page[PageDataSize:], checksum(pageNo, page))
}

// readPage reads a page from the file and verifies its checksum.
func (p *Pager) readPage(pageNo uint64) (*page, error) {
	pg := new(page)
	if _, err := p.file.ReadAt(pg[:], int64(pageNo*PageSize)); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("%w: the file ends before the page", ErrCorrupt)
		}
		return nil, err
	}
	if p.format.Load() >= 2 && binary.LittleEndian.Uint32(pg[PageDataSize:]) != checksum(pageNo, pg) {
		return nil, fmt.Errorf("%w: checksum mismatch", ErrCorrupt)
	}
	return pg, nil
}

// load returns a committed page from the cache or the file.
func (p *Pager) load(pageNo, pageCount uint64) []byte {
	if pageNo < 2 || pageNo >= pageCount {
		panic(&PageError{Page: pageNo, Err: fmt.Errorf("%w: page number out of range (page count %d)", ErrCorrupt, pageCount)})
	}
	if pg := p.cache.get(pageNo); pg != nil {
		return pg[:]
	}
	if p.closed.Load() {
		panic(&PageError{Page: pageNo, Err: ErrClosed})
	}
	pg, err := p.readPage(pageNo)
	if err != nil {
		panic(&PageError{Page: pageNo, Err: err})
	}
	p.cache.put(pageNo, pg)
	return pg[:]
}

// Begin starts a write transaction. Only one transaction may be active.
func (p *Pager) Begin() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return ErrClosed
	}
	if p.failed != nil {
		return fmt.Errorf("%w: %w", ErrFailed, p.failed)
	}
	if p.tx != nil {
		return ErrTxActive
	}
	p.releasePending()
	cur := p.current.Load()
	p.tx = &txState{
		root:      cur.root,
		pageCount: cur.pageCount,
		fresh:     make(map[uint64]struct{}),
		dirty:     make(map[uint64]*page),
	}
	return nil
}

// releasePending moves freed pages to the free list once nothing can read them.
func (p *Pager) releasePending() {
	p.versions = slices.DeleteFunc(p.versions, func(v *version) bool {
		return v != p.current.Load() && v.idle()
	})
	oldest := p.versions[0].txid
	before := len(p.free)
	p.pending = slices.DeleteFunc(p.pending, func(f freed) bool {
		if f.txid > oldest || (f.durable && f.txid > p.durable.TxID) {
			return false
		}
		p.free = append(p.free, f.pages...)
		return true
	})
	if len(p.free) != before {
		slices.Sort(p.free)
	}
}

// Abort discards all changes made since Begin.
func (p *Pager) Abort() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tx = nil
}

// Fail makes the pager refuse all further writes. It is for a caller that
// published a version with CommitMemory and could not make it durable.
func (p *Pager) Fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failed == nil {
		p.failed = err
	}
}

// Commit writes all dirty pages, persists the free list, then publishes a new
// meta page and fsyncs it. The meta write is the atomic commit point.
//
// If a sync or the meta write fails, the file may or may not hold the new
// commit, and retrying the sync proves nothing: the kernel may already have
// dropped the pages. If the pager carried on from the old state it would reuse
// pages that the new meta page references. So it refuses further writes.
func (p *Pager) Commit() error { return p.commitDurable(false) }

// CommitShrink is Commit, and it also gives free pages at the end of the file
// back to the file system.
func (p *Pager) CommitShrink() error { return p.commitDurable(true) }

func (p *Pager) commitDurable(shrink bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return ErrClosed
	}
	if p.tx == nil {
		return ErrNoTx
	}
	tx := p.tx
	next := Meta{TxID: p.current.Load().txid + 1, Root: tx.root, PageCount: tx.pageCount}

	write := maps.Clone(tx.dirty)
	for pageNo, pg := range p.unflushed {
		if _, ok := write[pageNo]; !ok && !slices.Contains(tx.freed, pageNo) {
			write[pageNo] = pg
		}
	}
	return p.persist(next, write, p.reusable(tx), tx.freed, shrink)
}

// CommitMemory publishes the transaction to readers without writing the file.
// The caller must have made the change durable by other means, and must call
// Checkpoint before it drops that record.
func (p *Pager) CommitMemory() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return ErrClosed
	}
	if p.tx == nil {
		return ErrNoTx
	}
	tx := p.tx
	next := Meta{TxID: p.current.Load().txid + 1, Root: tx.root, PageCount: tx.pageCount}

	var onDisk, inMemory []uint64
	for _, pageNo := range tx.freed {
		if _, ok := p.unflushed[pageNo]; ok {
			delete(p.unflushed, pageNo)
			inMemory = append(inMemory, pageNo)
		} else {
			onDisk = append(onDisk, pageNo)
		}
	}
	p.free = p.reusable(tx)
	p.hold(next.TxID, inMemory, false)
	p.hold(next.TxID, onDisk, true)
	p.cache.grow(next.PageCount)
	for pageNo, pg := range tx.dirty {
		stamp(pageNo, pg)
		p.unflushed[pageNo] = pg
		p.cache.put(pageNo, pg)
	}
	p.tx = nil
	p.publish(next)
	return nil
}

// Checkpoint writes the current version to the file. It does nothing when the
// file already holds it.
func (p *Pager) Checkpoint() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return ErrClosed
	}
	if p.failed != nil {
		return fmt.Errorf("%w: %w", ErrFailed, p.failed)
	}
	if p.tx != nil {
		return ErrTxActive
	}
	cur := p.current.Load()
	if cur.txid == p.durable.TxID {
		return nil
	}
	p.releasePending()
	next := Meta{TxID: cur.txid, Root: cur.root, PageCount: cur.pageCount}
	return p.persist(next, maps.Clone(p.unflushed), slices.Clone(p.free), nil, false)
}

// reusable returns the pages that stay free after the transaction.
func (p *Pager) reusable(tx *txState) []uint64 {
	free := slices.Concat(p.free[tx.taken:], tx.reuse)
	slices.Sort(free)
	return free
}

func (p *Pager) hold(txid uint64, pages []uint64, durable bool) {
	if len(pages) > 0 {
		p.pending = append(p.pending, freed{txid: txid, pages: pages, durable: durable})
	}
}

// persist makes next the durable state. write holds the pages to store, free
// the pages that nothing references any more, and dropped the pages that next
// no longer uses but the durable tree still does.
//
// Nothing in p changes until the new meta page is durable. Before that point
// only pages that the durable tree does not reference are written, so a failed
// page write is harmless.
func (p *Pager) persist(next Meta, write map[uint64]*page, free, dropped []uint64, shrink bool) error {
	// Pages at the end that were allocated and freed again without ever
	// reaching the file need not exist at all.
	keep := p.durable.PageCount
	if shrink {
		keep = 2
	}
	for n := len(free); n > 0 && free[n-1] == next.PageCount-1 && next.PageCount > keep; n-- {
		free = free[:n-1]
		next.PageCount--
	}

	// The free list on disk also names the pages that are still held back. No
	// reader outlives the process, so after a restart all of them are free.
	held := slices.Concat(dropped, p.chain)
	for _, f := range p.pending {
		held = append(held, f.pages...)
	}
	var chain []uint64
	for {
		need := (len(free) + len(held) + freeCap - 1) / freeCap
		if need <= len(chain) {
			// We took more chain pages than needed; give them back.
			free = append(free, chain[need:]...)
			chain = chain[:need]
			break
		}
		if len(free) > 0 {
			chain = append(chain, free[0])
			free = free[1:]
			continue
		}
		chain = append(chain, next.PageCount)
		next.PageCount++
	}
	listed := slices.Concat(free, held)
	for i, pageNo := range chain {
		pg := new(page)
		if i+1 < len(chain) {
			binary.LittleEndian.PutUint64(pg[freeNextOffset:], chain[i+1])
		}
		part := listed[i*freeCap : min((i+1)*freeCap, len(listed))]
		binary.LittleEndian.PutUint32(pg[freeCountOffset:], uint32(len(part)))
		for j, free := range part {
			binary.LittleEndian.PutUint64(pg[freeHeaderSize+8*j:], free)
		}
		write[pageNo] = pg
	}
	if len(chain) > 0 {
		next.FreeHead = chain[0]
	}

	// Pages go out in file order. That is sequential for the disk, and it makes
	// a crash test with a fixed seed see the same writes on every run.
	for _, pageNo := range slices.Sorted(maps.Keys(write)) {
		pg := write[pageNo]
		if _, unflushed := p.unflushed[pageNo]; !unflushed {
			// Unflushed pages are already stamped, and readers can see them.
			stamp(pageNo, pg)
		}
		if _, err := p.file.WriteAt(pg[:], int64(pageNo*PageSize)); err != nil {
			return err
		}
	}
	if err := p.sync(); err != nil {
		p.failed = err
		return err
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

	p.free = slices.Concat(free, p.chain)
	slices.Sort(p.free)
	p.hold(next.TxID, dropped, true)
	p.chain = chain
	p.durable = next
	p.metaSlot = slot
	if p.format.Load() != FormatVersion {
		// The cache holds pages of the old format, which carry no checksum.
		p.cache.reset()
		p.format.Store(FormatVersion)
	}
	p.cache.grow(next.PageCount)
	for pageNo, pg := range write {
		p.cache.put(pageNo, pg)
	}
	clear(p.unflushed)
	p.tx = nil
	p.publish(next)

	if shrink {
		// The new meta page is durable and does not reference the tail, so a
		// crash here only leaves the file longer than it needs to be.
		return p.file.Truncate(int64(next.PageCount * PageSize))
	}
	return nil
}

// Get returns the page contents, as the active transaction sees them. The
// returned slice must not be modified by callers; the pager owns the memory. It
// panics with a *PageError when the page cannot be read.
func (p *Pager) Get(pageNo uint64) []byte {
	p.mu.Lock()
	tx := p.tx
	p.mu.Unlock()
	if tx == nil {
		return p.load(pageNo, p.current.Load().pageCount)
	}
	if pg, ok := tx.dirty[pageNo]; ok {
		return pg[:]
	}
	return p.load(pageNo, p.current.Load().pageCount)
}

// Put replaces the contents of a page allocated by the active transaction. The
// write becomes durable at Commit.
func (p *Pager) Put(pageNo uint64, data []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tx == nil {
		panic(ErrNoTx)
	}
	if len(data) > PageDataSize {
		panic(fmt.Sprintf("pager: page data too large: %d", len(data)))
	}
	if _, ok := p.tx.fresh[pageNo]; !ok {
		panic(fmt.Sprintf("pager: put to page %d, which this transaction did not allocate", pageNo))
	}
	pg := new(page)
	copy(pg[:], data)
	p.tx.dirty[pageNo] = pg
}

// Alloc returns a zeroed page ready to be written. The page is only durable
// after Commit.
func (p *Pager) Alloc() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	tx := p.tx
	if tx == nil {
		panic(ErrNoTx)
	}
	var pageNo uint64
	switch {
	case len(tx.reuse) > 0:
		pageNo = tx.reuse[len(tx.reuse)-1]
		tx.reuse = tx.reuse[:len(tx.reuse)-1]
	case tx.taken < len(p.free):
		pageNo = p.free[tx.taken]
		tx.taken++
	default:
		pageNo = tx.pageCount
		tx.pageCount++
	}
	tx.fresh[pageNo] = struct{}{}
	tx.dirty[pageNo] = new(page)
	return pageNo
}

// Free marks pageNo as free. A page of the committed tree becomes reusable only
// after the next commit, when the meta page that references it has been
// replaced. A page that this transaction allocated itself was never part of a
// committed tree and is reusable at once.
func (p *Pager) Free(pageNo uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	tx := p.tx
	if tx == nil {
		panic(ErrNoTx)
	}
	if pageNo < 2 || pageNo >= tx.pageCount {
		panic(&PageError{Page: pageNo, Err: fmt.Errorf("%w: freed page out of range", ErrCorrupt)})
	}
	if _, ok := tx.fresh[pageNo]; ok {
		delete(tx.fresh, pageNo)
		delete(tx.dirty, pageNo)
		tx.reuse = append(tx.reuse, pageNo)
		return
	}
	tx.freed = append(tx.freed, pageNo)
}

// Root returns the current tree root page, or 0 for an empty tree.
func (p *Pager) Root() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tx != nil {
		return p.tx.root
	}
	return p.current.Load().root
}

// SetRoot updates the tree root. The new root becomes durable at Commit.
func (p *Pager) SetRoot(root uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tx == nil {
		panic(ErrNoTx)
	}
	p.tx.root = root
}

// TxID returns the transaction id of the committed state.
func (p *Pager) TxID() uint64 { return p.current.Load().txid }

// Format returns the format version of the open file.
func (p *Pager) Format() uint32 { return p.format.Load() }

// PageCount returns the number of pages in the file.
func (p *Pager) PageCount() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tx != nil {
		return p.tx.pageCount
	}
	return p.current.Load().pageCount
}

// FreeCount returns the number of pages that hold no data, including those that
// an open snapshot still keeps from being reused.
func (p *Pager) FreeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.free)
	for _, f := range p.pending {
		n += len(f.pages)
	}
	return n
}

// FreePages returns every page that is not part of the current tree: the free
// pages, those still held back, and the pages that store the free list.
func (p *Pager) FreePages() []uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	pages := slices.Concat(p.free, p.chain)
	for _, f := range p.pending {
		pages = append(pages, f.pages...)
	}
	return pages
}

// ReadStored reads a page of the current version for an integrity check. It
// bypasses the cache, so that it sees what is really in the file, unless the
// page has not been written yet.
func (p *Pager) ReadStored(pageNo uint64) ([]byte, error) {
	p.mu.Lock()
	pg, ok := p.unflushed[pageNo]
	p.mu.Unlock()
	if !ok {
		var err error
		if pg, err = p.readPage(pageNo); err != nil {
			return nil, err
		}
	}
	return pg[:], nil
}

// Path returns the file path.
func (p *Pager) Path() string { return p.path }

// Close closes the underlying file. Uncommitted changes are discarded. The
// caller must have released every snapshot.
func (p *Pager) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Swap(true) {
		return nil
	}
	p.tx = nil
	p.cache.reset()
	return p.file.Close()
}
