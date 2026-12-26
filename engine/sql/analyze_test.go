package sql

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

var measuredTime = regexp.MustCompile(`, \d+\.\d{3} ms, \d+ pages?\)`)

// TestExplainAnalyze checks rows and runs. Times differ between runs, and pages
// depend on how full the pages are, so both are cut out.
func TestExplainAnalyze(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE a (id INTEGER PRIMARY KEY, x INTEGER);
		INSERT INTO a VALUES (1, 10), (2, 20), (3, 30), (4, 20);
		CREATE TABLE b (id INTEGER PRIMARY KEY, a_id INTEGER);
		INSERT INTO b VALUES (1, 1), (2, 1), (3, 2);
		CREATE INDEX b_a ON b (a_id);
		CREATE TABLE empty (id INTEGER PRIMARY KEY);
		CREATE TABLE v (id INTEGER PRIMARY KEY, e VECTOR(2));
		CREATE INDEX v_e ON v USING hnsw (e);
		INSERT INTO v VALUES (1, VECTOR(1, 0)), (2, VECTOR(0, 1)), (3, VECTOR(5, 5))`)

	for _, c := range []struct{ query, want string }{
		{`SELECT 1`, `ONE ROW (1 row)`},
		{`SELECT x + 1 FROM a`, `SCAN a (4 rows)`},
		{`SELECT * FROM a WHERE x = 20`, `SCAN a FILTER x = 20 (2 rows)`},
		{`SELECT * FROM a WHERE id = 9`, `SEARCH a USING PRIMARY KEY (id = 9) FILTER id = 9 (0 rows)`},
		// The limit stops the scan early.
		{`SELECT * FROM a LIMIT 2`, `LIMIT 2 (2 rows)
			SCAN a (2 rows)`},
		{`SELECT x, COUNT(*) FROM a GROUP BY x HAVING COUNT(*) > 1`, `FILTER COUNT(*) > 1 (1 row)
			AGGREGATE COUNT(*), COUNT(*) GROUP BY x (3 rows)
			SCAN a (4 rows)`},
		{`SELECT DISTINCT x FROM a ORDER BY x`, `SORT BY x (3 rows)
			DISTINCT (3 rows)
			SCAN a (4 rows)`},
		// The right side is looked up again for every left row.
		{`SELECT * FROM a JOIN b ON b.a_id = a.id`, `JOIN ON b.a_id = a.id (3 rows)
			SCAN a (4 rows)
			SEARCH b USING INDEX b_a (a_id = a.id) (3 rows in 4 runs)`},
		// Here it is the same for every left row, so it is read once.
		{`SELECT * FROM a CROSS JOIN b`, `JOIN (12 rows)
			SCAN a (4 rows)
			SCAN b (3 rows)`},
		{`SELECT * FROM empty CROSS JOIN a`, `JOIN (0 rows)
			SCAN empty (0 rows)
			SCAN a (not run)`},
		{`SELECT * FROM a LEFT JOIN b ON b.id = a.id WHERE b.id IS NULL`, `FILTER b.id IS NULL (1 row)
			LEFT JOIN ON b.id = a.id (4 rows)
			SCAN a (4 rows)
			SEARCH b USING PRIMARY KEY (id = a.id) (3 rows in 4 runs)`},
		{`SELECT (SELECT COUNT(*) FROM b WHERE a_id = a.id) FROM a`, `SCAN a (4 rows)
			SUBQUERY for every row
			AGGREGATE COUNT(*) (4 rows in 4 runs)
			SEARCH b USING INDEX b_a (a_id = id) FILTER a_id = id (3 rows in 4 runs)`},
		{`SELECT * FROM a WHERE x > (SELECT MIN(x) FROM a)`, `SCAN a FILTER x > (SELECT ...) (3 rows)
			SUBQUERY once
			AGGREGATE MIN(x) (1 row)
			SCAN a (4 rows)`},
		// The index gives a few candidates more than asked for.
		{`SELECT id FROM v ORDER BY EUCLIDEAN_DISTANCE(e, VECTOR(1, 1)) LIMIT 2`, `LIMIT 2 (2 rows)
			SORT BY EUCLIDEAN_DISTANCE(e, VECTOR(1, 1)) KEEPING 2 (2 rows)
			NEAREST 2 IN v USING INDEX v_e (3 rows)`},
	} {
		res, err := e.Exec("EXPLAIN ANALYZE " + c.query)
		if err != nil {
			t.Errorf("%s: %v", c.query, err)
			continue
		}
		var got []string
		for _, row := range res.Rows {
			got = append(got, strings.TrimSpace(measuredTime.ReplaceAllString(row[0].Str, ")")))
		}
		if got, want := strings.Join(got, "\n"), strings.ReplaceAll(c.want, "\t", ""); got != want {
			t.Errorf("%s\ngot:\n%s\nwant:\n%s", c.query, got, want)
		}
	}
}

func TestExplainAnalyzePages(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, x INTEGER)`)
	for i := range 2000 {
		mustExec(t, e, fmt.Sprintf(`INSERT INTO t VALUES (%d, 1)`, i))
	}
	pages := func(query string) (lines []string) {
		for _, row := range mustExec(t, e, "EXPLAIN ANALYZE "+query).Rows {
			lines = append(lines, regexp.MustCompile(`\d+ pages?`).FindString(row[0].Str))
		}
		return lines
	}
	// The first step has read all that the steps below it have read.
	if got := pages(`SELECT COUNT(*) FROM t`); len(got) != 2 || got[0] != got[1] {
		t.Errorf("pages of COUNT(*) and its scan: %q", got)
	}
	if all, one := pages(`SELECT * FROM t`), pages(`SELECT * FROM t WHERE id = 7`); all[0] == one[0] {
		t.Errorf("a scan and a lookup both read %s", all[0])
	}
}

func TestExplainAnalyzeErrors(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, analyze INTEGER); INSERT INTO t VALUES (1, 9223372036854775807)`)

	// It would have to change the data to measure these.
	wantError(t, e, `EXPLAIN ANALYZE DELETE FROM t`, "only SELECT")
	wantError(t, e, `EXPLAIN ANALYZE UPDATE t SET id = 2`, "only SELECT")
	if got := joinRows(mustExec(t, e, `SELECT id FROM t`)); got != "1" {
		t.Errorf("rows afterwards: %s", got)
	}
	// Errors of the query are its own, and a plain EXPLAIN does not run it.
	wantError(t, e, `EXPLAIN ANALYZE SELECT analyze + 1 FROM t`, "overflow")
	if got := joinRows(mustExec(t, e, `EXPLAIN SELECT analyze + 1 FROM t`)); got != "SCAN t" {
		t.Errorf("plan: %s", got)
	}

	// Describing a statement does not run it either.
	s := e.NewSession()
	defer s.Close()
	stmt, err := s.Prepare(`EXPLAIN ANALYZE SELECT analyze + ? FROM t`)
	if err != nil {
		t.Fatal(err)
	}
	if desc, err := stmt.Describe(); err != nil || len(desc.Columns) != 1 || len(desc.Params) != 1 {
		t.Errorf("Describe: %+v, %v", desc, err)
	}
	if res, err := stmt.Exec(-1); err != nil || !strings.HasPrefix(res.Rows[0][0].Str, "SCAN t (1 row, ") {
		t.Errorf("Exec: %+v, %v", res, err)
	}
}
