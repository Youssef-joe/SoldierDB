package btree

import (
	"bytes"
	"math/rand"
	"sort"
	"testing"
)

// Every page must fit and every pair must read back, for any mix of allowed
// key and value sizes.
func TestInsertRandomSizesKeepsPagesWithinLimit(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		rng := rand.New(rand.NewSource(seed))
		pages := map[uint64][]byte{}
		next := uint64(1)
		tree := New(0,
			func(n uint64) []byte { return pages[n] },
			func(data []byte) uint64 {
				if len(data) > PageSize {
					t.Fatalf("seed %d: page of %d bytes", seed, len(data))
				}
				next++
				pages[next] = bytes.Clone(data)
				return next
			},
			func(n uint64) { delete(pages, n) },
		)
		want := map[string][]byte{}
		for range 400 {
			key := make([]byte, 1+randomSize(rng, MaxKeySize-1))
			rng.Read(key)
			value := bytes.Repeat([]byte{byte(rng.Intn(256))}, randomSize(rng, MaxInlineValue))
			if len(want) > 0 && rng.Intn(4) == 0 {
				for existing := range want { // overwrite or delete some existing key
					key = []byte(existing)
					break
				}
				if rng.Intn(2) == 0 {
					tree.Delete(key)
					delete(want, string(key))
					continue
				}
			}
			if err := tree.Insert(key, value); err != nil {
				t.Fatal(err)
			}
			want[string(key)] = value
		}
		keys := make([]string, 0, len(want))
		for key := range want {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		i := 0
		tree.Scan(nil, nil, func(key, value []byte) bool {
			if i >= len(keys) || string(key) != keys[i] || !bytes.Equal(value, want[keys[i]]) {
				t.Fatalf("seed %d: wrong pair at position %d", seed, i)
			}
			i++
			return true
		})
		if i != len(keys) {
			t.Fatalf("seed %d: scanned %d pairs, want %d", seed, i, len(keys))
		}
		for key, value := range want {
			if got, ok := tree.Get([]byte(key)); !ok || !bytes.Equal(got, value) {
				t.Fatalf("seed %d: lookup failed for a %d-byte key", seed, len(key))
			}
		}
	}
}

// randomSize favours the extremes, where splits are hardest.
func randomSize(rng *rand.Rand, limit int) int {
	switch rng.Intn(3) {
	case 0:
		return rng.Intn(min(20, limit))
	case 1:
		return limit - rng.Intn(20)
	default:
		return rng.Intn(limit + 1)
	}
}
