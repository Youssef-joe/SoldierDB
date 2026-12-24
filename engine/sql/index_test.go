package sql

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// TestIndexesDoNotChangeResults runs random statements against two databases,
// one with indexes and one without. Only the access paths differ, so the results
// must not.
func TestIndexesDoNotChangeResults(t *testing.T) {
	open := func() *Engine {
		e, err := OpenWithOptions(filepath.Join(t.TempDir(), "x.db"), db.Options{NoSync: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.Close() })
		mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, i INTEGER, r REAL, s TEXT, b BOOLEAN);
			CREATE TABLE u (name TEXT PRIMARY KEY, i INTEGER)`)
		return e
	}
	plain, indexed := open(), open()
	rng := rand.New(rand.NewSource(1))
	mustExec(t, indexed, `CREATE INDEX t_i ON t (i); CREATE INDEX t_si ON t (s, i); CREATE INDEX u_i ON u (i)`)

	long := strings.Repeat("long", 60)
	texts := []string{"", "a", "ab", "b", "a\x00", "a\x00b", "ü", long, long + "a", long + "b", long[:168], long[:167] + "\x00z"}
	value := func(col string) any {
		if rng.Intn(8) == 0 {
			return nil
		}
		switch col {
		case "id":
			return rng.Intn(60) - 5
		case "i":
			return []any{rng.Intn(12) - 4, int64(math.MaxInt64), int64(math.MinInt64)}[max(0, rng.Intn(12)-9)]
		case "r":
			return []any{float64(rng.Intn(10)) / 2, -1.5, math.Inf(1)}[max(0, rng.Intn(6)-3)]
		case "b":
			return rng.Intn(2) == 0
		default:
			return texts[rng.Intn(len(texts))]
		}
	}
	both := func(q string, args ...any) {
		t.Helper()
		a, errA := plain.Exec(q, args...)
		b, errB := indexed.Exec(q, args...)
		if (errA == nil) != (errB == nil) {
			t.Fatalf("%s %q: errors %v and %v", q, args, errA, errB)
		}
		if errA != nil {
			return
		}
		x, y := strings.Split(joinRows(a), ", "), strings.Split(joinRows(b), ", ")
		if !strings.Contains(q, "ORDER BY") {
			slices.Sort(x)
			slices.Sort(y)
		}
		if a.RowsAffected != b.RowsAffected || !slices.Equal(x, y) {
			plan, _ := indexed.Exec("EXPLAIN "+q, args...)
			t.Fatalf("%s %q\nplain   %d %q\nindexed %d %q\n%v", q, args, a.RowsAffected, x, b.RowsAffected, y, plan)
		}
	}
	cols := []string{"id", "i", "r", "s", "b"}
	condition := func(prefix string, args *[]any) string {
		var parts []string
		for range 1 + rng.Intn(3) {
			col := cols[rng.Intn(len(cols))]
			from := col
			if rng.Intn(5) == 0 && (col == "i" || col == "id") {
				from = "r" // compares INTEGER with REAL
			}
			if rng.Intn(5) == 0 {
				*args = append(*args, value(from), value(from))
				parts = append(parts, prefix+col+" BETWEEN ? AND ?")
				continue
			}
			*args = append(*args, value(from))
			parts = append(parts, prefix+col+" "+[]string{"=", "=", "<", "<=", ">", ">=", "!="}[rng.Intn(7)]+" ?")
		}
		return strings.Join(parts, []string{" AND ", " AND ", " OR "}[rng.Intn(3)])
	}
	rounds := 3000
	if testing.Short() {
		rounds = 500
	}
	for n := range rounds {
		if n == rounds/2 {
			mustExec(t, indexed, `CREATE INDEX t_r ON t (r, b, i); DROP INDEX t_i`)
		}
		switch rng.Intn(10) {
		case 0, 1, 2:
			both(`INSERT INTO t VALUES (?, ?, ?, ?, ?)`, value("id"), value("i"), value("r"), value("s"), value("b"))
		case 3:
			both(`INSERT INTO u VALUES (?, ?)`, value("s"), value("i"))
		case 4:
			var args []any
			col := cols[rng.Intn(len(cols))]
			args = append(args, value(col))
			both(`UPDATE t SET `+col+` = ? WHERE `+condition("", &args), args...)
		case 5:
			var args []any
			both(`DELETE FROM t WHERE id < 40 AND `+condition("", &args), args...)
		case 6:
			var args []any
			both(`SELECT t.id, u.name FROM t LEFT JOIN u ON u.i = t.i WHERE `+condition("t.", &args)+` ORDER BY t.id, u.name`, args...)
		case 7:
			var args []any
			both(`SELECT id FROM t WHERE EXISTS (SELECT 1 FROM u WHERE u.i = t.i AND u.name = t.s) OR `+condition("", &args), args...)
		default:
			var args []any
			both(`SELECT * FROM t WHERE `+condition("", &args), args...)
		}
		if n%500 == 499 {
			queryCases(t, indexed, [][2]string{{`PRAGMA integrity_check`, "ok"}})
		}
	}
}

func TestIndexKeysSortLikeValues(t *testing.T) {
	long := strings.Repeat("x", 168)
	ordered := [][]Value{
		{NullValue(), IntValue(math.MinInt64), IntValue(-1), IntValue(0), IntValue(math.MaxInt64)},
		{NullValue(), RealValue(math.Inf(-1)), RealValue(-2), RealValue(-1e-300), RealValue(0), RealValue(1), RealValue(math.Inf(1)), RealValue(math.NaN())},
		{NullValue(), TextValue(""), TextValue("\x00"), TextValue("\x00\x00"), TextValue("\x00a"), TextValue("\x01"), TextValue("a"), TextValue("a\x00"), TextValue("ab"), TextValue(long), TextValue(long + strings.Repeat("y", 500)), TextValue("y")},
		{NullValue(), BoolValue(false), BoolValue(true)},
	}
	for _, values := range ordered {
		for i := 1; i < len(values); i++ {
			// Whatever follows in a composite key must not matter.
			a, errA := appendKey(nil, values[i-1])
			b, errB := appendKey(nil, values[i])
			if errA != nil || errB != nil {
				t.Fatal(errA, errB)
			}
			if bytes.Compare(append(a, 0xff, 0xff), append(b, 0)) >= 0 {
				t.Errorf("%q does not sort before %q", values[i-1], values[i])
			}
		}
	}
}

func TestPointQueriesReadFewPages(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, email TEXT UNIQUE, city TEXT)`)
	insert, err := e.Prepare(`INSERT INTO t VALUES (?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, e, `BEGIN`)
	for i := range 20000 {
		if _, err := insert.Exec(i, fmt.Sprintf("u%d@example.org", i), fmt.Sprint("city", i%1000)); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(t, e, `COMMIT; CREATE INDEX t_city ON t (city)`)
	full := mustExec(t, e, `SELECT COUNT(*) FROM t WHERE id + 0 = 5`).PagesRead
	for _, c := range []struct {
		query, plan string
		pages       int64
	}{
		{`SELECT * FROM t WHERE id = 777`, "USING PRIMARY KEY (id = 777)", 10},
		{`SELECT * FROM t WHERE email = 'u777@example.org'`, "USING INDEX t_email_key", 16},
		{`SELECT * FROM t WHERE city = 'city7'`, "USING INDEX t_city", 150},
		{`SELECT * FROM t WHERE id > 100 AND id <= 110`, "id > 100 AND id <= 110", 12},
		{`SELECT * FROM t ORDER BY id LIMIT 3`, "SCAN t", 12},
		{`SELECT a.id FROM t a JOIN t b ON b.id = a.id + 1 WHERE a.email = 'u5@example.org'`, "SEARCH t AS b USING PRIMARY KEY", 24},
		{`UPDATE t SET city = 'x' WHERE id = 5`, "USING PRIMARY KEY", 40},
		{`DELETE FROM t WHERE email = 'u6@example.org'`, "USING INDEX", 60},
	} {
		if plan := joinRows(mustExec(t, e, "EXPLAIN "+c.query)); !strings.Contains(plan, c.plan) {
			t.Errorf("%s: plan %s", c.query, plan)
		}
		if got := mustExec(t, e, c.query).PagesRead; got == 0 || got > c.pages {
			t.Errorf("%s read %d pages, want at most %d (a full scan reads %d)", c.query, got, c.pages, full)
		}
	}
}

func TestIndexStatements(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER, b TEXT, c INTEGER UNIQUE, v VECTOR(2));
		INSERT INTO t VALUES (1, 1, 'x', 1, NULL), (2, 1, 'y', 2, NULL), (3, NULL, 'x', NULL, NULL), (4, NULL, 'x', NULL, NULL)`)
	mustExec(t, e, `CREATE UNIQUE INDEX t_ab ON t (a, b); CREATE UNIQUE INDEX IF NOT EXISTS t_ab ON t (a)`)
	if _, err := e.Exec(`INSERT INTO t VALUES (5, 1, 'y', 5, NULL)`); !errors.Is(err, ErrConstraint) || !strings.Contains(err.Error(), "t(a, b)") {
		t.Errorf("duplicate pair: %v", err)
	}
	if _, err := e.Exec(`CREATE UNIQUE INDEX t_a ON t (a)`); !errors.Is(err, ErrConstraint) {
		t.Errorf("unique index over duplicates: %v", err)
	}
	if _, err := e.Exec(`CREATE INDEX T_AB ON t (a)`); !errors.Is(err, ErrIndexExists) {
		t.Errorf("same name: %v", err)
	}
	if _, err := e.Exec(`DROP INDEX nope`); !errors.Is(err, ErrIndexNotFound) {
		t.Errorf("unknown index: %v", err)
	}
	wantError(t, e, `DROP INDEX t_c_key`, "enforces")
	wantError(t, e, `CREATE INDEX i ON t (v)`, "hnsw")
	wantError(t, e, `CREATE INDEX i ON t USING hnsw (a)`, "VECTOR")
	queryCases(t, e, [][2]string{{`SHOW INDEXES FROM t`, "t_c_key|t|c|true|btree, t_ab|t|a, b|true|btree"}})
	mustExec(t, e, `DROP INDEX t_ab; DROP INDEX IF EXISTS t_ab; INSERT INTO t VALUES (5, 1, 'y', 5, NULL); DROP TABLE t; CREATE TABLE t (id INTEGER PRIMARY KEY, c INTEGER UNIQUE)`)
	queryCases(t, e, [][2]string{{`SHOW INDEXES`, "t_c_key|t|c|true|btree"}, {`PRAGMA integrity_check`, "ok"}})
}

func TestCheckFindsDamagedIndexes(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, a INTEGER, v VECTOR(2)); CREATE INDEX t_a ON t (a);
		CREATE INDEX t_v ON t USING hnsw (v); INSERT INTO t VALUES (1, 1, VECTOR(1, 1)), (2, 2, VECTOR(2, 2))`)
	for _, table := range []uint32{1, 2} {
		var victim []byte
		prefix := indexKeyPrefix("t", table)
		if err := e.DB().Scan(append(prefix, 'n'), nil, func(key, _ []byte) bool { victim = bytes.Clone(key); return false }); table == 2 && err != nil {
			t.Fatal(err)
		}
		if table == 1 {
			victim = nil
			_ = e.DB().Scan(prefix, prefixEnd(prefix), func(key, _ []byte) bool { victim = bytes.Clone(key); return false })
		}
		old, err := e.DB().Get(victim)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.DB().Delete(victim); err != nil {
			t.Fatal(err)
		}
		if problems, err := e.Check(); err != nil || len(problems) == 0 {
			t.Errorf("index %d: problems %v, error %v", table, problems, err)
		}
		if err := e.DB().Set(victim, old); err != nil {
			t.Fatal(err)
		}
	}
	queryCases(t, e, [][2]string{{`PRAGMA integrity_check`, "ok"}})
}

// TestOpenVersion1File opens a file written by the first release.
func TestOpenVersion1File(t *testing.T) {
	f, err := os.Open("../db/testdata/format-v1.db.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "old.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	e, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	queryCases(t, e, [][2]string{
		{`SELECT COUNT(*) FROM users`, "100"},
		{`SELECT COUNT(*) FROM notes`, "12"},
		{`SHOW INDEXES FROM users`, "users_email_key|users|email|true|btree"},
		{`PRAGMA integrity_check`, "ok"},
	})
	before := mustExec(t, e, `SELECT MAX(rowid) FROM notes`).Rows[0][0].Int
	cols := mustExec(t, e, `DESCRIBE notes`).Rows
	mustExec(t, e, fmt.Sprintf(`INSERT INTO notes (%s) VALUES ('x')`, cols[0][0]))
	if after := mustExec(t, e, `SELECT MAX(rowid) FROM notes`).Rows[0][0].Int; after <= before {
		t.Errorf("rowid %d after %d", after, before)
	}
}
