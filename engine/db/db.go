// Package db provides the durable key-value database built on the pager and
// B+tree, with snapshot transactions and atomic commits.
//
// Any number of readers run next to one writer without waiting for each other:
// a transaction reads the version that was current when it started. See
// docs/CONCURRENCY.md for the transaction kinds and the anomalies they prevent.
package db

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/btree"
	"github.com/Youssef-joe/SoldierDB/engine/fsutil"
	"github.com/Youssef-joe/SoldierDB/engine/kv"
	"github.com/Youssef-joe/SoldierDB/engine/pager"
	"github.com/Youssef-joe/SoldierDB/engine/wal"
)

var (
	// ErrNotFound is returned when a key does not exist.
	ErrNotFound = kv.ErrNotFound
	// ErrClosed is returned after the database has been closed.
	ErrClosed = errors.New("db: closed")
)

// Stats describes the current state.
type Stats struct {
	TxID      uint64
	Root      uint64
	Pages     uint64
	FreePages int
	// Format is the version of the file format.
	Format uint32
	// WALSize is the size of the write-ahead log in bytes, 0 without one.
	WALSize int64
}

// DB is a durable ordered key-value store. It is safe for concurrent use.
type DB struct {
	pager  *pager.Pager
	closed atomic.Bool

	// writer is held by the one transaction that may change the database: for
	// its whole life by an ordinary write transaction, and only during Commit
	// by a concurrent one.
	writer sync.Mutex
	log    *wal.Log
	// logPath is removed on a clean close. It is empty for a log in a File.
	logPath         string
	checkpointBytes int64

	// conflicts guards the bookkeeping for concurrent transactions.
	conflicts sync.Mutex
	// running counts the concurrent transactions by the version they read.
	running map[uint64]int
	// recent holds the write sets of commits that a running concurrent
	// transaction has not seen, oldest first.
	recent []writeSet
}

// DefaultCheckpointBytes is the log size that triggers a checkpoint.
const DefaultCheckpointBytes = 4 << 20

// Options configures a DB.
type Options struct {
	// NoSync skips fsync. It is intended for tests and benchmarks.
	NoSync bool
	// WAL keeps a write-ahead log next to the database, in a file with the
	// suffix "-wal". Commits then need one sync, shared between transactions
	// that commit at the same time. A log left behind by a crash is always
	// recovered, with or without this option.
	WAL bool
	// CheckpointBytes is the log size after which the pages are written to the
	// database file. 0 means DefaultCheckpointBytes.
	CheckpointBytes int64
	// WALFile is the log to use with OpenFile.
	WALFile pager.File
}

// Open opens or creates a database file. The file is locked until Close, so a
// second Open of it fails with pager.ErrLocked, in this process or another.
func Open(path string) (*DB, error) {
	return OpenWithOptions(path, Options{})
}

// OpenWithOptions opens or creates a database file with explicit options.
func OpenWithOptions(path string, opts Options) (*DB, error) {
	p, err := pager.OpenWithOptions(path, pager.Options{NoSync: opts.NoSync})
	if err != nil {
		return nil, err
	}
	logPath := path + "-wal"
	_, err = os.Stat(logPath)
	exists := err == nil
	if !exists && !errors.Is(err, os.ErrNotExist) {
		p.Close()
		return nil, err
	}
	var logFile *os.File
	if opts.WAL || exists {
		// The lock on the database file covers the log as well.
		logFile, err = os.OpenFile(logPath, os.O_RDWR|os.O_CREATE, 0o644)
		if err == nil && !opts.NoSync {
			// Without this a power cut could lose the name of the log, and with
			// it every commit since the last checkpoint.
			err = fsutil.SyncDir(logPath)
		}
		if err != nil {
			if logFile != nil {
				logFile.Close()
			}
			p.Close()
			return nil, err
		}
		opts.WALFile = pager.OSFile(logFile)
	}
	db, err := open(p, opts)
	if err != nil {
		if logFile != nil {
			logFile.Close()
		}
		p.Close()
		return nil, err
	}
	if db.log != nil {
		db.logPath = logPath
		if !opts.WAL {
			if err := db.dropLog(); err != nil {
				p.Close()
				return nil, err
			}
		}
	}
	return db, nil
}

// OpenFile opens or creates a database in an already open file. It exists for
// fault-injection tests: it takes no file lock and syncs no directory.
func OpenFile(f pager.File, opts Options) (*DB, error) {
	p, err := pager.OpenFile(f, pager.Options{NoSync: opts.NoSync})
	if err != nil {
		return nil, err
	}
	return open(p, opts)
}

func open(p *pager.Pager, opts Options) (db *DB, err error) {
	defer catch(&err)
	db = &DB{pager: p, running: make(map[uint64]int), checkpointBytes: opts.CheckpointBytes}
	if db.checkpointBytes <= 0 {
		db.checkpointBytes = DefaultCheckpointBytes
	}
	if p.Format() != pager.FormatVersion {
		if err := db.upgrade(); err != nil {
			return nil, err
		}
	}
	if opts.WALFile != nil {
		if err := db.recover(opts.WALFile, opts.NoSync); err != nil {
			return nil, err
		}
	}
	return db, nil
}

// recover applies the transactions that are in the log but not in the file.
func (db *DB) recover(f pager.File, noSync bool) error {
	log, err := wal.Open(f, noSync)
	if err != nil {
		return err
	}
	_, err = log.Replay(db.pager.TxID(), func(_ uint64, ops []wal.Op) error {
		return db.apply(ops, db.pager.CommitMemory)
	})
	if err != nil {
		return err
	}
	db.log = log
	return db.checkpoint()
}

// upgrade rewrites a file of an older format. The new tree goes into free or
// new pages of the same file and becomes current with the meta page, like any
// other commit, so a crash leaves either the old or the new database.
func (db *DB) upgrade() error {
	p := db.pager
	from := p.Format()
	// Rewriting would turn damage into well-formed pages, so look first.
	if problems := db.check(); len(problems) > 0 {
		return fmt.Errorf("%w: cannot upgrade from format %d: %s", pager.ErrCorrupt, from, problems[0])
	}
	if err := p.Begin(); err != nil {
		return err
	}
	defer p.Abort()
	old := db.writeTree()
	next := db.writeTree()
	next.SetRoot(0)
	cursor := old.Cursor(nil)
	for {
		key, ok := cursor.Next()
		if !ok {
			break
		}
		if err := next.Insert(key, cursor.Value()); err != nil {
			return err
		}
	}
	old.Pages(p.Free)
	p.SetRoot(next.Root())
	if err := p.Commit(); err != nil {
		return fmt.Errorf("db: upgrade from format %d: %w", from, err)
	}
	// The other meta page still describes the old tree, and an older program
	// would open it. Replace that one as well.
	if err := p.Begin(); err != nil {
		return err
	}
	return p.Commit()
}

// Checkpoint moves the contents of the write-ahead log into the database file.
// It runs by itself when the log grows large, and on Close. Without a log it
// does nothing.
func (db *DB) Checkpoint() error {
	db.writer.Lock()
	defer db.writer.Unlock()
	if db.closed.Load() {
		return ErrClosed
	}
	return db.checkpoint()
}

// checkpoint is Checkpoint for a caller that holds writer.
func (db *DB) checkpoint() error {
	if db.log == nil {
		return nil
	}
	if err := db.pager.Checkpoint(); err != nil {
		return fmt.Errorf("db: checkpoint: %w", err)
	}
	if err := db.log.Reset(); err != nil {
		db.pager.Fail(err)
		return fmt.Errorf("db: checkpoint: %w", err)
	}
	return nil
}

// dropLog closes the log and deletes its file. It must be empty.
func (db *DB) dropLog() error {
	err := db.log.Close()
	db.log = nil
	if db.logPath != "" {
		err = errors.Join(err, os.Remove(db.logPath))
	}
	return err
}

// Close closes the database. It waits for open transactions to finish, so a
// goroutine must not call it while it has one open itself.
func (db *DB) Close() error {
	if db.closed.Swap(true) {
		return nil
	}
	db.writer.Lock()
	defer db.writer.Unlock()
	for !db.pager.Idle() {
		time.Sleep(time.Millisecond)
	}
	var err error
	if db.log != nil {
		if err = db.checkpoint(); err == nil {
			err = db.dropLog()
		} else {
			// Keep the log: it holds commits that the file does not.
			db.log.Close()
		}
	}
	return errors.Join(err, db.pager.Close())
}

// writeTree returns the tree of the pager's active transaction.
func (db *DB) writeTree() *btree.Tree {
	p := db.pager
	return btree.New(
		p.Root(),
		p.Get,
		func(data []byte) uint64 {
			pageNo := p.Alloc()
			p.Put(pageNo, data)
			return pageNo
		},
		p.Free,
	)
}

// catch turns a panic about a damaged or unreadable page into an error. Other
// panics, such as one from a caller's callback, carry on.
func catch(err *error) {
	switch r := recover().(type) {
	case nil:
	case *pager.PageError:
		*err = r
	case *btree.CorruptError:
		*err = fmt.Errorf("%w: %w", pager.ErrCorrupt, r)
	default:
		panic(r)
	}
}

// Get returns a copy of the value for key.
func (db *DB) Get(key []byte) ([]byte, error) {
	var out []byte
	err := db.View(func(tx *Tx) error {
		value, err := tx.Get(key)
		if err != nil {
			return err
		}
		out = value
		return nil
	})
	return out, err
}

// Set inserts or replaces key.
func (db *DB) Set(key, value []byte) error {
	return db.Update(func(tx *Tx) error {
		return tx.Set(key, value)
	})
}

// Delete removes key and reports whether it existed.
func (db *DB) Delete(key []byte) (bool, error) {
	removed := false
	err := db.Update(func(tx *Tx) error {
		removed = tx.Delete(key)
		return nil
	})
	return removed, err
}

// Scan visits keys in [start, end) in order. Nil bounds are unbounded. The
// callback receives slices that are only valid during the call and returns
// false to stop.
func (db *DB) Scan(start, end []byte, fn func(key, value []byte) bool) error {
	return db.View(func(tx *Tx) error {
		return tx.Scan(start, end, fn)
	})
}

// Pairs returns a copy of all pairs in [start, end). Nil bounds are unbounded.
func (db *DB) Pairs(start, end []byte) ([]kv.Pair, error) {
	var pairs []kv.Pair
	err := db.View(func(tx *Tx) error {
		return tx.Scan(start, end, func(key, value []byte) bool {
			pairs = append(pairs, kv.Pair{
				Key:   string(key),
				Value: append([]byte(nil), value...),
			})
			return true
		})
	})
	return pairs, err
}

// Stats returns the committed state.
func (db *DB) Stats() Stats {
	snapshot := db.pager.Acquire()
	defer snapshot.Release()
	stats := Stats{
		TxID:      snapshot.TxID(),
		Root:      snapshot.Root(),
		Pages:     snapshot.PageCount(),
		FreePages: db.pager.FreeCount(),
		Format:    db.pager.Format(),
	}
	if !db.closed.Load() && db.log != nil {
		stats.WALSize = db.log.Size()
	}
	return stats
}
