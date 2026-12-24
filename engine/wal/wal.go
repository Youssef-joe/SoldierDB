// Package wal implements the optional write-ahead log.
//
// Without a log, every commit rewrites the pages from each changed leaf up to
// the root and syncs the database file twice. With a log, a commit appends one
// record with the changed keys and syncs once, and one sync can cover many
// commits. The pages are written later, by a checkpoint.
//
// The log holds logical records: the keys and values a transaction wrote, not
// the pages it touched. That works because a checkpoint is itself atomic (see
// package pager). After a crash the database file always holds the complete
// state of some transaction N, and applying records N+1, N+2, ... to it in order
// gives the newest state. There is nothing to undo, since a record is written
// only when its transaction commits.
//
// File layout: a 16-byte header, then records.
//
//	| length (4) | CRC32C (4) | transaction id (8) | operations |
//
// The length counts the operations; the checksum covers everything after
// itself plus the length. The first record that is cut short or fails its
// checksum ends the log: that commit was still in flight at the crash.
package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sync"
	"sync/atomic"
)

const (
	headerSize       = 16
	recordHeaderSize = 16
	// maxRecord keeps the length within its four bytes, with room to spare.
	maxRecord = 1 << 31
)

var header = [headerSize]byte{'S', 'O', 'L', 'D', 'I', 'E', 'R', 'W', 'A', 'L', 0, 0, 1, 0, 0, 0}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

var (
	// ErrCorrupt is returned for a file that is not a log, or a log that does
	// not continue where the database stops.
	ErrCorrupt = errors.New("wal: corrupt or foreign write-ahead log")
	// ErrTooLarge is returned for a transaction that does not fit in a record.
	ErrTooLarge = errors.New("wal: transaction too large")
)

// File is what the log needs from its file. pager.File satisfies it.
type File interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Sync() error
	Size() (int64, error)
	Close() error
}

// Op is one change: a key set to a value, or deleted.
type Op struct {
	Key     []byte
	Value   []byte
	Deleted bool
}

// Log is an open write-ahead log. Append and Reset must not run at the same
// time as each other; Sync may be called from any goroutine at any time.
type Log struct {
	file   File
	noSync bool

	// end is the size of the file, and written the number of bytes ever
	// appended. Only written keeps growing across a Reset, so positions handed
	// out by Append stay comparable.
	end     atomic.Int64
	written atomic.Int64

	mu     sync.Mutex // held during a sync
	synced int64
	failed error
	syncs  atomic.Int64
}

// Open opens a log in f, creating it if f is empty. Call Replay before Append.
func Open(f File, noSync bool) (*Log, error) {
	l := &Log{file: f, noSync: noSync}
	size, err := f.Size()
	if err != nil {
		return nil, err
	}
	got := make([]byte, min(size, headerSize))
	if _, err := f.ReadAt(got, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	// A crash while the log was being created can leave part of the header.
	// Nothing was committed to such a log.
	whole := size >= headerSize
	for i, b := range got {
		if b == header[i] {
			continue
		}
		if b != 0 || size > headerSize {
			return nil, fmt.Errorf("%w: bad header", ErrCorrupt)
		}
		whole = false
	}
	if !whole {
		if _, err := f.WriteAt(header[:], 0); err != nil {
			return nil, err
		}
		if err := l.fsync(); err != nil {
			return nil, err
		}
	}
	l.end.Store(max(size, headerSize))
	return l, nil
}

func (l *Log) fsync() error {
	if l.noSync {
		return nil
	}
	l.syncs.Add(1)
	return l.file.Sync()
}

// Replay calls apply for every transaction after the one with id last. The
// slices it passes are only valid during the call. It returns the number of
// transactions applied.
func (l *Log) Replay(last uint64, apply func(txid uint64, ops []Op) error) (int, error) {
	pos := int64(headerSize)
	applied := 0
	for {
		txid, payload, ok, err := l.readRecord(pos)
		if err != nil {
			return applied, err
		}
		if !ok {
			// Appends continue here and overwrite the torn record.
			l.end.Store(pos)
			return applied, nil
		}
		pos += int64(recordHeaderSize + len(payload))
		if txid <= last {
			// A crash came between a checkpoint and the reset of the log.
			continue
		}
		if txid != last+1 {
			return applied, fmt.Errorf("%w: transaction %d follows %d", ErrCorrupt, txid, last)
		}
		ops, err := decodeOps(payload)
		if err != nil {
			return applied, err
		}
		if err := apply(txid, ops); err != nil {
			return applied, err
		}
		last = txid
		applied++
	}
}

func (l *Log) readRecord(pos int64) (txid uint64, payload []byte, ok bool, err error) {
	var head [recordHeaderSize]byte
	if pos+recordHeaderSize > l.end.Load() {
		return 0, nil, false, nil
	}
	if _, err := l.file.ReadAt(head[:], pos); err != nil {
		return 0, nil, false, err
	}
	length := int64(binary.LittleEndian.Uint32(head[:]))
	if pos+recordHeaderSize+length > l.end.Load() {
		return 0, nil, false, nil
	}
	payload = make([]byte, length)
	if _, err := l.file.ReadAt(payload, pos+recordHeaderSize); err != nil && !errors.Is(err, io.EOF) {
		return 0, nil, false, err
	}
	if binary.LittleEndian.Uint32(head[4:]) != recordChecksum(head[:], payload) {
		return 0, nil, false, nil
	}
	return binary.LittleEndian.Uint64(head[8:]), payload, true, nil
}

func recordChecksum(head, payload []byte) uint32 {
	sum := crc32.Checksum(head[:4], castagnoli)
	sum = crc32.Update(sum, castagnoli, head[8:recordHeaderSize])
	return crc32.Update(sum, castagnoli, payload)
}

// Append writes a transaction to the log and returns its position. The
// transaction is durable once Sync has returned nil for that position.
func (l *Log) Append(txid uint64, ops []Op) (int64, error) {
	size := recordHeaderSize
	for _, op := range ops {
		size += 1 + 2*binary.MaxVarintLen64 + len(op.Key) + len(op.Value)
		if size > maxRecord {
			return 0, ErrTooLarge
		}
	}
	record := make([]byte, recordHeaderSize, size)
	for _, op := range ops {
		record = appendOp(record, op)
	}
	binary.LittleEndian.PutUint32(record, uint32(len(record)-recordHeaderSize))
	binary.LittleEndian.PutUint64(record[8:], txid)
	binary.LittleEndian.PutUint32(record[4:], recordChecksum(record, record[recordHeaderSize:]))
	if _, err := l.file.WriteAt(record, l.end.Load()); err != nil {
		return 0, err
	}
	l.end.Add(int64(len(record)))
	return l.written.Add(int64(len(record))), nil
}

const (
	opSet    = 1
	opDelete = 2
)

func appendOp(buf []byte, op Op) []byte {
	if op.Deleted {
		buf = append(buf, opDelete)
		buf = binary.AppendUvarint(buf, uint64(len(op.Key)))
		return append(buf, op.Key...)
	}
	buf = append(buf, opSet)
	buf = binary.AppendUvarint(buf, uint64(len(op.Key)))
	buf = append(buf, op.Key...)
	buf = binary.AppendUvarint(buf, uint64(len(op.Value)))
	return append(buf, op.Value...)
}

func decodeOps(data []byte) ([]Op, error) {
	var ops []Op
	field := func() ([]byte, bool) {
		n, size := binary.Uvarint(data)
		if size <= 0 || n > uint64(len(data)-size) {
			return nil, false
		}
		value := data[size : size+int(n)]
		data = data[size+int(n):]
		return value, true
	}
	for len(data) > 0 {
		kind := data[0]
		data = data[1:]
		op := Op{Deleted: kind == opDelete}
		var ok bool
		if op.Key, ok = field(); ok && kind == opSet {
			op.Value, ok = field()
		}
		if !ok || (kind != opSet && kind != opDelete) {
			return nil, fmt.Errorf("%w: damaged operation", ErrCorrupt)
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// Sync makes everything up to pos durable. This is where group commit happens:
// while one goroutine syncs, others append their records and queue up here. The
// next one to get the lock syncs for all of them, and the rest find their
// position already covered.
func (l *Log) Sync(pos int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failed != nil {
		return l.failed
	}
	if pos <= l.synced {
		return nil
	}
	target := l.written.Load()
	if err := l.fsync(); err != nil {
		// The kernel may have dropped the data, so a second try could succeed
		// without it. See Pager.Commit.
		l.failed = err
		return err
	}
	l.synced = target
	return nil
}

// Reset empties the log after a checkpoint has made its contents redundant.
func (l *Log) Reset() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failed != nil {
		return l.failed
	}
	if l.end.Load() > headerSize {
		if err := l.file.Truncate(headerSize); err != nil {
			l.failed = err
			return err
		}
		// Sync before anything is appended. Otherwise the disk could end up
		// with new records in front of leftovers from before.
		if err := l.fsync(); err != nil {
			l.failed = err
			return err
		}
	}
	l.end.Store(headerSize)
	l.synced = l.written.Load()
	return nil
}

// Size returns the size of the log file in bytes.
func (l *Log) Size() int64 { return l.end.Load() }

// Empty reports whether the log holds no records.
func (l *Log) Empty() bool { return l.end.Load() <= headerSize }

// Syncs returns how many times the log file was synced.
func (l *Log) Syncs() int64 { return l.syncs.Load() }

// Close closes the file.
func (l *Log) Close() error { return l.file.Close() }
