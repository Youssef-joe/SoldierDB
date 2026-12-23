package btree

import (
	"fmt"
	"strings"
	"testing"
)

// In a damaged file pages can point in a circle. Every operation must panic,
// which callers can recover from, and not overflow the stack or loop forever.
func TestPageCyclePanics(t *testing.T) {
	k := []byte("k")
	pages := map[uint64][]byte{
		2: buildInternal([][]byte{k}, []uint64{3, 3}),
		3: buildInternal([][]byte{k}, []uint64{2, 2}),
	}
	tree := New(2, func(n uint64) []byte { return pages[n] },
		func([]byte) uint64 { t.Fatal("allocated a page"); return 0 }, nil)

	for name, run := range map[string]func(){
		"Get":    func() { tree.Get(k) },
		"Scan":   func() { tree.Scan(nil, nil, func(_, _ []byte) bool { return true }) },
		"Insert": func() { _ = tree.Insert(k, k) },
		"Delete": func() { tree.Delete(k) },
		"Depth":  func() { tree.Depth() },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); !strings.Contains(fmt.Sprint(r), "form a cycle") {
					t.Fatalf("got %v, want a panic about the cycle", r)
				}
			}()
			run()
		})
	}
}
