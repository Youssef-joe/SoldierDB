package db

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ErrConflict is returned by the Commit of a concurrent transaction when another
// transaction changed something it depends on. Nothing was written. Running the
// transaction again from the start can succeed.
var ErrConflict = errors.New("db: conflict with a concurrent transaction, try again")

// Isolation says what a concurrent transaction is checked for when it commits.
type Isolation int

const (
	// Serializable compares everything the transaction read or wrote with what
	// others committed in the meantime. The result is the same as if the
	// transactions had run one after another.
	Serializable Isolation = iota
	// SnapshotIsolation compares only the writes. That rules out lost updates
	// but allows write skew: two transactions that read the same data and
	// change different parts of it can both commit.
	SnapshotIsolation
)

// writeSet is what one commit changed.
type writeSet struct {
	txid uint64
	keys []string // in order
}

// keyRange is a part of the key space that a transaction has read: everything
// from start up to last, including last if inclusive is set.
type keyRange struct {
	start     []byte
	last      []byte
	inclusive bool
	unbounded bool
}

// reach extends the range to include key. The range ends at the last key a
// cursor returned: a query that stops early does not depend on the rest.
func (r *keyRange) reach(key []byte) {
	if r != nil {
		r.last = append(r.last[:0], key...)
		r.inclusive = true
	}
}

// finish extends the range to end, where the cursor found nothing more.
func (r *keyRange) finish(end []byte) {
	if r != nil {
		r.last, r.inclusive, r.unbounded = end, false, end == nil
	}
}

// touches reports whether any of the sorted keys lies in the range.
func (r *keyRange) touches(keys []string) (string, bool) {
	i, _ := slices.BinarySearch(keys, string(r.start))
	if i == len(keys) {
		return "", false
	}
	if r.unbounded {
		return keys[i], true
	}
	cmp := bytes.Compare([]byte(keys[i]), r.last)
	return keys[i], cmp < 0 || (cmp == 0 && r.inclusive)
}

// BeginConcurrent starts a writable transaction that does not keep others from
// writing. It works on a snapshot. Commit checks that no transaction which
// committed in the meantime got in its way, and returns ErrConflict otherwise.
func (db *DB) BeginConcurrent(isolation Isolation) (*Tx, error) {
	// Registering and taking the snapshot must be one step for remember.
	db.conflicts.Lock()
	snapshot := db.pager.Acquire()
	db.running[snapshot.TxID()]++
	db.conflicts.Unlock()

	tx := db.newTx(snapshot)
	tx.writable = true
	tx.concurrent = true
	tx.isolation = isolation
	tx.writes = make(map[string]write)
	if isolation == Serializable {
		tx.readKeys = make(map[string]struct{})
	}
	if db.closed.Load() {
		tx.Rollback()
		return nil, ErrClosed
	}
	return tx, nil
}

// UpdateConcurrent runs fn in a serializable concurrent transaction and commits
// it. After a conflict it runs fn again, so fn must not have side effects. It
// gives up with ErrConflict after a number of attempts.
func (db *DB) UpdateConcurrent(fn func(tx *Tx) error) error {
	const attempts = 20
	attempt := func() error {
		tx, err := db.BeginConcurrent(Serializable)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := fn(tx); err != nil {
			return err
		}
		return tx.Commit()
	}
	for i := 1; ; i++ {
		err := attempt()
		if !errors.Is(err, ErrConflict) || i == attempts {
			return err
		}
		time.Sleep(time.Duration(i) * 50 * time.Microsecond)
	}
}

func (tx *Tx) noteRead(key []byte) {
	if tx.readKeys != nil {
		tx.readKeys[string(key)] = struct{}{}
	}
}

// noteRange starts recording a range read. The result is nil when the
// transaction does not need it.
func (tx *Tx) noteRange(start []byte) *keyRange {
	if tx.readKeys == nil {
		return nil
	}
	start = bytes.Clone(start)
	// Nothing read yet: an empty range at start.
	r := &keyRange{start: start, last: bytes.Clone(start)}
	tx.readRanges = append(tx.readRanges, r)
	return r
}

// validate looks for commits since the snapshot that touched what this
// transaction read or wrote. The caller holds writer.
func (tx *Tx) validate() error {
	db := tx.db
	db.conflicts.Lock()
	defer db.conflicts.Unlock()
	for _, commit := range db.recent {
		if commit.txid <= tx.snapshot.TxID() {
			continue
		}
		for _, key := range commit.keys {
			_, written := tx.writes[key]
			_, read := tx.readKeys[key]
			if written || read {
				return fmt.Errorf("%w (key %q)", ErrConflict, printable(key))
			}
		}
		for _, r := range tx.readRanges {
			if key, ok := r.touches(commit.keys); ok {
				return fmt.Errorf("%w (key %q)", ErrConflict, printable(key))
			}
		}
	}
	return nil
}

// printable shortens a key for an error message.
func printable(key string) string {
	if len(key) > 60 {
		return key[:60] + "..."
	}
	return key
}

// remember records a commit for the concurrent transactions that are running.
// It is called after the commit was published. A transaction that starts before
// this point is in running and will find the record; one that starts after it
// reads the new version and does not need it.
func (db *DB) remember(keys []string) {
	db.conflicts.Lock()
	defer db.conflicts.Unlock()
	if len(db.running) > 0 {
		db.recent = append(db.recent, writeSet{txid: db.pager.TxID(), keys: keys})
	}
}

// forget ends a concurrent transaction and drops the records that no running
// one needs any more.
func (db *DB) forget(txid uint64) {
	db.conflicts.Lock()
	defer db.conflicts.Unlock()
	if db.running[txid]--; db.running[txid] == 0 {
		delete(db.running, txid)
	}
	if len(db.running) == 0 {
		db.recent = nil
		return
	}
	oldest := ^uint64(0)
	for id := range db.running {
		oldest = min(oldest, id)
	}
	db.recent = slices.DeleteFunc(db.recent, func(w writeSet) bool { return w.txid <= oldest })
}
