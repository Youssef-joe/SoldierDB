package db

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"runtime"
	"testing"
)

// See docs/BENCHMARKS.md for how to run these and compare two versions.

var syncModes = []struct {
	name string
	opts Options
}{
	{"nosync", Options{NoSync: true}},
	{"sync", Options{}},
	{"wal-nosync", Options{NoSync: true, WAL: true}},
	{"wal-sync", Options{WAL: true}},
}

func benchKey(i int) []byte { return fmt.Appendf(nil, "key-%09d", i) }

func openBench(b *testing.B, opts Options, rows int) *DB {
	b.Helper()
	database, err := OpenWithOptions(filepath.Join(b.TempDir(), "bench.db"), opts)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { database.Close() })
	value := make([]byte, 100)
	for start := 0; start < rows; start += 1000 {
		if err := database.Update(func(tx *Tx) error {
			for i := start; i < min(start+1000, rows); i++ {
				if err := tx.Set(benchKey(i), value); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	return database
}

// One insert per transaction.
func BenchmarkInsert(b *testing.B) {
	for _, order := range []string{"sequential", "random"} {
		for _, mode := range syncModes {
			b.Run(order+"/"+mode.name, func(b *testing.B) {
				database := openBench(b, mode.opts, 0)
				value := make([]byte, 100)
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					n := i
					if order == "random" {
						n = rand.IntN(1e9)
					}
					if err := database.Set(benchKey(n), value); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// Commits from many goroutines at once, where group commit pays off.
func BenchmarkConcurrentCommit(b *testing.B) {
	for _, mode := range syncModes {
		if mode.opts.NoSync {
			continue
		}
		for _, writers := range []int{1, 4, 16, 64} {
			b.Run(fmt.Sprintf("%s/writers=%d", mode.name, writers), func(b *testing.B) {
				database := openBench(b, mode.opts, 1000)
				value := make([]byte, 100)
				b.SetParallelism(max(1, writers/runtime.GOMAXPROCS(0)))
				if writers < runtime.GOMAXPROCS(0) {
					defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(writers))
				}
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						if err := database.Set(benchKey(rand.IntN(1e9)), value); err != nil {
							b.Error(err)
							return
						}
					}
				})
			})
		}
	}
}

func BenchmarkGet(b *testing.B) {
	database := openBench(b, Options{NoSync: true}, 20000)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := database.Get(benchKey(rand.IntN(20000))); err != nil {
			b.Fatal(err)
		}
	}
}

// Point reads from several goroutines. ns/op should fall as readers are added.
func BenchmarkGetParallel(b *testing.B) {
	database := openBench(b, Options{NoSync: true}, 20000)
	for _, readers := range []int{1, 2, 4, 8, 16} {
		b.Run(fmt.Sprintf("readers=%d", readers), func(b *testing.B) {
			defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(readers))
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, err := database.Get(benchKey(rand.IntN(20000))); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

func BenchmarkScan(b *testing.B) {
	database := openBench(b, Options{NoSync: true}, 20000)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		n := 0
		if err := database.Scan(nil, nil, func(_, _ []byte) bool { n++; return true }); err != nil || n != 20000 {
			b.Fatal(n, err)
		}
	}
	b.ReportMetric(20000*float64(b.N)/b.Elapsed().Seconds(), "rows/s")
}
