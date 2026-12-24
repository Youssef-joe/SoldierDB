package db

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func forEachMode(t *testing.T, run func(t *testing.T, database *DB)) {
	for name, opts := range map[string]Options{
		"shadow": {NoSync: true},
		"wal":    {NoSync: true, WAL: true, CheckpointBytes: 32 << 10},
	} {
		t.Run(name, func(t *testing.T) {
			database, err := OpenWithOptions(t.TempDir()+"/test.db", opts)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			run(t, database)
			if problems, err := database.Check(); err != nil || len(problems) > 0 {
				t.Errorf("integrity check: %v %v", problems, err)
			}
		})
	}
}

// A reader keeps its version while writers go on, and holds back only the pages
// it can reach.
func TestSnapshotSurvivesLaterCommits(t *testing.T) {
	forEachMode(t, func(t *testing.T, database *DB) {
		fill := func(round int) {
			err := database.Update(func(tx *Tx) error {
				for i := range 300 {
					if err := tx.Set(fmt.Appendf(nil, "k%03d", i), fmt.Appendf(nil, "round %d", round)); err != nil {
						return err
					}
				}
				return tx.Set([]byte("big"), bytes.Repeat([]byte{byte(round)}, 20000))
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		fill(0)
		reader, err := database.Begin(false)
		if err != nil {
			t.Fatal(err)
		}
		for round := 1; round <= 30; round++ {
			fill(round)
		}
		seen := 0
		err = reader.Scan([]byte("k"), nil, func(key, value []byte) bool {
			if string(value) != "round 0" {
				t.Fatalf("%s = %q in the old snapshot", key, value)
			}
			seen++
			return true
		})
		if err != nil || seen != 300 {
			t.Fatalf("scanned %d keys, %v", seen, err)
		}
		if big, err := reader.Get([]byte("big")); err != nil || !bytes.Equal(big, make([]byte, 20000)) {
			t.Fatalf("the large value changed under the reader: %v", err)
		}
		held := database.Stats().Pages
		reader.Rollback()
		for round := 31; round <= 60; round++ {
			fill(round)
		}
		if after := database.Stats().Pages; after > held+held/4 {
			t.Errorf("the file grew from %d to %d pages after the reader left", held, after)
		}
	})
}

// Writers move money between accounts, readers check that the sum never
// changes. Run with -race.
func TestReadersNextToWriters(t *testing.T) {
	forEachMode(t, func(t *testing.T, database *DB) {
		const accounts, total = 200, 200 * 100
		key := func(i int) []byte { return fmt.Appendf(nil, "acct-%04d", i) }
		read := func(tx *Tx, i int) (n int, err error) {
			value, err := tx.Get(key(i))
			if err == nil {
				_, err = fmt.Sscan(string(value), &n)
			}
			return n, err
		}
		if err := database.Update(func(tx *Tx) error {
			for i := range accounts {
				if err := tx.Set(key(i), []byte("100")); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var stop atomic.Bool
		var reads, commits, conflicts atomic.Int64
		var wg sync.WaitGroup
		for r := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					sum, n := 0, 0
					err := database.Scan([]byte("acct-"), []byte("acct-~"), func(_, value []byte) bool {
						var v int
						fmt.Sscan(string(value), &v)
						sum += v
						n++
						return true
					})
					if err != nil || n != accounts || sum != total {
						t.Errorf("reader %d: %d accounts, sum %d, %v", r, n, sum, err)
						return
					}
					reads.Add(1)
				}
			}()
		}
		for w := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := rand.New(rand.NewSource(int64(w)))
				for !stop.Load() {
					from, to := rng.Intn(accounts), rng.Intn(accounts)
					if from == to {
						continue
					}
					move := func(tx *Tx) error {
						a, err := read(tx, from)
						if err != nil {
							return err
						}
						b, err := read(tx, to)
						if err != nil {
							return err
						}
						return errors.Join(tx.Set(key(from), fmt.Append(nil, a-1)), tx.Set(key(to), fmt.Append(nil, b+1)))
					}
					update := database.UpdateConcurrent
					if w == 0 {
						update = database.Update
					}
					switch err := update(move); {
					case err == nil:
						commits.Add(1)
					case errors.Is(err, ErrConflict):
						conflicts.Add(1)
					default:
						t.Error(err)
						return
					}
				}
			}()
		}
		time.Sleep(700 * time.Millisecond)
		stop.Store(true)
		wg.Wait()
		t.Logf("%d scans, %d commits, %d gave up after conflicts", reads.Load(), commits.Load(), conflicts.Load())
		if reads.Load() == 0 || commits.Load() == 0 {
			t.Error("readers or writers made no progress")
		}
		if len(database.recent) != 0 || len(database.running) != 0 {
			t.Errorf("%d write sets and %d versions were not cleaned up", len(database.recent), len(database.running))
		}
	})
}

func begin(t *testing.T, database *DB, isolation Isolation) *Tx {
	t.Helper()
	tx, err := database.BeginConcurrent(isolation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tx.Rollback)
	return tx
}

func set(t *testing.T, tx *Tx, key, value string) {
	t.Helper()
	if err := tx.Set([]byte(key), []byte(value)); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, tx *Tx, key string) string {
	t.Helper()
	value, err := tx.Get([]byte(key))
	if err != nil && !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	return string(value)
}

func TestLostUpdateIsPrevented(t *testing.T) {
	for _, isolation := range []Isolation{Serializable, SnapshotIsolation} {
		database, _ := openTemp(t)
		mustSet(t, database, "n", "1")
		a, b := begin(t, database, isolation), begin(t, database, isolation)
		set(t, a, "n", get(t, a, "n")+"a")
		set(t, b, "n", get(t, b, "n")+"b")
		if err := a.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := b.Commit(); !errors.Is(err, ErrConflict) {
			t.Fatalf("isolation %d: second commit: %v, want ErrConflict", isolation, err)
		}
		if got, _ := database.Get([]byte("n")); string(got) != "1a" {
			t.Fatalf("n = %q", got)
		}
	}
}

// Two doctors are on call and each may leave if the other one stays. Under
// snapshot isolation both leave, because they write different keys.
func TestWriteSkew(t *testing.T) {
	for isolation, wantConflict := range map[Isolation]bool{Serializable: true, SnapshotIsolation: false} {
		database, _ := openTemp(t)
		mustSet(t, database, "alice", "on")
		mustSet(t, database, "bob", "on")
		a, b := begin(t, database, isolation), begin(t, database, isolation)
		if get(t, a, "bob") == "on" {
			set(t, a, "alice", "off")
		}
		if get(t, b, "alice") == "on" {
			set(t, b, "bob", "off")
		}
		if err := a.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := b.Commit(); errors.Is(err, ErrConflict) != wantConflict {
			t.Fatalf("isolation %d: second commit: %v, want conflict = %v", isolation, err, wantConflict)
		}
	}
}

// A key inserted into a range that was scanned is a conflict, one behind the
// point where the scan stopped is not.
func TestPhantom(t *testing.T) {
	for insert, wantConflict := range map[string]bool{"b": true, "e": false, "x": false} {
		database, _ := openTemp(t)
		for _, key := range []string{"a", "c", "d", "f"} {
			mustSet(t, database, key, "1")
		}
		tx := begin(t, database, Serializable)
		seen := 0
		if err := tx.Scan([]byte("a"), []byte("g"), func(_, _ []byte) bool { seen++; return seen < 3 }); err != nil {
			t.Fatal(err)
		}
		set(t, tx, "count", fmt.Sprint(seen))
		mustSet(t, database, insert, "new")
		if err := tx.Commit(); errors.Is(err, ErrConflict) != wantConflict {
			t.Errorf("insert of %q: %v, want conflict = %v", insert, err, wantConflict)
		}
	}
}

func TestDisjointConcurrentWritersBothCommit(t *testing.T) {
	database, _ := openTemp(t)
	a, b := begin(t, database, Serializable), begin(t, database, Serializable)
	set(t, a, "a", "1")
	set(t, b, "b", "2")
	if err := errors.Join(a.Commit(), b.Commit()); err != nil {
		t.Fatal(err)
	}
	if got := allKeys(t, database); fmt.Sprint(got) != "[a b]" {
		t.Fatalf("keys = %v", got)
	}
}

func TestSavepoints(t *testing.T) {
	database, _ := openTemp(t)
	mustSet(t, database, "stored", "1")
	err := database.Update(func(tx *Tx) error {
		set(t, tx, "kept", "1")
		outer := tx.Savepoint()
		set(t, tx, "kept", "2")
		set(t, tx, "outer", "1")
		inner := tx.Savepoint()
		tx.Delete([]byte("stored"))
		set(t, tx, "kept", "3")
		set(t, tx, "inner", "1")
		tx.RollbackTo(inner)
		if get(t, tx, "stored") != "1" || get(t, tx, "kept") != "2" || get(t, tx, "inner") != "" {
			t.Error("the inner savepoint did not restore the state")
		}
		tx.Release(tx.Savepoint())
		tx.RollbackTo(outer)
		set(t, tx, "inner", "again")
		var keys []string
		if err := tx.Scan(nil, nil, func(key, value []byte) bool {
			keys = append(keys, string(key)+"="+string(value))
			return true
		}); err != nil {
			return err
		}
		if fmt.Sprint(keys) != "[inner=again kept=1 stored=1]" {
			t.Errorf("scan after rollback: %v", keys)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := allKeys(t, database); fmt.Sprint(got) != "[inner kept stored]" {
		t.Fatalf("keys = %v", got)
	}
}

func TestCloseWaitsForReaders(t *testing.T) {
	database, _ := openTemp(t)
	mustSet(t, database, "k", "v")
	tx, err := database.Begin(false)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error)
	go func() { closed <- database.Close() }()
	time.Sleep(20 * time.Millisecond)
	if got := get(t, tx, "k"); got != "v" {
		t.Fatalf("got %q while closing", got)
	}
	select {
	case <-closed:
		t.Fatal("Close did not wait for the reader")
	default:
	}
	tx.Rollback()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if _, err := database.Begin(false); !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v, want ErrClosed", err)
	}
}

func allKeys(t *testing.T, database *DB) []string {
	t.Helper()
	pairs, err := database.Pairs(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, len(pairs))
	for i, pair := range pairs {
		keys[i] = pair.Key
	}
	return keys
}
