// Package faultfile provides an in-memory file that crashes or fails at a
// chosen write, truncate or sync, and shows what a disk could hold afterwards.
//
// Writes go to a volatile cache first, as they do in a kernel. Only a sync
// makes them durable. After a crash the disk may hold any subset of the writes
// since the last sync, in any order, and any of them may be torn at a sector
// boundary.
package faultfile

import (
	"errors"
	"io"
	"math/rand"
)

// SectorSize is the unit a disk writes atomically.
const SectorSize = 512

var (
	// ErrCrashed is returned by the call that crashes and every call after it.
	ErrCrashed = errors.New("faultfile: crashed")
	// ErrInjected is returned by a call chosen with FailAt.
	ErrInjected = errors.New("faultfile: injected failure")
)

type op struct {
	truncate bool
	offset   int64
	data     []byte
}

// File is an in-memory file. It is not safe for concurrent use.
type File struct {
	// CrashAt is the number of the write, truncate or sync that crashes,
	// counted from 1. Zero never crashes.
	CrashAt int
	// FailAt is the number of the call that returns ErrInjected without taking
	// effect. The file keeps working afterwards. Zero never fails.
	FailAt int

	durable []byte
	visible []byte
	pending []op
	calls   int
	crashed bool
	leader  *File
}

// Attach returns a second file on the same machine. The two share one count of
// calls and crash together; CrashAt and FailAt are set on f.
func (f *File) Attach(data []byte) *File {
	other := New(data)
	other.leader = f
	return other
}

// New returns a file that already holds data durably.
func New(data []byte) *File {
	return &File{durable: clone(data), visible: clone(data)}
}

// Calls returns how many writes, truncates and syncs were made.
func (f *File) Calls() int { return f.calls }

// step counts a call and reports the fault chosen for it.
func (f *File) step() error {
	if f.leader != nil {
		return f.leader.step()
	}
	if f.crashed {
		return ErrCrashed
	}
	f.calls++
	switch f.calls {
	case f.CrashAt:
		f.crashed = true
		return ErrCrashed
	case f.FailAt:
		return ErrInjected
	}
	return nil
}

// down reports whether the machine has crashed.
func (f *File) down() bool {
	if f.leader != nil {
		return f.leader.down()
	}
	return f.crashed
}

// ReadAt reads what the process sees, synced or not.
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	if f.down() {
		return 0, ErrCrashed
	}
	if off >= int64(len(f.visible)) {
		return 0, io.EOF
	}
	n := copy(p, f.visible[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// WriteAt writes to the volatile cache. A write that crashes may still reach
// the disk, in full, in part or not at all, so it stays pending.
func (f *File) WriteAt(p []byte, off int64) (int, error) {
	return len(p), f.apply(op{offset: off, data: clone(p)})
}

// Truncate changes the size in the volatile cache.
func (f *File) Truncate(size int64) error {
	return f.apply(op{truncate: true, offset: size})
}

func (f *File) apply(o op) error {
	alive := !f.down()
	err := f.step()
	if err == nil || (errors.Is(err, ErrCrashed) && alive) {
		f.pending = append(f.pending, o)
		f.visible = o.apply(f.visible)
	}
	return err
}

// Sync makes every pending write durable. A sync that crashes or fails makes no
// promise: its writes stay pending.
func (f *File) Sync() error {
	if err := f.step(); err != nil {
		return err
	}
	f.durable = clone(f.visible)
	f.pending = nil
	return nil
}

// Size returns the size the process sees.
func (f *File) Size() (int64, error) {
	if f.down() {
		return 0, ErrCrashed
	}
	return int64(len(f.visible)), nil
}

// Close does nothing. In particular it does not sync.
func (f *File) Close() error { return nil }

// Synced returns the disk when nothing since the last sync reached it.
func (f *File) Synced() []byte { return clone(f.durable) }

// Written returns the disk when every write reached it. This is also what
// survives a killed process, because the kernel keeps the cache.
func (f *File) Written() []byte { return clone(f.visible) }

// Shuffled returns the disk when a random subset of the pending writes reached
// it in random order, some of them torn.
func (f *File) Shuffled(rng *rand.Rand) []byte {
	disk := clone(f.durable)
	for _, i := range rng.Perm(len(f.pending)) {
		o := f.pending[i]
		switch rng.Intn(3) {
		case 0: // lost
		case 1:
			disk = o.apply(disk)
		case 2:
			disk = o.tear(disk, rng)
		}
	}
	return disk
}

func (o op) apply(disk []byte) []byte {
	if o.truncate {
		return resize(disk, int(o.offset))
	}
	if end := int(o.offset) + len(o.data); end > len(disk) {
		disk = resize(disk, end)
	}
	copy(disk[o.offset:], o.data)
	return disk
}

// tear lands a random subset of the write's sectors.
func (o op) tear(disk []byte, rng *rand.Rand) []byte {
	if o.truncate {
		return disk
	}
	for start := 0; start < len(o.data); start += SectorSize {
		if rng.Intn(2) == 0 {
			continue
		}
		end := min(start+SectorSize, len(o.data))
		disk = op{offset: o.offset + int64(start), data: o.data[start:end]}.apply(disk)
	}
	return disk
}

func resize(b []byte, size int) []byte {
	if size <= len(b) {
		return b[:size]
	}
	return append(b, make([]byte, size-len(b))...)
}

func clone(b []byte) []byte { return append([]byte(nil), b...) }
