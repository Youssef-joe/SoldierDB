package sql

import (
	"math/rand"
	"testing"
)

func BenchmarkSelectPrepared(b *testing.B) {
	e := benchTable(b)
	stmt, err := e.Prepare(`SELECT name FROM t WHERE id = ?`)
	if err != nil {
		b.Fatal(err)
	}
	for i := range b.N {
		if _, err := stmt.Exec(i * 7919 % benchRows); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSelectByIndex(b *testing.B) {
	e := benchTable(b)
	benchExec(b, e, `CREATE INDEX t_grp ON t (grp)`)
	b.ResetTimer()
	for range b.N {
		benchExec(b, e, `SELECT COUNT(*) FROM t WHERE grp = 7`)
	}
}

func BenchmarkJoin(b *testing.B) {
	e := benchTable(b)
	for range b.N {
		benchExec(b, e, `SELECT COUNT(*) FROM t a JOIN t b ON b.id = a.id + 1 WHERE a.id < 1000`)
	}
}

func BenchmarkHNSW(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	vectors := clustered(rng, 5000, 32, 50)
	e := benchEngine(b)
	benchExec(b, e, `CREATE TABLE v (id INTEGER PRIMARY KEY, e VECTOR(32)); CREATE INDEX v_e ON v USING hnsw (e)`)
	insert, err := e.Prepare(`INSERT INTO v VALUES (?, ?)`)
	if err != nil {
		b.Fatal(err)
	}
	benchExec(b, e, `BEGIN`)
	for i, vec := range vectors {
		if _, err := insert.Exec(i, vec); err != nil {
			b.Fatal(err)
		}
	}
	benchExec(b, e, `COMMIT`)
	for _, c := range []struct{ name, order string }{{"index", ""}, {"exact", " + 0"}} {
		b.Run(c.name, func(b *testing.B) {
			stmt, err := e.Prepare(`SELECT id FROM v ORDER BY EUCLIDEAN_DISTANCE(e, ?)` + c.order + ` LIMIT 10`)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for i := range b.N {
				if _, err := stmt.Exec(vectors[i%len(vectors)]); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
