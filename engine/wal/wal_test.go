package wal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
)

// memFile is a File in memory.
type memFile struct{ data []byte }

func (f *memFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *memFile) WriteAt(p []byte, off int64) (int, error) {
	if need := int(off) + len(p); need > len(f.data) {
		f.data = append(f.data, make([]byte, need-len(f.data))...)
	}
	return copy(f.data[off:], p), nil
}

func (f *memFile) Truncate(size int64) error { f.data = f.data[:size]; return nil }
func (f *memFile) Sync() error               { return nil }
func (f *memFile) Size() (int64, error)      { return int64(len(f.data)), nil }
func (f *memFile) Close() error              { return nil }

// sample returns a log with the transactions 1 to 3.
func sample(t testing.TB) []byte {
	f := &memFile{}
	l, err := Open(f, false)
	if err != nil {
		t.Fatal(err)
	}
	for id := uint64(1); id <= 3; id++ {
		if _, err := l.Append(id, []Op{{Key: []byte("a"), Value: bytes.Repeat([]byte{byte(id)}, int(id)*10)}, {Key: []byte("b"), Deleted: true}}); err != nil {
			t.Fatal(err)
		}
	}
	return f.data
}

// replay opens a log and returns the transactions after last as text.
func replay(data []byte, last uint64) ([]string, error) {
	l, err := Open(&memFile{data: bytes.Clone(data)}, false)
	if err != nil {
		return nil, err
	}
	var got []string
	_, err = l.Replay(last, func(id uint64, ops []Op) error {
		got = append(got, fmt.Sprint(id, len(ops), ops[0].Value))
		return nil
	})
	return got, err
}

func TestReplay(t *testing.T) {
	data := sample(t)
	all, err := replay(data, 0)
	if err != nil || len(all) != 3 {
		t.Fatalf("%v %v", all, err)
	}
	if got, err := replay(data, 2); err != nil || !slices.Equal(got, all[2:]) {
		t.Errorf("after transaction 2: %v %v", got, err)
	}
	// Transactions are missing between the database and the log.
	l, err := Open(&memFile{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(5, []Op{{Key: []byte("a")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Replay(1, func(uint64, []Op) error { return nil }); !errors.Is(err, ErrCorrupt) {
		t.Errorf("gap: %v", err)
	}
}

// TestEveryTornTail cuts the log at every length and flips every byte. What is
// replayed must always be a prefix of what was written.
func TestEveryTornTail(t *testing.T) {
	data := sample(t)
	all, err := replay(data, 0)
	if err != nil {
		t.Fatal(err)
	}
	check := func(what string, damaged []byte) {
		t.Helper()
		got, err := replay(damaged, 0)
		if err != nil {
			if !errors.Is(err, ErrCorrupt) {
				t.Errorf("%s: %v", what, err)
			}
			return
		}
		if len(got) > len(all) || !slices.Equal(got, all[:len(got)]) {
			t.Errorf("%s: replayed %v", what, got)
		}
	}
	for n := range data {
		check(fmt.Sprint("cut at ", n), data[:n])
		flipped := bytes.Clone(data)
		flipped[n] ^= 0x10
		check(fmt.Sprint("flip at ", n), flipped)
	}
}

// FuzzReplay checks that no file crashes recovery, and that the log accepts new
// records after whatever it recovered.
func FuzzReplay(f *testing.F) {
	f.Add(sample(f))
	f.Add([]byte{})
	f.Add(append(bytes.Clone(header[:]), 0xff, 0xff, 0xff, 0x7f))
	f.Fuzz(func(t *testing.T, data []byte) {
		l, err := Open(&memFile{data: bytes.Clone(data)}, false)
		if err != nil {
			return
		}
		last := uint64(0)
		if _, err := l.Replay(0, func(id uint64, _ []Op) error { last = id; return nil }); err != nil {
			return
		}
		if _, err := l.Append(last+1, []Op{{Key: []byte("k"), Value: []byte("v")}}); err != nil {
			t.Fatal(err)
		}
		found := false
		if _, err := l.Replay(last, func(id uint64, ops []Op) error { found = id == last+1 && len(ops) == 1; return nil }); err != nil || !found {
			t.Fatalf("the new record was not found: %v", err)
		}
	})
}
