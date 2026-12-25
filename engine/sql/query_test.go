package sql

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// queryCases runs queries and compares the rows, written as "a|b, c|d".
func queryCases(t *testing.T, e *Engine, cases [][2]string) {
	t.Helper()
	for _, c := range cases {
		res, err := e.Exec(c[0])
		if err != nil {
			t.Errorf("%s: %v", c[0], err)
			continue
		}
		if got := joinRows(res); got != c[1] {
			t.Errorf("%s\n got %s\nwant %s", c[0], got, c[1])
		}
	}
}

func joinRows(res *Result) string {
	rows := make([]string, len(res.Rows))
	for i, row := range res.Rows {
		values := make([]string, len(row))
		for j, v := range row {
			values[j] = v.String()
		}
		rows[i] = strings.Join(values, "|")
	}
	return strings.Join(rows, ", ")
}

func wantError(t *testing.T, e *Engine, query, text string) {
	t.Helper()
	if _, err := e.Exec(query); err == nil || !strings.Contains(err.Error(), text) {
		t.Errorf("%s: error = %v, want one with %q", query, err, text)
	}
}

func shop(t *testing.T) *Engine {
	e, _ := openEngine(t)
	t.Cleanup(func() { e.Close() })
	mustExec(t, e, `
		CREATE TABLE customers (id INTEGER PRIMARY KEY, name TEXT, city TEXT);
		CREATE TABLE orders (id INTEGER PRIMARY KEY, customer INTEGER, total REAL);
		INSERT INTO customers VALUES (1, 'Ann', 'Oslo'), (2, 'Bob', 'Cairo'), (3, 'Cid', NULL);
		INSERT INTO orders VALUES (10, 1, 5.5), (11, 1, 20), (12, 2, 7), (13, NULL, 1), (14, 9, 2)`)
	return e
}

func TestJoins(t *testing.T) {
	e := shop(t)
	queryCases(t, e, [][2]string{
		{`SELECT c.name, o.id FROM customers c JOIN orders o ON o.customer = c.id ORDER BY o.id`, "Ann|10, Ann|11, Bob|12"},
		{`SELECT c.name, o.id FROM customers AS c INNER JOIN orders AS o ON o.customer = c.id AND o.total > 6 ORDER BY 2`, "Ann|11, Bob|12"},
		{`SELECT c.name, o.id FROM customers c, orders o WHERE o.customer = c.id AND c.city = 'Cairo'`, "Bob|12"},
		{`SELECT c.name, o.id FROM customers c LEFT JOIN orders o ON o.customer = c.id ORDER BY c.id, o.id`, "Ann|10, Ann|11, Bob|12, Cid|NULL"},
		{`SELECT c.name FROM customers c LEFT JOIN orders o ON o.customer = c.id WHERE o.id IS NULL`, "Cid"},
		{`SELECT c.name, o.id FROM customers c LEFT JOIN orders o ON o.customer = c.id AND c.id = 2 ORDER BY c.id`, "Ann|NULL, Bob|12, Cid|NULL"},
		{`SELECT o.id, c.name FROM orders o LEFT JOIN customers c ON c.id = o.customer ORDER BY o.id`, "10|Ann, 11|Ann, 12|Bob, 13|NULL, 14|NULL"},
		{`SELECT COUNT(*) FROM customers CROSS JOIN orders`, "15"},
		{`SELECT a.name, b.name FROM customers a JOIN customers b ON b.id = a.id + 1 ORDER BY a.id`, "Ann|Bob, Bob|Cid"},
		{`SELECT c.name, COUNT(o.id), SUM(o.total) FROM customers c LEFT JOIN orders o ON o.customer = c.id GROUP BY c.name ORDER BY c.name`, "Ann|2|25.5, Bob|1|7, Cid|0|NULL"},
		{`SELECT o.* FROM customers c JOIN orders o ON o.customer = c.id WHERE c.id = 2`, "12|2|7"},
		{`SELECT x.name, y.name, o.id FROM customers x LEFT JOIN orders o ON o.customer = x.id LEFT JOIN customers y ON y.id = o.customer AND o.total > 6 ORDER BY x.id, o.id`,
			"Ann|NULL|10, Ann|Ann|11, Bob|Bob|12, Cid|NULL|NULL"},
	})
	wantError(t, e, `SELECT id FROM customers c JOIN orders o ON o.customer = c.id`, "ambiguous")
	wantError(t, e, `SELECT * FROM orders, orders`, "alias")
	wantError(t, e, `SELECT customers.id FROM customers c`, "unknown table")
	wantError(t, e, `SELECT c.nope FROM customers c`, "column not found")
}

func TestSubqueries(t *testing.T) {
	e := shop(t)
	queryCases(t, e, [][2]string{
		{`SELECT name FROM customers WHERE id IN (SELECT customer FROM orders) ORDER BY id`, "Ann, Bob"},
		// A NULL in the list makes NOT IN unknown for everything not found.
		{`SELECT name FROM customers WHERE id NOT IN (SELECT customer FROM orders)`, ""},
		{`SELECT name FROM customers WHERE id NOT IN (SELECT customer FROM orders WHERE customer IS NOT NULL)`, "Cid"},
		{`SELECT name FROM customers WHERE id NOT IN (SELECT customer FROM orders WHERE total > 100) ORDER BY id`, "Ann, Bob, Cid"},
		{`SELECT name FROM customers c WHERE EXISTS (SELECT 1 FROM orders WHERE customer = c.id) ORDER BY id`, "Ann, Bob"},
		{`SELECT name FROM customers c WHERE NOT EXISTS (SELECT 1 FROM orders WHERE customer = c.id)`, "Cid"},
		{`SELECT name, (SELECT MAX(total) FROM orders o WHERE o.customer = c.id) FROM customers c ORDER BY id`, "Ann|20, Bob|7, Cid|NULL"},
		{`SELECT id FROM orders WHERE total = (SELECT MIN(total) FROM orders)`, "13"},
		{`SELECT (SELECT name FROM customers WHERE id = 77)`, "NULL"},
		// Two levels up.
		{`SELECT name FROM customers c WHERE EXISTS (SELECT 1 FROM orders o WHERE o.customer = c.id AND o.total = (SELECT MAX(total) FROM orders i WHERE i.customer = c.id AND i.total > 10))`, "Ann"},
		{`SELECT customer, COUNT(*) FROM orders GROUP BY customer HAVING COUNT(*) > (SELECT COUNT(*) FROM customers WHERE id = 3)`, "1|2"},
	})
	wantError(t, e, `SELECT (SELECT id FROM orders)`, "more than one row")
	wantError(t, e, `SELECT (SELECT id, total FROM orders)`, "one column")
	mustExec(t, e, `DELETE FROM orders WHERE customer NOT IN (SELECT id FROM customers)`)
	mustExec(t, e, `UPDATE customers SET city = (SELECT city FROM customers i WHERE i.id = 1) WHERE city IS NULL`)
	queryCases(t, e, [][2]string{
		{`SELECT id FROM orders ORDER BY id`, "10, 11, 12, 13"},
		{`SELECT city FROM customers WHERE id = 3`, "Oslo"},
	})
}

func TestDistinctAggregates(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE scores (team TEXT, score INTEGER);
		INSERT INTO scores VALUES ('a', 2), ('a', 2), ('a', 5), ('a', NULL),
			('b', 2), ('b', 2), ('c', NULL)`)
	queryCases(t, e, [][2]string{
		{`SELECT team, COUNT(*), COUNT(score), COUNT(DISTINCT score), SUM(score), SUM(DISTINCT score),
			AVG(DISTINCT score), MIN(DISTINCT score), MAX(DISTINCT score)
			FROM scores GROUP BY team ORDER BY team`,
			"a|4|3|2|9|7|3.5|2|5, b|2|2|1|4|2|2|2|2, c|1|0|0|NULL|NULL|NULL|NULL|NULL"},
		{`SELECT team, COUNT(DISTINCT score) FROM scores GROUP BY team HAVING COUNT(DISTINCT score) > 1`, "a|2"},
		{`SELECT count(distinct team), COUNT(DISTINCT score + 1) FROM scores`, "3|2"},
		{`SELECT COUNT(DISTINCT score), SUM(DISTINCT score) FROM scores WHERE score < 0`, "0|NULL"},
	})
	res := mustExec(t, e, `SELECT COUNT(score), COUNT(DISTINCT score) FROM scores`)
	if got := fmt.Sprint(res.Columns); got != "[COUNT(score) COUNT(DISTINCT score)]" {
		t.Errorf("aggregate column names: %s", got)
	}
	wantError(t, e, `SELECT COUNT(DISTINCT *) FROM scores`, "DISTINCT")
	wantError(t, e, `SELECT COUNT(DISTINCT team, score) FROM scores`, "exactly one argument")
	wantError(t, e, `SELECT ABS(DISTINCT score) FROM scores`, "DISTINCT")
}

func TestIntegerOverflow(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE n (id INTEGER PRIMARY KEY, v INTEGER);
		INSERT INTO n VALUES (1, 9223372036854775807), (2, 1), (3, -1), (4, -9223372036854775808)`)
	for _, q := range []string{
		`SELECT 9223372036854775807 + 1`, `SELECT -9223372036854775808 - 1`, `SELECT 4611686018427387904 * 2`,
		`SELECT -9223372036854775808 * -1`, `SELECT -1 * -9223372036854775808`, `SELECT -9223372036854775808 / -1`,
		`SELECT -v FROM n WHERE id = 4`, `SELECT ABS(v) FROM n WHERE id = 4`, `SELECT SUM(v) FROM n WHERE id < 3`,
		`UPDATE n SET v = v + 1`,
	} {
		if _, err := e.Exec(q); !errors.Is(err, ErrOverflow) {
			t.Errorf("%s: %v, want an overflow", q, err)
		}
	}
	queryCases(t, e, [][2]string{
		{`SELECT SUM(v) FROM n WHERE id < 4`, "9223372036854775807"}, // leaves the range on the way
		{`SELECT SUM(v), MIN(v), MAX(v) FROM n`, "-1|-9223372036854775808|9223372036854775807"},
		{`SELECT -9223372036854775808 % -1, -9223372036854775807 - 1, -4611686018427387904 * 2`, "0|-9223372036854775808|-9223372036854775808"},
		{`SELECT v FROM n WHERE id = 2`, "1"},
	})
	mustExec(t, e, `CREATE TABLE auto (v INTEGER)`)
	mustExec(t, e, `INSERT INTO auto (rowid, v) VALUES (9223372036854775807, 1)`)
	wantError(t, e, `INSERT INTO auto (v) VALUES (2)`, "no rowids left")
	mustExec(t, e, `INSERT INTO auto (rowid, v) VALUES (5, 1)`)
	wantError(t, e, `INSERT INTO auto (v) VALUES (9223372036854775807.0)`, "out of range")
}

func TestNaNHasAPlaceInTheOrder(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE r (id INTEGER PRIMARY KEY, x REAL)`)
	for i, x := range []float64{math.NaN(), 1, math.Inf(1), -1, math.NaN(), math.Inf(-1), 0, math.Copysign(0, -1)} {
		if _, err := e.Exec(`INSERT INTO r VALUES (?, ?)`, i, x); err != nil {
			t.Fatal(err)
		}
	}
	check := func() {
		t.Helper()
		queryCases(t, e, [][2]string{
			{`SELECT id FROM r ORDER BY x, id`, "5, 3, 6, 7, 1, 2, 0, 4"},
			{`SELECT COUNT(*) FROM r GROUP BY x ORDER BY x`, "1, 1, 2, 1, 1, 2"},
			{`SELECT id FROM r WHERE x = 0 ORDER BY id`, "6, 7"},
			{`SELECT id FROM r WHERE x > 1 ORDER BY id`, "0, 2, 4"},
		})
		if res, err := e.Exec(`SELECT id FROM r WHERE x = ? ORDER BY id`, math.NaN()); err != nil || joinRows(res) != "0, 4" {
			t.Errorf("x = NaN: %v %v", res, err)
		}
	}
	check()
	mustExec(t, e, `CREATE INDEX r_x ON r (x)`)
	check()
}

func TestAddColumn(t *testing.T) {
	e, path := openEngine(t)
	mustExec(t, e, `CREATE TABLE t (a INTEGER); INSERT INTO t VALUES (1), (2)`)
	mustExec(t, e, `ALTER TABLE t ADD COLUMN b TEXT DEFAULT 'x'; ALTER TABLE t ADD c REAL`)
	mustExec(t, e, `INSERT INTO t VALUES (3, 'y', 1.5); UPDATE t SET c = 2 WHERE a = 1; CREATE INDEX t_b ON t (b)`)
	wantError(t, e, `ALTER TABLE t ADD COLUMN d TEXT NOT NULL`, "needs a DEFAULT")
	wantError(t, e, `ALTER TABLE t ADD COLUMN d TEXT UNIQUE`, "UNIQUE")
	wantError(t, e, `ALTER TABLE t ADD COLUMN B TEXT`, "already has")
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	queryCases(t, e, [][2]string{
		{`SELECT * FROM t ORDER BY a`, "1|x|2, 2|x|NULL, 3|y|1.5"},
		{`SELECT a FROM t WHERE b = 'x' ORDER BY a`, "1, 2"},
		{`PRAGMA integrity_check`, "ok"},
	})
}

func TestUpdateThatShiftsUniqueValues(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, u INTEGER UNIQUE); INSERT INTO t VALUES (1, 1), (2, 2), (3, 3)`)
	mustExec(t, e, `UPDATE t SET id = id + 1, u = u + 1`)
	queryCases(t, e, [][2]string{{`SELECT * FROM t`, "2|2, 3|3, 4|4"}, {`PRAGMA integrity_check`, "ok"}})
	if _, err := e.Exec(`UPDATE t SET u = 7`); !errors.Is(err, ErrConstraint) {
		t.Fatalf("same value for all rows: %v", err)
	}
	queryCases(t, e, [][2]string{{`SELECT * FROM t WHERE u = 3`, "3|3"}})
}

func TestStatementsAreAtomicInTransactions(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, u INTEGER UNIQUE); INSERT INTO t VALUES (1, 1), (2, 2), (9, 9); BEGIN`)
	for _, q := range []string{
		`INSERT INTO t VALUES (3, 3), (4, 1)`,
		`UPDATE t SET u = 5 WHERE id < 3`,
		`UPDATE t SET u = 10 / (id - 9)`,
	} {
		if _, err := e.Exec(q); err == nil {
			t.Errorf("%s succeeded", q)
		}
	}
	mustExec(t, e, `INSERT INTO t VALUES (3, 3); COMMIT`)
	queryCases(t, e, [][2]string{{`SELECT * FROM t`, "1|1, 2|2, 3|3, 9|9"}, {`PRAGMA integrity_check`, "ok"}})
}

func TestParameters(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, s TEXT, r REAL, b BOOLEAN, v VECTOR(2))`)
	insert, err := e.Prepare(`INSERT INTO t VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	evil := `x'); DROP TABLE t; --`
	for i := range 3 {
		if _, err := insert.Exec(i, fmt.Sprint(evil, i), 0.5, true, []float32{1, float32(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := insert.Exec(7, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	res, err := e.Exec(`SELECT s, v FROM t WHERE s = $2 AND id = $1`, 1, evil+"1")
	if err != nil || joinRows(res) != evil+"1|[1, 1]" {
		t.Fatalf("%v %v", res, err)
	}
	if res, err = e.Exec(`SELECT id FROM t ORDER BY id LIMIT ? OFFSET ?`, 2, 1); err != nil || joinRows(res) != "1, 2" {
		t.Fatalf("LIMIT: %v %v", res, err)
	}
	if _, err := insert.Exec(1); err == nil {
		t.Error("too few arguments were accepted")
	}
	if _, err := e.Exec(`SELECT ?`); err == nil {
		t.Error("a missing argument was accepted")
	}

	// Untyped arguments take their type from the context.
	untyped := func(s string) Argument { return Argument{Value: TextValue(s), Untyped: true} }
	res, err = e.Exec(`SELECT id FROM t WHERE id >= $1 OR EUCLIDEAN_DISTANCE(v, $2) < 0.1`, untyped("5"), untyped("[1, 2]"))
	if err != nil || joinRows(res) != "2, 7" {
		t.Fatalf("untyped: %v %v", res, err)
	}

	stmt, err := e.Prepare(`SELECT id, s, r + 1 AS x, COUNT(*) FROM t WHERE s LIKE $1 AND r BETWEEN $2 AND 9 GROUP BY id LIMIT $3`)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := stmt.Describe()
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(desc.Columns, desc.Types, desc.Params); got != "[id s x COUNT(*)] [INTEGER TEXT REAL INTEGER] [UNKNOWN REAL INTEGER]" {
		t.Errorf("description %s", got)
	}
}

func TestSessionsAreIndependent(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER); INSERT INTO t VALUES (1, 0), (2, 0)`)
	a, b := e.NewSession(), e.NewSession()
	run := func(s *Session, q string) string {
		t.Helper()
		res, err := s.Exec(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return joinRows(res)
	}
	run(a, `BEGIN CONCURRENT; UPDATE t SET v = 1 WHERE id = 1`)
	run(b, `BEGIN CONCURRENT; UPDATE t SET v = 2 WHERE id = 2`)
	if got := run(b, `SELECT v FROM t WHERE id = 2`); got != "2" {
		t.Errorf("own write: %s", got)
	}
	if got := run(e.Session, `SELECT v FROM t`); got != "0, 0" {
		t.Errorf("uncommitted data visible: %s", got)
	}
	run(a, `COMMIT`)
	run(b, `COMMIT`) // different rows found by primary key, no conflict
	run(a, `BEGIN CONCURRENT; UPDATE t SET v = v + 1 WHERE id = 1`)
	run(b, `BEGIN CONCURRENT; UPDATE t SET v = v + 1 WHERE id = 1; COMMIT`)
	if _, err := a.Exec(`COMMIT`); !errors.Is(err, db.ErrConflict) {
		t.Errorf("lost update: %v", err)
	}
	if a.InTransaction() {
		t.Error("a failed COMMIT must end the transaction")
	}
	run(a, `BEGIN`)
	if _, err := a.Exec(`VACUUM`); !errors.Is(err, ErrTxActive) {
		t.Errorf("VACUUM inside a transaction: %v", err)
	}
	a.Interrupt()
	if _, err := a.Exec(`SELECT * FROM t`); !errors.Is(err, ErrInterrupted) {
		t.Errorf("interrupted: %v", err)
	}
	a.Resume()
	run(a, `INSERT INTO t VALUES (3, 0)`)
	// Close must not wait for the abandoned transaction, nor for the BEGIN that
	// waits for it.
	waiting := make(chan error)
	go func() { _, err := b.Exec(`BEGIN`); waiting <- err }()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	<-waiting
	if _, err := a.Exec(`SELECT 1`); !errors.Is(err, db.ErrClosed) {
		t.Errorf("after Close: %v", err)
	}
}

func TestLikeIsFastOnBadPatterns(t *testing.T) {
	text := strings.Repeat("a", 100000)
	if likeMatch(text, "%a%a%a%a%a%a%b") {
		t.Error("matched")
	}
	for _, c := range []struct {
		s, p string
		want bool
	}{{"", "", true}, {"", "%", true}, {"abc", "a%c", true}, {"abc", "a_", false}, {"äb", "_b", true}, {"aXbXc", "%X_", true}, {"abab", "%ab", true}, {"%", "%%", true}} {
		if likeMatch(c.s, c.p) != c.want {
			t.Errorf("%q LIKE %q", c.s, c.p)
		}
	}
}

func TestCast(t *testing.T) {
	e := shop(t)
	queryCases(t, e, [][2]string{
		{`SELECT CAST('12' AS INTEGER) + 1, '1.5'::float, (-1)::TEXT || 'x'`, "13|1.5|-1x"},
		{`SELECT 'Infinity'::double precision, CAST(2.5 AS INT), CAST(NULL AS TEXT), 't'::bool`, "+Inf|2|NULL|true"},
		{`SELECT CAST('[1, 2]' AS VECTOR(2))`, "[1, 2]"},
		{`SELECT CAST(SUM(total) AS INTEGER) FROM orders`, "36"},
	})
	wantError(t, e, `SELECT CAST('x' AS INTEGER)`, "invalid CAST")
	wantError(t, e, `SELECT '[1]'::VECTOR(2)`, "dimension")
	if res, err := e.Exec(`SELECT $1::int + 1`, Argument{Value: TextValue("4"), Untyped: true}); err != nil || joinRows(res) != "5" {
		t.Errorf("parameter: %v %v", res, err)
	}
}
