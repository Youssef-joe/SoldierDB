package db

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/pager"
	"github.com/Youssef-joe/SoldierDB/internal/faultfile"
)

// walOptions checkpoints often enough that a crash sweep covers checkpoints.
var walOptions = Options{CheckpointBytes: 12 << 10}

// openPair opens a database and its log on the same simulated machine.
func openPair(main, log *faultfile.File) (*DB, error) {
	opts := walOptions
	opts.WALFile = log
	return OpenFile(main, opts)
}

func runWALWorkload(main, log *faultfile.File, txs [][]change) (acknowledged int, err error) {
	database, err := openPair(main, log)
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

// checkWALDisks recovers from what the two files could look like after a crash.
func checkWALDisks(main, log []byte, states []map[string][]byte, acknowledged int) error {
	mainFile := faultfile.New(main)
	logFile := mainFile.Attach(log)
	database, err := openPair(mainFile, logFile)
	if err != nil {
		return fmt.Errorf("reopen: %w", err)
	}
	if problems, err := database.Check(); err != nil || len(problems) > 0 {
		return fmt.Errorf("integrity check: %v %v", problems, err)
	}
	got, err := contents(database)
	if err != nil {
		return err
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
	mainFile = faultfile.New(mainFile.Synced())
	database, err = openPair(mainFile, mainFile.Attach(logFile.Synced()))
	if err != nil {
		return fmt.Errorf("second reopen: %w", err)
	}
	again, err := contents(database)
	if err != nil {
		return err
	}
	if !sameContents(again, got) {
		return errors.New("a commit after recovery changed other keys or was lost")
	}
	return nil
}

// The same sweep as for shadow paging, over the calls to both files.
func TestWALCrashAtEveryCallRecovers(t *testing.T) {
	txs, states := crashWorkload()
	dry := faultfile.New(nil)
	if _, err := runWALWorkload(dry, dry.Attach(nil), txs); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d crash points", dry.Calls())
	for at := 1; at <= dry.Calls(); at++ {
		rng := rand.New(rand.NewSource(int64(at)))
		main := faultfile.New(nil)
		main.CrashAt = at
		log := main.Attach(nil)
		acknowledged, err := runWALWorkload(main, log, txs)
		if !errors.Is(err, faultfile.ErrCrashed) {
			t.Fatalf("crash at call %d: got %v", at, err)
		}
		for _, m := range possibleDisks(main, rng) {
			for _, l := range possibleDisks(log, rng)[:4] {
				if err := checkWALDisks(m.data, l.data, states, acknowledged); err != nil {
					t.Fatalf("crash at call %d of %d, %d commits acknowledged, file with %s, log with %s: %v",
						at, dry.Calls(), acknowledged, m.name, l.name, err)
				}
			}
		}
	}
}

func TestWALFailureAtEveryCallNeverLosesAcknowledgedCommits(t *testing.T) {
	txs, states := crashWorkload()
	dry := faultfile.New(nil)
	if _, err := runWALWorkload(dry, dry.Attach(nil), txs); err != nil {
		t.Fatal(err)
	}
	for at := 1; at <= dry.Calls(); at++ {
		main := faultfile.New(nil)
		main.FailAt = at
		log := main.Attach(nil)
		database, err := openPair(main, log)
		if err != nil {
			continue
		}
		acknowledged := 0
		for i, tx := range txs {
			err := applyChanges(database, tx)
			if errors.Is(err, pager.ErrFailed) || errors.Is(err, faultfile.ErrInjected) {
				if err := applyChanges(database, tx); err == nil {
					t.Fatalf("failure at call %d: a write after a failed log write was accepted", at)
				}
				break
			}
			if err != nil {
				t.Fatalf("failure at call %d, commit %d: %v", at, i+1, err)
			}
			acknowledged = i + 1
		}
		if err := checkWALDisks(main.Synced(), log.Synced(), states, acknowledged); err != nil {
			t.Fatalf("failure at call %d, %d commits acknowledged: %v", at, acknowledged, err)
		}
	}
}

func TestWALIsRecoveredWithoutTheOption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal.db")
	database, err := OpenWithOptions(path, Options{WAL: true, NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		mustSet(t, database, fmt.Sprintf("k%02d", i), "v")
	}
	// Take the files as a killed process would leave them.
	copyPath := filepath.Join(t.TempDir(), "copy.db")
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copyPath+suffix, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the log is still there after a clean close: %v", err)
	}
	for _, name := range []string{path, copyPath} {
		database, err := Open(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := allKeys(t, database); len(got) != 50 {
			t.Errorf("%d keys, want 50", len(got))
		}
		if _, err := os.Stat(name + "-wal"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the log is still there: %v", err)
		}
		database.Close()
	}
}

func TestGroupCommitSharesSyncs(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Windows runs one operation at a time on a file handle opened by
		// os.OpenFile. A write to the log waits for the running sync, so no
		// commit can join the next one. Commits are still durable.
		t.Skip("a sync blocks writes to the same file handle on Windows")
	}
	database, err := OpenWithOptions(filepath.Join(t.TempDir(), "group.db"), Options{WAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	const workers, each = 16, 15
	before := database.log.Syncs()
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if err := database.Set(fmt.Appendf(nil, "%d-%d", w, i), []byte("v")); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	syncs := database.log.Syncs() - before
	t.Logf("%d commits, %d syncs", workers*each, syncs)
	if syncs >= workers*each {
		t.Errorf("%d syncs for %d commits: none was shared", syncs, workers*each)
	}
}
