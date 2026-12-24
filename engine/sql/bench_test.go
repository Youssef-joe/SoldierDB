package sql

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// See docs/BENCHMARKS.md for how to run these and compare two versions.

const benchRows = 10000

func benchEngine(b *testing.B) *Engine {
	b.Helper()
	e, err := OpenWithOptions(filepath.Join(b.TempDir(), "b.db"), db.Options{NoSync: true})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { e.Close() })
	return e
}

func benchExec(b *testing.B, e *Engine, query string) {
	b.Helper()
	if _, err := e.Exec(query); err != nil {
		b.Fatal(err)
	}
}

// benchTable fills a table with benchRows rows.
func benchTable(b *testing.B) *Engine {
	b.Helper()
	e := benchEngine(b)
	benchExec(b, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, grp INTEGER)`)
	for start := 0; start < benchRows; start += 1000 {
		var rows []string
		for id := start; id < start+1000; id++ {
			rows = append(rows, fmt.Sprintf("(%d, 'name %d', %d)", id, id, id%100))
		}
		benchExec(b, e, `INSERT INTO t VALUES `+strings.Join(rows, ", "))
	}
	b.ReportAllocs()
	b.ResetTimer()
	return e
}

func BenchmarkInsertAutocommit(b *testing.B) {
	e := benchEngine(b)
	benchExec(b, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT)`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		benchExec(b, e, fmt.Sprintf(`INSERT INTO t VALUES (%d, 'some name')`, i))
	}
}

func BenchmarkInsertUnique(b *testing.B) {
	e := benchEngine(b)
	benchExec(b, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT UNIQUE)`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		benchExec(b, e, fmt.Sprintf(`INSERT INTO t VALUES (%d, 'name %d')`, i, i))
	}
}

func BenchmarkSelectPoint(b *testing.B) {
	e := benchTable(b)
	for i := range b.N {
		benchExec(b, e, fmt.Sprintf(`SELECT name FROM t WHERE id = %d`, i*7919%benchRows))
	}
}

func BenchmarkSelectRange(b *testing.B) {
	e := benchTable(b)
	for i := range b.N {
		low := i * 7919 % (benchRows - 100)
		benchExec(b, e, fmt.Sprintf(`SELECT name FROM t WHERE id BETWEEN %d AND %d`, low, low+99))
	}
}

func BenchmarkSelectScan(b *testing.B) {
	e := benchTable(b)
	for range b.N {
		benchExec(b, e, `SELECT COUNT(*) FROM t WHERE grp = 7`)
	}
}

func BenchmarkSelectGroup(b *testing.B) {
	e := benchTable(b)
	for range b.N {
		benchExec(b, e, `SELECT grp, COUNT(*), SUM(id) FROM t GROUP BY grp ORDER BY grp`)
	}
}

// BenchmarkSelectParallel runs scans on all CPUs. ns/op falls with -cpu as long as
// readers do not wait for each other.
func BenchmarkSelectParallel(b *testing.B) {
	e := benchTable(b)
	var failed atomic.Pointer[error]
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := e.Exec(`SELECT COUNT(*) FROM t WHERE grp = 7`); err != nil {
				failed.Store(&err)
			}
		}
	})
	if err := failed.Load(); err != nil {
		b.Fatal(*err)
	}
}
