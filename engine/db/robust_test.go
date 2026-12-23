package db

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/pager"
)

// The case from issue #2: two small entries and one near the maximum size.
func TestLargeEntryNextToSmallOnes(t *testing.T) {
	database, _ := openTemp(t)
	big := bytes.Repeat([]byte("c"), 1000)
	for _, pair := range [][2][]byte{
		{[]byte("a"), bytes.Repeat([]byte("x"), 100)},
		{[]byte("b"), bytes.Repeat([]byte("y"), 100)},
		{big, bytes.Repeat([]byte("z"), 3000)},
		{[]byte("d"), []byte("1")},
	} {
		if err := database.Set(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
		if got, err := database.Get(pair[0]); err != nil || !bytes.Equal(got, pair[1]) {
			t.Fatalf("read back %d-byte key: %d bytes, %v", len(pair[0]), len(got), err)
		}
	}
}

func TestPanicInCallbackReleasesTheLock(t *testing.T) {
	database, _ := openTemp(t)
	mustPanic(t, func() { _ = database.View(func(*Tx) error { panic("view") }) })
	mustPanic(t, func() {
		_ = database.Update(func(tx *Tx) error {
			_ = tx.Set([]byte("k"), []byte("lost"))
			panic("update")
		})
	})
	if _, err := database.Get([]byte("k")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a write from the panicked transaction is visible: %v", err)
	}
	if err := database.Set([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
}

func TestTornTrailingPageIsIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "torn.db")
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Set([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(bytes.Repeat([]byte{0xab}, 1000)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if got, err := database.Get([]byte("k")); err != nil || string(got) != "v" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestForeignFileIsNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notes.txt")
	want := []byte("these are my notes, not a database")
	if err := os.WriteFile(path, want, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); !errors.Is(err, pager.ErrCorrupt) {
		t.Fatalf("got %v, want ErrCorrupt", err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, want) {
		t.Fatal("opening a foreign file changed it")
	}
}

func TestSecondHandleIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locked.db")
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); !errors.Is(err, pager.ErrLocked) {
		t.Fatalf("second handle: got %v, want ErrLocked", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := Open(path)
	if err != nil {
		t.Fatalf("after closing the first handle: %v", err)
	}
	second.Close()
}

func mustPanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected a panic")
		}
	}()
	fn()
}
