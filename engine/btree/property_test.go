package btree

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/kv"
)

// verify checks every invariant of the tree, and that the store holds the pages
// of the tree and no others.
func verify(t *testing.T, tree *Tree, pages *memPages) {
	t.Helper()
	used := map[uint64]bool{}
	checker := Checker{
		Read: func(n uint64) ([]byte, error) { return pages.get(n), nil },
		Use: func(n uint64) error {
			if used[n] {
				return errors.New("used twice")
			}
			if _, ok := pages.pages[n]; !ok {
				return errors.New("does not exist")
			}
			if size := len(pages.pages[n]); size > PageSize {
				return fmt.Errorf("has %d bytes", size)
			}
			used[n] = true
			return nil
		},
		Report: func(problem string) { t.Errorf("invariant broken: %s", problem) },
	}
	checker.Check(tree.Root())
	if len(used) != len(pages.pages) {
		t.Errorf("the tree uses %d pages, the store holds %d", len(used), len(pages.pages))
	}
	if t.Failed() {
		t.FailNow()
	}
}

func compare(t *testing.T, tree *Tree, oracle *kv.MemoryStore) {
	t.Helper()
	want := oracle.Scan("", "")
	i := 0
	tree.Scan(nil, nil, func(key, value []byte) bool {
		if i >= len(want) || string(key) != want[i].Key || !bytes.Equal(value, want[i].Value) {
			t.Fatalf("pair %d differs from the oracle", i)
		}
		i++
		return true
	})
	if i != len(want) {
		t.Fatalf("scanned %d pairs, want %d", i, len(want))
	}
}

// Random operations with sizes up to and beyond the limits, checked against a
// map after every single step.
func TestRandomOperationsKeepInvariants(t *testing.T) {
	for seed := int64(1); seed <= 12; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			pages := newMemPages()
			tree := pages.tree()
			oracle := kv.NewMemoryStore()
			var keys []string
			grow := true
			for step := range 1200 {
				if step%300 == 299 {
					grow = !grow // alternate between filling and emptying
				}
				if len(keys) > 0 && (rng.Intn(10) < 3 || !grow && rng.Intn(10) < 7) {
					i := rng.Intn(len(keys))
					if !tree.Delete([]byte(keys[i])) {
						t.Fatalf("step %d: key is missing", step)
					}
					oracle.Delete(keys[i])
					keys[i] = keys[len(keys)-1]
					keys = keys[:len(keys)-1]
				} else {
					var key string
					if len(keys) > 0 && rng.Intn(4) == 0 {
						key = keys[rng.Intn(len(keys))]
					} else {
						raw := make([]byte, 1+randomSize(rng, MaxKeySize-1))
						rng.Read(raw)
						key = string(raw)
					}
					size := randomSize(rng, MaxInlineValue)
					if rng.Intn(5) == 0 {
						size = randomSize(rng, 5*PageSize)
					}
					value := bytes.Repeat([]byte{byte(rng.Intn(256))}, size)
					if _, err := oracle.Get(key); err != nil {
						keys = append(keys, key)
					}
					if err := tree.Insert([]byte(key), value); err != nil {
						t.Fatal(err)
					}
					oracle.Set(key, value)
				}
				verify(t, tree, pages)
				if step%50 == 0 {
					compare(t, tree, oracle)
				}
			}
			for _, key := range keys {
				tree.Delete([]byte(key))
				verify(t, tree, pages)
			}
			if tree.Root() != 0 || len(pages.pages) != 0 {
				t.Fatalf("an empty tree still has root %d and %d pages", tree.Root(), len(pages.pages))
			}
		})
	}
}

// After most keys are gone the tree must be about as small as a fresh one.
func TestDeleteShrinksTheTree(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	pages := newMemPages()
	tree := pages.tree()
	const total = 20000
	key := func(i int) []byte { return []byte(fmt.Sprintf("key-%08d", i)) }
	for _, i := range rng.Perm(total) {
		if err := tree.Insert(key(i), bytes.Repeat([]byte("v"), 40)); err != nil {
			t.Fatal(err)
		}
	}
	tall, full := tree.Depth(), len(pages.pages)
	order := rng.Perm(total)
	for _, i := range order[:total-200] {
		tree.Delete(key(i))
	}
	verify(t, tree, pages)

	fresh := newMemPages()
	rebuilt := fresh.tree()
	for _, i := range order[total-200:] {
		if err := rebuilt.Insert(key(i), bytes.Repeat([]byte("v"), 40)); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("depth %d -> %d, pages %d -> %d; a fresh tree has depth %d and %d pages",
		tall, tree.Depth(), full, len(pages.pages), rebuilt.Depth(), len(fresh.pages))
	if tree.Depth() > rebuilt.Depth() {
		t.Errorf("depth is %d, a fresh tree has %d", tree.Depth(), rebuilt.Depth())
	}
	if len(pages.pages) > 3*len(fresh.pages) {
		t.Errorf("%d pages, a fresh tree has %d", len(pages.pages), len(fresh.pages))
	}
	for pageNo, page := range pages.pages {
		if pageNo != tree.Root() && nodeUsed(page) < minFill {
			t.Errorf("page %d holds only %d bytes", pageNo, nodeUsed(page))
		}
	}
}

func TestOverflowValues(t *testing.T) {
	pages := newMemPages()
	tree := pages.tree()
	sizes := []int{0, MaxInlineValue, MaxInlineValue + 1, overflowCap, overflowCap + 1, 64 << 10, 1 << 20}
	rng := rand.New(rand.NewSource(5))
	values := map[string][]byte{}
	for _, size := range sizes {
		value := make([]byte, size)
		rng.Read(value)
		key := fmt.Sprintf("value-%07d", size)
		values[key] = value
		if err := tree.Insert([]byte(key), value); err != nil {
			t.Fatal(err)
		}
	}
	check := func() {
		t.Helper()
		verify(t, tree, pages)
		for key, want := range values {
			if got, ok := tree.Get([]byte(key)); !ok || !bytes.Equal(got, want) {
				t.Fatalf("%s: read back %d bytes, want %d", key, len(got), len(want))
			}
		}
	}
	check()

	// A small write next to a large value must not rewrite the large value.
	before := pages.next
	if err := tree.Insert([]byte("value-1"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	values["value-1"] = []byte("x")
	if written := pages.next - before; written > 4 {
		t.Errorf("a small insert wrote %d pages", written)
	}
	check()

	// Replacing and deleting must give the old pages back; verify counts them.
	big := fmt.Sprintf("value-%07d", 1<<20)
	if err := tree.Insert([]byte(big), []byte("small now")); err != nil {
		t.Fatal(err)
	}
	values[big] = []byte("small now")
	tree.Delete([]byte("value-0065536"))
	delete(values, "value-0065536")
	check()
}

func TestCursorSeek(t *testing.T) {
	pages := newMemPages()
	tree := pages.tree()
	for i := 0; i < 3000; i += 2 {
		if err := tree.Insert([]byte(fmt.Sprintf("%05d", i)), []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	for start := 0; start < 3010; start += 7 {
		c := tree.Cursor([]byte(fmt.Sprintf("%05d", start)))
		want := start + start%2
		for range 5 {
			key, ok := c.Next()
			if ok != (want < 3000) {
				t.Fatalf("seek %d: ok = %v at %d", start, ok, want)
			}
			if !ok {
				break
			}
			if string(key) != fmt.Sprintf("%05d", want) || string(c.Value()) != fmt.Sprint(want) {
				t.Fatalf("seek %d: got %s, want %05d", start, key, want)
			}
			want += 2
		}
	}
}

func TestRelocateKeepsContents(t *testing.T) {
	pages := newMemPages()
	tree := pages.tree()
	oracle := kv.NewMemoryStore()
	for i := range 2000 {
		key, value := fmt.Sprintf("%06d", i*7919%2000), bytes.Repeat([]byte{byte(i)}, i%50)
		if i%100 == 0 {
			value = bytes.Repeat([]byte{byte(i)}, 9000)
		}
		if err := tree.Insert([]byte(key), value); err != nil {
			t.Fatal(err)
		}
		oracle.Set(key, value)
	}
	limit := pages.next / 2
	last := pages.next
	if tree.Relocate(func(n uint64) bool { return n >= limit && n < last }) == 0 {
		t.Fatal("nothing moved")
	}
	verify(t, tree, pages)
	compare(t, tree, oracle)
	tree.Pages(func(n uint64) {
		if n >= limit && n < last {
			t.Errorf("page %d was not moved", n)
		}
	})
	if tree.Relocate(func(uint64) bool { return false }) != 0 {
		t.Error("a relocation of no pages wrote something")
	}
}

// The checker reads damaged files, so it must report every kind of damage and
// must never panic, whatever the bytes are.
func FuzzCheckerOnDamagedPages(f *testing.F) {
	leaf := buildLeaf([]cell{{key: []byte("a"), value: []byte("1")}, {key: []byte("b"), value: make([]byte, overflowRefSize), overflow: true}})
	f.Add(leaf, buildInternal([][]byte{[]byte("m")}, []uint64{2, 3}))
	f.Add([]byte{}, []byte{2, 0, 255, 255})
	f.Fuzz(func(t *testing.T, a, b []byte) {
		pages := map[uint64][]byte{}
		for n, data := range [][]byte{a, b, a} {
			page := make([]byte, PageSize)
			copy(page, data)
			pages[uint64(n+1)] = page
		}
		used := map[uint64]bool{}
		checker := Checker{
			Read: func(n uint64) ([]byte, error) { return pages[n], nil },
			Use: func(n uint64) error {
				if pages[n] == nil || used[n] {
					return errors.New("bad page number")
				}
				used[n] = true
				return nil
			},
			Report: func(string) {},
		}
		checker.Check(2)
	})
}
