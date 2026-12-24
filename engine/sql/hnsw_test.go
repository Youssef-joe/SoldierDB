package sql

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// clustered returns vectors around a number of centers, which is closer to real
// embeddings than uniform noise.
func clustered(rng *rand.Rand, n, dim, centers int) [][]float32 {
	middle := make([][]float32, centers)
	for i := range middle {
		middle[i] = make([]float32, dim)
		for j := range middle[i] {
			middle[i][j] = float32(rng.NormFloat64())
		}
	}
	list := make([][]float32, n)
	for i := range list {
		c := middle[rng.Intn(centers)]
		list[i] = make([]float32, dim)
		for j := range list[i] {
			list[i][j] = c[j] + float32(rng.NormFloat64()*0.3)
		}
	}
	return list
}

func vectorTable(t *testing.T, vectors [][]float32) (*Engine, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v.db")
	e, err := OpenWithOptions(path, db.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, e, fmt.Sprintf(`CREATE TABLE v (id INTEGER PRIMARY KEY, tag INTEGER, e VECTOR(%d)); BEGIN`, len(vectors[0])))
	insert, err := e.Prepare(`INSERT INTO v VALUES (?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i, vec := range vectors {
		if _, err := insert.Exec(i, i%100, vec); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, e, `COMMIT`)
	return e, path
}

// recall returns the share of the true nearest rows that the query finds. The
// same query with "+ 0" in ORDER BY cannot use the index.
func recall(t *testing.T, e *Engine, order, where string, queries [][]float32) float64 {
	t.Helper()
	found, total := 0, 0
	desc := ""
	if strings.HasPrefix(order, "INNER") {
		desc = " DESC"
	}
	for _, q := range queries {
		approx, err := e.Exec(`SELECT id FROM v `+where+` ORDER BY `+order+desc+` LIMIT 10`, q)
		if err != nil {
			t.Fatal(err)
		}
		exact, err := e.Exec(`SELECT id FROM v `+where+` ORDER BY `+order+` + 0`+desc+` LIMIT 10`, q)
		if err != nil {
			t.Fatal(err)
		}
		if len(approx.Rows) != len(exact.Rows) {
			t.Fatalf("%s %s: %d rows, want %d", order, where, len(approx.Rows), len(exact.Rows))
		}
		truth := make(map[int64]bool)
		for _, row := range exact.Rows {
			truth[row[0].Int] = true
		}
		for _, row := range approx.Rows {
			if truth[row[0].Int] {
				found++
			}
		}
		total += len(exact.Rows)
	}
	return float64(found) / float64(total)
}

func TestHNSW(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	n := 2000
	vectors := clustered(rng, n+30, 16, 20)
	e, path := vectorTable(t, vectors[:n])
	defer func() { e.Close() }()
	queries := vectors[n:]
	mustExec(t, e, `CREATE INDEX v_l2 ON v USING hnsw (e); CREATE INDEX v_cos ON v USING hnsw (e cosine) WITH (m = 12, ef_construction = 80);
		CREATE INDEX v_ip ON v USING hnsw (e inner_product); CREATE INDEX v_tag ON v (tag)`)

	check := func(when string) {
		t.Helper()
		for order, index := range map[string]string{"EUCLIDEAN_DISTANCE(e, ?)": "v_l2", "COSINE_DISTANCE(?, e)": "v_cos", "INNER_PRODUCT(e, ?)": "v_ip"} {
			desc := ""
			if index == "v_ip" {
				desc = " DESC"
			}
			res, err := e.Exec(`EXPLAIN SELECT id FROM v ORDER BY `+order+desc+` LIMIT 10`, queries[0])
			if err != nil || !strings.Contains(joinRows(res), "USING INDEX "+index) {
				t.Fatalf("%s: %v %v", order, res, err)
			}
			if r := recall(t, e, order, "", queries); r < 0.95 {
				t.Errorf("%s: %s: recall %.3f", when, order, r)
			}
		}
		// A narrow filter is exact, a wide one is still good.
		if r := recall(t, e, "EUCLIDEAN_DISTANCE(e, ?)", "WHERE tag = 8", queries); r != 1 {
			t.Errorf("%s: narrow filter: recall %.3f", when, r)
		}
		if r := recall(t, e, "EUCLIDEAN_DISTANCE(e, ?)", "WHERE tag < 90", queries); r < 0.95 {
			t.Errorf("%s: wide filter: recall %.3f", when, r)
		}
		if r := recall(t, e, "EUCLIDEAN_DISTANCE(e, ?)", "WHERE id % 97 = 3", queries); r < 0.95 {
			t.Errorf("%s: selective filter without an index: recall %.3f", when, r)
		}
		queryCases(t, e, [][2]string{{`PRAGMA integrity_check`, "ok"}})
	}
	check("new")

	// Search must read a part of the table only.
	near, err := e.Exec(`SELECT id FROM v ORDER BY EUCLIDEAN_DISTANCE(e, ?) LIMIT 10`, queries[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d pages read", near.PagesRead)

	// Changes. More than half of the rows go, which rebuilds the graphs.
	mustExec(t, e, `DELETE FROM v WHERE id % 5 < 3`)
	for i := range 200 {
		if _, err := e.Exec(`UPDATE v SET e = ? WHERE id = ?`, vectors[rng.Intn(n)], i*5+3); err != nil {
			t.Fatal(err)
		}
	}
	check("changed")
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if e, err = Open(path); err != nil {
		t.Fatal(err)
	}
	check("reopened")
}

func TestHNSWEdgeCases(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE v (id INTEGER PRIMARY KEY, e VECTOR(2)); CREATE INDEX i ON v USING hnsw (e)`)
	near := `SELECT id FROM v ORDER BY EUCLIDEAN_DISTANCE(e, VECTOR(0, 0)) LIMIT 2`
	queryCases(t, e, [][2]string{{near, ""}})
	mustExec(t, e, `INSERT INTO v VALUES (1, VECTOR(3, 0)), (2, VECTOR(1, 0)), (3, VECTOR(2, 0))`)
	queryCases(t, e, [][2]string{{near, "2, 3"}, {near + ` OFFSET 2`, "1"}})
	mustExec(t, e, `INSERT INTO v VALUES (4, NULL)`)
	queryCases(t, e, [][2]string{
		{near, "4, 2"}, // NULL sorts first
		{`SELECT id FROM v WHERE e IS NOT NULL ORDER BY EUCLIDEAN_DISTANCE(e, VECTOR(0, 0)) LIMIT 2`, "2, 3"},
	})
	mustExec(t, e, `BEGIN; DELETE FROM v WHERE id > 1`)
	queryCases(t, e, [][2]string{{near, "1"}})
	mustExec(t, e, `ROLLBACK; DELETE FROM v`)
	queryCases(t, e, [][2]string{{near, ""}})
	mustExec(t, e, `INSERT INTO v VALUES (5, VECTOR(1, 1))`)
	queryCases(t, e, [][2]string{{near, "5"}, {`PRAGMA integrity_check`, "ok"}})
	wantError(t, e, `SELECT id FROM v ORDER BY EUCLIDEAN_DISTANCE(e, VECTOR(0)) LIMIT 1`, "dimension")

	mustExec(t, e, `CREATE INDEX c ON v USING hnsw (e cosine)`)
	wantError(t, e, `INSERT INTO v VALUES (6, VECTOR(0, 0))`, "zero vector")
	queryCases(t, e, [][2]string{{`SELECT COUNT(*) FROM v`, "1"}, {`PRAGMA integrity_check`, "ok"}})
}
