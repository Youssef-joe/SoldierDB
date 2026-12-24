package db

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/btree"
	"github.com/Youssef-joe/SoldierDB/engine/pager"
	"github.com/Youssef-joe/SoldierDB/internal/faultfile"
)

const (
	crashSeed     = 20261223
	crashCommits  = 30
	shuffledDisks = 8
)

type change struct {
	key    string
	value  []byte
	delete bool
}

// crashWorkload returns a fixed list of transactions and the full contents of
// the database after each one. states[0] is the empty database.
func crashWorkload() (txs [][]change, states []map[string][]byte) {
	rng := rand.New(rand.NewSource(crashSeed))
	state := map[string][]byte{}
	states = append(states, maps.Clone(state))
	for range crashCommits {
		var tx []change
		for range 1 + rng.Intn(6) {
			c := change{key: fmt.Sprintf("key-%02d", rng.Intn(40))}
			if rng.Intn(4) == 0 {
				c.delete = true
				delete(state, c.key)
			} else {
				size := rng.Intn(200)
				if rng.Intn(3) == 0 {
					size = btree.MaxInlineValue - 100 + 40*size // from just inline to three overflow pages
				}
				c.value = bytes.Repeat([]byte{byte('a' + rng.Intn(26))}, size)
				state[c.key] = c.value
			}
			tx = append(tx, c)
		}
		txs = append(txs, tx)
		states = append(states, maps.Clone(state))
	}
	return txs, states
}

// runWorkload applies the transactions until one fails. It returns how many
// commits were acknowledged, or -1 when the database did not even open.
func runWorkload(f *faultfile.File, txs [][]change, opts Options) (acknowledged int, err error) {
	if opts.WAL {
		opts.WALFile = f.Attach(nil)
	}
	database, err := OpenFile(f, opts)
	if err != nil {
		return -1, err
	}
	for i, tx := range txs {
		if err := applyChanges(database, tx); err != nil {
			return i, err
		}
	}
	return len(txs), nil
}

func applyChanges(database *DB, changes []change) error {
	return database.Update(func(tx *Tx) error {
		for _, c := range changes {
			if c.delete {
				tx.Delete([]byte(c.key))
			} else if err := tx.Set([]byte(c.key), c.value); err != nil {
				return err
			}
		}
		return nil
	})
}

// contents reads the whole database. A damaged tree can make the engine panic,
// which is reported as an error.
func contents(database *DB) (got map[string][]byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	got = map[string][]byte{}
	last := ""
	err = database.Scan(nil, nil, func(key, value []byte) bool {
		if len(got) > 0 && string(key) <= last {
			err = fmt.Errorf("key %q after %q", key, last)
			return false
		}
		last = string(key)
		got[last] = bytes.Clone(value)
		return true
	})
	return got, err
}

// checkDisk reopens a disk left by a crash. It must hold exactly the last
// acknowledged state or the one whose commit was in flight, and it must accept
// a further commit that survives another reopen.
func checkDisk(disk []byte, states []map[string][]byte, acknowledged int) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	f := faultfile.New(disk)
	database, err := OpenFile(f, Options{})
	if err != nil {
		return fmt.Errorf("reopen: %w", err)
	}
	got, err := contents(database)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	oldest := max(acknowledged, 0)
	newest := min(acknowledged+1, len(states)-1)
	if !sameContents(got, states[oldest]) && !sameContents(got, states[newest]) {
		return fmt.Errorf("contents match neither commit %d nor %d", oldest, newest)
	}

	got["after-crash"] = []byte("written")
	if err := database.Set([]byte("after-crash"), []byte("written")); err != nil {
		return fmt.Errorf("write after recovery: %w", err)
	}
	database, err = OpenFile(faultfile.New(f.Synced()), Options{})
	if err != nil {
		return fmt.Errorf("second reopen: %w", err)
	}
	again, err := contents(database)
	if err != nil {
		return fmt.Errorf("second read: %w", err)
	}
	if !sameContents(again, got) {
		return errors.New("a commit after recovery changed other keys or was lost")
	}
	return nil
}

func sameContents(a, b map[string][]byte) bool {
	return maps.EqualFunc(a, b, bytes.Equal)
}

type disk struct {
	name string
	data []byte
}

func possibleDisks(f *faultfile.File, rng *rand.Rand) []disk {
	disks := []disk{
		{"nothing since the last sync", f.Synced()},
		{"every write", f.Written()},
	}
	for i := range shuffledDisks {
		disks = append(disks, disk{fmt.Sprintf("shuffled %d", i), f.Shuffled(rng)})
	}
	return disks
}

// sweep crashes the workload at every write, truncate and sync and checks every
// possible disk. It returns the number of disks checked and the failures.
func sweep(t *testing.T, opts Options) (checked int, failures []string) {
	t.Helper()
	txs, states := crashWorkload()
	dry := faultfile.New(nil)
	if n, err := runWorkload(dry, txs, opts); err != nil || n != len(txs) {
		t.Fatalf("run without a crash: %d commits, %v", n, err)
	}
	rng := rand.New(rand.NewSource(crashSeed))
	for at := 1; at <= dry.Calls(); at++ {
		f := faultfile.New(nil)
		f.CrashAt = at
		acknowledged, err := runWorkload(f, txs, opts)
		if !errors.Is(err, faultfile.ErrCrashed) {
			t.Fatalf("crash at call %d: got %v", at, err)
		}
		for _, d := range possibleDisks(f, rng) {
			checked++
			if err := checkDisk(d.data, states, acknowledged); err != nil {
				failures = append(failures, fmt.Sprintf("crash at call %d of %d, %d commits acknowledged, disk with %s: %v",
					at, dry.Calls(), acknowledged, d.name, err))
			}
		}
	}
	t.Logf("%d crash points, %d disks, %d failures", dry.Calls(), checked, len(failures))
	return checked, failures
}

func TestCrashAtEveryCallRecovers(t *testing.T) {
	_, failures := sweep(t, Options{})
	for i, failure := range failures {
		if i == 5 {
			t.Fatalf("and %d more", len(failures)-i)
		}
		t.Error(failure)
	}
}

// The sweep is only worth something if it notices a missing fsync, which
// killing the process cannot show.
func TestCrashSweepNoticesMissingSync(t *testing.T) {
	if _, failures := sweep(t, Options{NoSync: true}); len(failures) == 0 {
		t.Fatal("the sweep passed with fsync switched off, so it does not test fsync")
	}
}

// A failed call is not a crash: the process lives on and may try again. The
// handle must either keep working or refuse, and whatever it acknowledges must
// survive a crash right afterwards.
func TestFailureAtEveryCallNeverLosesAcknowledgedCommits(t *testing.T) {
	txs, states := crashWorkload()
	dry := faultfile.New(nil)
	if _, err := runWorkload(dry, txs, Options{}); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(crashSeed))
	refused := 0
	for at := 1; at <= dry.Calls(); at++ {
		f := faultfile.New(nil)
		f.FailAt = at
		database, err := OpenFile(f, Options{})
		if err != nil {
			continue // failed while creating the file; nothing was acknowledged
		}
		acknowledged := 0
		for i, tx := range txs {
			err := applyChanges(database, tx)
			if errors.Is(err, faultfile.ErrInjected) && !errors.Is(err, pager.ErrFailed) {
				err = applyChanges(database, tx) // retry once, as a caller would
			}
			if errors.Is(err, pager.ErrFailed) {
				refused++
				break
			}
			if err != nil {
				t.Fatalf("failure at call %d, commit %d: %v", at, i+1, err)
			}
			acknowledged = i + 1
		}
		for _, d := range possibleDisks(f, rng) {
			if err := checkDisk(d.data, states, acknowledged); err != nil {
				t.Fatalf("failure at call %d, %d commits acknowledged, disk with %s: %v", at, acknowledged, d.name, err)
			}
		}
	}
	if refused == 0 {
		t.Fatal("no failed sync made the handle refuse writes")
	}
}

// The case the refusal exists for. The meta page of commit 2 reaches the disk
// but its sync reports an error. Without the refusal, commit 3 would reuse pages
// that this meta page references.
func TestHandleRefusesWritesAfterFailedMetaSync(t *testing.T) {
	f := faultfile.New(nil)
	database, err := OpenFile(f, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Set([]byte("k"), []byte("one")); err != nil {
		t.Fatal(err)
	}
	probe := faultfile.New(f.Synced())
	other, err := OpenFile(probe, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Set([]byte("k"), []byte("two")); err != nil {
		t.Fatal(err)
	}
	f.FailAt = f.Calls() + probe.Calls() // the last call of a commit is the meta sync
	if err := database.Set([]byte("k"), []byte("two")); !errors.Is(err, faultfile.ErrInjected) {
		t.Fatalf("commit with a failing meta sync: %v", err)
	}
	if err := database.Set([]byte("k"), []byte("three")); !errors.Is(err, pager.ErrFailed) {
		t.Fatalf("next commit: got %v, want ErrFailed", err)
	}
	if got, err := database.Get([]byte("k")); err != nil || string(got) != "one" {
		t.Fatalf("reads must still see the last acknowledged commit: %q, %v", got, err)
	}
}
