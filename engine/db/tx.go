package db

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/Youssef-joe/SoldierDB/engine/btree"
	"github.com/Youssef-joe/SoldierDB/engine/pager"
	"github.com/Youssef-joe/SoldierDB/engine/wal"
)

var (
	// ErrTxDone is returned when a transaction is used after its callback.
	ErrTxDone = errors.New("db: transaction is done")
	// ErrReadOnly is returned when writing through a read-only transaction.
	ErrReadOnly = errors.New("db: transaction is read-only")
)

type write struct {
	value   []byte
	deleted bool
}

// Tx is a database transaction. Reads see the snapshot from the start of the
// transaction plus the transaction's own buffered writes. Writes are applied
// atomically by Commit.
//
// A read-only transaction may be used by several goroutines at once, a writable
// one only by one at a time.
type Tx struct {
	db       *DB
	snapshot pager.Snapshot
	tree     *btree.Tree
	writable bool
	done     bool
	pages    atomic.Int64

	writes map[string]write
	// sorted holds the keys of writes in order, except for those in added,
	// which came later. Scans need the order; most transactions never scan.
	sorted []string
	added  []string
	// undo records how to revert writes, newest last. It is only kept while
	// there is a savepoint.
	undo       []undoEntry
	savepoints int

	// The rest is for concurrent transactions.
	concurrent bool
	isolation  Isolation
	readKeys   map[string]struct{}
	readRanges []*keyRange
}

type undoEntry struct {
	key     string
	before  write
	existed bool
}

// Writable reports whether the transaction accepts writes.
func (tx *Tx) Writable() bool { return tx.writable }

// PagesRead returns how many pages the transaction has looked at. Tests and
// EXPLAIN use it to show what an access path costs.
func (tx *Tx) PagesRead() int64 { return tx.pages.Load() }

// Get returns a copy of the value for key.
func (tx *Tx) Get(key []byte) (value []byte, err error) {
	defer catch(&err)
	if tx.done {
		return nil, ErrTxDone
	}
	if w, ok := tx.writes[string(key)]; ok {
		if w.deleted {
			return nil, ErrNotFound
		}
		return append([]byte(nil), w.value...), nil
	}
	tx.noteRead(key)
	stored, ok := tx.tree.Get(key)
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), stored...), nil
}

// Set inserts or replaces key in the transaction buffer.
func (tx *Tx) Set(key, value []byte) error {
	if tx.done {
		return ErrTxDone
	}
	if !tx.writable {
		return ErrReadOnly
	}
	if len(key) > btree.MaxKeySize {
		return fmt.Errorf("%w: %d > %d", btree.ErrKeyTooLarge, len(key), btree.MaxKeySize)
	}
	if len(value) > btree.MaxValueSize {
		return fmt.Errorf("%w: %d > %d", btree.ErrValueTooLarge, len(value), btree.MaxValueSize)
	}
	tx.buffer(string(key), write{value: append([]byte(nil), value...)})
	return nil
}

// Delete removes key in the transaction buffer and reports whether the key
// existed in the snapshot or buffer.
func (tx *Tx) Delete(key []byte) bool {
	if tx.done || !tx.writable {
		return false
	}
	exists := false
	if w, ok := tx.writes[string(key)]; ok {
		exists = !w.deleted
	} else {
		tx.noteRead(key)
		_, exists = tx.tree.Get(key)
	}
	tx.buffer(string(key), write{deleted: true})
	return exists
}

func (tx *Tx) buffer(key string, w write) {
	before, existed := tx.writes[key]
	if tx.savepoints > 0 {
		tx.undo = append(tx.undo, undoEntry{key: key, before: before, existed: existed})
	}
	if !existed {
		tx.added = append(tx.added, key)
	}
	tx.writes[key] = w
}

// Savepoint marks a point in a transaction that RollbackTo can return to.
type Savepoint struct{ undo int }

// Savepoint marks the current state of the transaction's writes. Every
// savepoint must be ended with Release or RollbackTo, the newest one first.
func (tx *Tx) Savepoint() Savepoint {
	tx.savepoints++
	return Savepoint{undo: len(tx.undo)}
}

// Release ends a savepoint and keeps the writes made since.
func (tx *Tx) Release(Savepoint) {
	tx.savepoints--
	if tx.savepoints == 0 {
		tx.undo = nil
	}
}

// RollbackTo ends a savepoint and undoes the writes made since.
func (tx *Tx) RollbackTo(sp Savepoint) {
	for i := len(tx.undo) - 1; i >= sp.undo; i-- {
		entry := tx.undo[i]
		if entry.existed {
			tx.writes[entry.key] = entry.before
		} else {
			delete(tx.writes, entry.key)
			// The key stays in sorted or added; order drops it.
		}
	}
	if len(tx.undo) > sp.undo {
		tx.undo = tx.undo[:sp.undo]
		tx.order()
		tx.sorted = slices.DeleteFunc(tx.sorted, func(key string) bool {
			_, ok := tx.writes[key]
			return !ok
		})
	}
	tx.Release(sp)
}

// order merges the keys written since the last call into sorted.
func (tx *Tx) order() {
	if len(tx.added) == 0 {
		return
	}
	slices.Sort(tx.added)
	merged := make([]string, 0, len(tx.sorted)+len(tx.added))
	i, j := 0, 0
	for i < len(tx.sorted) || j < len(tx.added) {
		if j == len(tx.added) || (i < len(tx.sorted) && tx.sorted[i] <= tx.added[j]) {
			merged = append(merged, tx.sorted[i])
			i++
		} else {
			merged = append(merged, tx.added[j])
			j++
		}
	}
	tx.sorted = slices.Compact(merged)
	tx.added = tx.added[:0]
}

// Cursor walks the keys of a transaction in order, merging the snapshot with
// the transaction's own writes. It shows the writes made before it was created;
// later ones may or may not appear.
type Cursor struct {
	tx     *Tx
	end    []byte
	tree   *btree.Cursor
	key    []byte
	valid  bool
	writes []string
	read   *keyRange
}

// Cursor returns a cursor over the keys in [start, end). Nil bounds are
// unbounded.
func (tx *Tx) Cursor(start, end []byte) (c *Cursor, err error) {
	defer catch(&err)
	if tx.done {
		return nil, ErrTxDone
	}
	c = &Cursor{tx: tx, end: end, read: tx.noteRange(start)}
	if len(tx.writes) > 0 {
		tx.order()
		first, _ := slices.BinarySearch(tx.sorted, string(start))
		c.writes = tx.sorted[first:]
	}
	c.tree = tx.tree.Cursor(start)
	c.advance()
	return c, nil
}

func (c *Cursor) advance() {
	c.key, c.valid = c.tree.Next()
	if c.valid && c.end != nil && string(c.key) >= string(c.end) {
		c.valid = false
	}
}

// Next returns the next pair, or a nil key at the end. The slices must not be
// modified and are only valid until the transaction ends.
func (c *Cursor) Next() (key, value []byte, err error) {
	defer catch(&err)
	if c.tx.done {
		return nil, nil, ErrTxDone
	}
	for {
		if len(c.writes) > 0 && c.end != nil && c.writes[0] >= string(c.end) {
			c.writes = nil
		}
		if len(c.writes) > 0 && (!c.valid || c.writes[0] <= string(c.key)) {
			buffered := c.writes[0]
			c.writes = c.writes[1:]
			if c.valid && buffered == string(c.key) {
				c.advance() // the buffered write replaces the stored pair
			}
			if w, ok := c.tx.writes[buffered]; ok && !w.deleted {
				key = []byte(buffered)
				c.read.reach(key)
				return key, w.value, nil
			}
			continue
		}
		if !c.valid {
			c.read.finish(c.end)
			return nil, nil, nil
		}
		key, value = c.key, c.tree.Value()
		c.advance()
		c.read.reach(key)
		return key, value, nil
	}
}

// Scan visits keys in [start, end) in order, merging snapshot entries with
// buffered writes. Nil bounds are unbounded. The callback returns false to
// stop.
func (tx *Tx) Scan(start, end []byte, fn func(key, value []byte) bool) error {
	c, err := tx.Cursor(start, end)
	if err != nil {
		return err
	}
	for {
		key, value, err := c.Next()
		if err != nil || key == nil {
			return err
		}
		if !fn(key, value) {
			return nil
		}
	}
}

// Begin starts an explicit transaction. A read-only transaction never waits. A
// writable one waits until it is the only writer and stays so until it ends, so
// its Commit cannot fail because of another transaction. Call Commit or
// Rollback to end it.
func (db *DB) Begin(writable bool) (*Tx, error) {
	if writable {
		db.writer.Lock()
	}
	tx := db.newTx(db.pager.Acquire())
	tx.writable = writable
	// Close sets the flag first and then waits for snapshots, so either it sees
	// this one or this check sees the flag.
	if db.closed.Load() {
		tx.Rollback()
		return nil, ErrClosed
	}
	if writable {
		tx.writes = make(map[string]write)
	}
	return tx, nil
}

func (db *DB) newTx(snapshot pager.Snapshot) *Tx {
	tx := &Tx{db: db, snapshot: snapshot}
	tx.tree = btree.New(snapshot.Root(), func(pageNo uint64) []byte {
		tx.pages.Add(1)
		return snapshot.Get(pageNo)
	}, nil, nil)
	return tx
}

// Commit applies the transaction's writes atomically and ends it.
func (tx *Tx) Commit() error {
	if tx.done {
		return ErrTxDone
	}
	tx.done = true
	if !tx.writable || len(tx.writes) == 0 {
		// Nothing to check for a concurrent transaction either: it read one
		// snapshot, so it fits in the order right after that version.
		tx.release()
		return nil
	}
	db := tx.db
	pos, err := tx.commit()
	log := db.log
	tx.release()
	if err != nil || log == nil {
		return err
	}
	// Other writers may go ahead during the sync. That is what lets one sync
	// serve several commits.
	if err := log.Sync(pos); err != nil {
		db.pager.Fail(err)
		return fmt.Errorf("db: commit: %w: %w", pager.ErrFailed, err)
	}
	return nil
}

// commit publishes the writes. On return the caller holds writer, unless the
// transaction is concurrent.
func (tx *Tx) commit() (pos int64, err error) {
	defer catch(&err)
	db := tx.db
	if tx.concurrent {
		db.writer.Lock()
		defer db.writer.Unlock()
		if db.closed.Load() {
			return 0, ErrClosed
		}
		if err := tx.validate(); err != nil {
			return 0, err
		}
	}

	tx.order()
	ops := make([]wal.Op, len(tx.sorted))
	for i, key := range tx.sorted {
		w := tx.writes[key]
		ops[i] = wal.Op{Key: []byte(key), Value: w.value, Deleted: w.deleted}
	}
	publish := db.pager.Commit
	if db.log != nil {
		publish = func() error {
			var err error
			if pos, err = db.log.Append(db.pager.TxID()+1, ops); err != nil {
				if !errors.Is(err, wal.ErrTooLarge) {
					// Part of the record may be in the file.
					db.pager.Fail(err)
				}
				return err
			}
			return db.pager.CommitMemory()
		}
	}
	if err := db.apply(ops, publish); err != nil {
		return 0, fmt.Errorf("db: commit: %w", err)
	}
	db.remember(tx.sorted)
	if db.log != nil && db.log.Size() >= db.checkpointBytes {
		// The commit does not depend on this. If it fails the log stays, and
		// the next checkpoint tries again or the pager refuses further writes.
		_ = db.checkpoint()
	}
	return pos, nil
}

// apply runs ops against the current tree and publishes the result.
func (db *DB) apply(ops []wal.Op, publish func() error) error {
	if err := db.pager.Begin(); err != nil {
		return err
	}
	// A no-op after a successful commit. Deferred, so that neither an error nor
	// a panic leaves the pager inside a transaction.
	defer db.pager.Abort()
	tree := db.writeTree()
	for _, op := range ops {
		if op.Deleted {
			tree.Delete(op.Key)
		} else if err := tree.Insert(op.Key, op.Value); err != nil {
			return err
		}
	}
	db.pager.SetRoot(tree.Root())
	return publish()
}

// Rollback discards the transaction's writes and ends it. It does nothing after
// Commit.
func (tx *Tx) Rollback() {
	if tx.done {
		return
	}
	tx.done = true
	tx.release()
}

func (tx *Tx) release() {
	tx.writes, tx.sorted, tx.added, tx.undo = nil, nil, nil, nil
	if tx.concurrent {
		tx.db.forget(tx.snapshot.TxID())
	}
	tx.snapshot.Release()
	if tx.writable && !tx.concurrent {
		tx.db.writer.Unlock()
	}
}

// View runs fn in a read-only transaction. It sees one version of the database
// throughout and does not hold up writers.
func (db *DB) View(fn func(tx *Tx) error) error {
	tx, err := db.Begin(false)
	if err != nil {
		return err
	}
	// Deferred, so a panic in fn releases the snapshot too.
	defer tx.Rollback()
	return fn(tx)
}

// Update runs fn in a writable transaction. If fn returns nil, all buffered
// writes are committed atomically; otherwise they are discarded. No other
// transaction can commit while fn runs.
func (db *DB) Update(fn func(tx *Tx) error) error {
	tx, err := db.Begin(true)
	if err != nil {
		return err
	}
	// A no-op after Commit. Deferred, so a panic in fn releases the lock too.
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
