package db

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/btree"
	"github.com/Youssef-joe/SoldierDB/engine/pager"
	"github.com/Youssef-joe/SoldierDB/internal/faultfile"
)

func mustCheck(t *testing.T, database *DB) {
	t.Helper()
	problems, err := database.Check()
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range problems {
		t.Errorf("integrity check: %s", problem)
	}
}

// One transaction must not leave the file full of its own intermediate pages.
func TestLargeTransactionLeavesASmallFile(t *testing.T) {
	database, _ := openTemp(t)
	if err := database.Update(func(tx *Tx) error {
		for i := range 1000 {
			if err := tx.Set(fmt.Appendf(nil, "acct-%04d", i), make([]byte, 8)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mustCheck(t, database)
	// About 32 bytes per entry in half-full pages.
	if pages := database.Stats().Pages; pages > 25 {
		t.Errorf("%d pages for 1000 small keys", pages)
	}
}

func TestFlippedByteIsDetected(t *testing.T) {
	f := faultfile.New(nil)
	database, err := OpenFile(f, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 300 {
		mustSet(t, database, fmt.Sprintf("key-%03d", i), fmt.Sprintf("value %d", i))
	}
	mustSet(t, database, "large", string(bytes.Repeat([]byte("x"), 10000)))
	want, err := contents(database)
	if err != nil {
		t.Fatal(err)
	}
	inUse := map[uint64]bool{}
	btree.New(database.pager.Root(), database.pager.Get, nil, nil).Pages(func(n uint64) { inUse[n] = true })

	rng := rand.New(rand.NewSource(1))
	for pageNo := range inUse {
		disk := f.Synced()
		disk[int(pageNo)*pager.PageSize+rng.Intn(pager.PageSize)] ^= 1 << rng.Intn(8)
		damaged, err := OpenFile(faultfile.New(disk), Options{})
		if err != nil {
			t.Fatalf("page %d: open: %v", pageNo, err)
		}
		err = damaged.Scan(nil, nil, func(key, value []byte) bool {
			if !bytes.Equal(want[string(key)], value) {
				t.Errorf("page %d: wrong value for %s", pageNo, key)
			}
			return true
		})
		var pageErr *pager.PageError
		if !errors.Is(err, pager.ErrCorrupt) || !errors.As(err, &pageErr) || pageErr.Page != pageNo {
			t.Errorf("page %d: scan returned %v", pageNo, err)
		}
		if problems, _ := damaged.Check(); len(problems) == 0 {
			t.Errorf("page %d: the integrity check found nothing", pageNo)
		}
	}
	mustCheck(t, database)
}

func TestVacuumShrinksTheFile(t *testing.T) {
	forEachMode(t, func(t *testing.T, database *DB) {
		rng := rand.New(rand.NewSource(1))
		for i := range 60 {
			if err := database.Update(func(tx *Tx) error {
				for j := range 50 {
					size := 100
					if j == 0 {
						size = 15000
					}
					if err := tx.Set(fmt.Appendf(nil, "%08x-%d-%d", rng.Uint32(), i, j), make([]byte, size)); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		keys := allKeys(t, database)
		if err := database.Update(func(tx *Tx) error {
			for i, key := range keys {
				if i%10 != 0 {
					tx.Delete([]byte(key))
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		want, err := contents(database)
		if err != nil {
			t.Fatal(err)
		}
		result, err := database.Vacuum()
		if err != nil {
			t.Fatal(err)
		}
		stats := database.Stats()
		info, err := os.Stat(database.pager.Path())
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%d -> %d pages, %d free", result.PagesBefore, result.PagesAfter, stats.FreePages)
		if info.Size() != int64(result.PagesAfter)*pager.PageSize {
			t.Errorf("the file has %d bytes, %d pages expected", info.Size(), result.PagesAfter)
		}
		if live := int(stats.Pages) - stats.FreePages; stats.FreePages > 5+live/10 {
			t.Errorf("%d of %d pages are still free", stats.FreePages, stats.Pages)
		}
		got, err := contents(database)
		if err != nil || !sameContents(got, want) {
			t.Errorf("the contents changed: %v", err)
		}
	})
}

// sweepOperation crashes run at every call and checks that the database then
// holds the same contents as before.
func sweepOperation(t *testing.T, start []byte, run func(f *faultfile.File) error) {
	t.Helper()
	dry := faultfile.New(start)
	if err := run(dry); err != nil {
		t.Fatal(err)
	}
	reference, err := OpenFile(faultfile.New(dry.Synced()), Options{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := contents(reference)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d crash points, %d keys", dry.Calls(), len(want))
	rng := rand.New(rand.NewSource(1))
	for at := 1; at <= dry.Calls(); at++ {
		f := faultfile.New(start)
		f.CrashAt = at
		if err := run(f); !errors.Is(err, faultfile.ErrCrashed) {
			t.Fatalf("crash at call %d: %v", at, err)
		}
		for _, d := range possibleDisks(f, rng)[:5] {
			database, err := OpenFile(faultfile.New(d.data), Options{})
			if err != nil {
				t.Fatalf("crash at call %d, disk with %s: %v", at, d.name, err)
			}
			mustCheck(t, database)
			if got, err := contents(database); err != nil || !sameContents(got, want) {
				t.Fatalf("crash at call %d, disk with %s: contents changed, %v", at, d.name, err)
			}
		}
	}
}

func TestVacuumSurvivesACrash(t *testing.T) {
	f := faultfile.New(nil)
	database, err := OpenFile(f, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		mustSet(t, database, fmt.Sprintf("%02d", i), string(bytes.Repeat([]byte{byte(i)}, 100*i)))
	}
	for i := range 40 {
		if _, err := database.Delete(fmt.Appendf(nil, "%02d", i)); err != nil {
			t.Fatal(err)
		}
	}
	sweepOperation(t, f.Synced(), func(f *faultfile.File) error {
		database, err := OpenFile(f, Options{})
		if err != nil {
			return err
		}
		_, err = database.Vacuum()
		return err
	})
}

// oldFile returns a database written by the code before format 2.
func oldFile(t *testing.T) []byte {
	t.Helper()
	f, err := os.Open("testdata/format-v1.db.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestUpgradeFromFormat1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	if err := os.WriteFile(path, oldFile(t), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		database, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		mustCheck(t, database)
		if format := database.Stats().Format; format != pager.FormatVersion {
			t.Errorf("format %d after the upgrade", format)
		}
		// 3 schemas, 100 users, 12 notes, 3 points
		if got := allKeys(t, database); len(got) != 118 {
			t.Errorf("%d keys, want 118", len(got))
		}
		database.Close()
	}
	// Neither meta page may be readable for a program that knows format 1 only.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for slot := range 2 {
		if version := binary.LittleEndian.Uint32(data[slot*pager.PageSize+4:]); version != pager.FormatVersion {
			t.Errorf("meta page %d still has format %d", slot, version)
		}
	}
}

func TestUpgradeSurvivesACrash(t *testing.T) {
	sweepOperation(t, oldFile(t), func(f *faultfile.File) error {
		_, err := OpenFile(f, Options{})
		return err
	})
}

func TestNewerFormatIsRefused(t *testing.T) {
	f := faultfile.New(nil)
	database, err := OpenFile(f, Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustSet(t, database, "k", "v")
	disk := f.Synced()
	meta := disk[pager.PageSize:]
	binary.LittleEndian.PutUint32(meta[4:], pager.FormatVersion+1)
	binary.LittleEndian.PutUint32(meta[40:], crc32.ChecksumIEEE(meta[:40]))
	if _, err := OpenFile(faultfile.New(disk), Options{}); !errors.Is(err, pager.ErrNewerFormat) {
		t.Fatalf("got %v, want ErrNewerFormat", err)
	}
}
