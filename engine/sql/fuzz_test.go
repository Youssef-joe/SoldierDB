package sql

import (
	"path/filepath"
	"testing"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// FuzzParse checks that no input crashes the parser.
func FuzzParse(f *testing.F) {
	for _, s := range []string{
		`SELECT DISTINCT a, b.* FROM t AS a LEFT JOIN b ON a.x = b.y WHERE a.x IN (SELECT 1) AND NOT EXISTS (SELECT 2) GROUP BY 1 HAVING COUNT(*) > 1 ORDER BY 1 DESC LIMIT ? OFFSET 2`,
		`CREATE TABLE IF NOT EXISTS t (id INTEGER PRIMARY KEY, v VECTOR(3) NOT NULL, x TEXT UNIQUE DEFAULT 'a''b')`,
		`CREATE UNIQUE INDEX i ON t USING hnsw (v cosine) WITH (m = 4); DROP INDEX IF EXISTS i`,
		`INSERT INTO t (a, b) VALUES ($1, $2), (-1.5e3, NULL); UPDATE t SET a = a + 1 WHERE b BETWEEN 1 AND 2`,
		`ALTER TABLE t ADD COLUMN c REAL; PRAGMA x = 1; EXPLAIN DELETE FROM t; VACUUM; BEGIN CONCURRENT; SHOW INDEXES`,
		"-- comment\nSELECT \"quoted\" /* */",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		stmts, err := Parse(input)
		if err != nil {
			return
		}
		for _, stmt := range stmts {
			if sel, ok := stmt.(*Select); ok {
				for _, item := range sel.Items {
					if item.Expr != nil {
						FormatExpr(item.Expr)
					}
				}
			}
		}
	})
}

// FuzzExec checks that no statement crashes the engine or damages an index.
func FuzzExec(f *testing.F) {
	for _, s := range []string{
		`SELECT a.id, COUNT(*) FROM t a LEFT JOIN t b ON a.i = b.id WHERE a.s LIKE '%x' GROUP BY a.id ORDER BY 2`,
		`UPDATE t SET i = i * 2, id = id + 1 WHERE s > 'a'`,
		`INSERT INTO t VALUES (9, 9, 'z', VECTOR(1, 2))`,
		`DELETE FROM t WHERE id = 1; SELECT (SELECT MAX(i) FROM t x WHERE x.id = t.id) FROM t`,
		`SELECT * FROM t ORDER BY EUCLIDEAN_DISTANCE(v, VECTOR(0, 0)) LIMIT 1`,
		`ALTER TABLE t ADD COLUMN z INTEGER DEFAULT 4; CREATE INDEX q ON t (z, s)`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		e, err := OpenWithOptions(filepath.Join(t.TempDir(), "f.db"), db.Options{NoSync: true})
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, i INTEGER UNIQUE, s TEXT, v VECTOR(2)); CREATE INDEX t_s ON t (s);
			CREATE INDEX t_v ON t USING hnsw (v); INSERT INTO t VALUES (1, 5, 'x', VECTOR(1, 1)), (2, NULL, '', NULL)`)
		_, _ = e.Exec(input)
		if e.InTransaction() {
			mustExec(t, e, `COMMIT`)
		}
		if problems, err := e.Check(); err != nil || len(problems) > 0 {
			t.Fatalf("after %q: %v %v", input, problems, err)
		}
	})
}

// FuzzDecodeRow checks that a damaged row gives an error and not a crash.
func FuzzDecodeRow(f *testing.F) {
	table := &Table{Name: "t", Columns: []Column{
		{Name: "i", Type: IntegerType}, {Name: "r", Type: RealType}, {Name: "s", Type: TextType},
		{Name: "b", Type: BooleanType}, {Name: "v", Type: VectorType, VectorDim: 2}, {Name: "n", Type: TextType, Added: true},
	}}
	row := []Value{IntValue(1), RealValue(2), TextValue("three"), BoolValue(true), VectorValue([]float32{5, 6}), NullValue()}
	data, err := encodeRow(row)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(data)
	f.Add(append(data[:18:18], tagText, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f))
	f.Fuzz(func(t *testing.T, data []byte) {
		row, err := decodeRow(data, table)
		if err != nil {
			return
		}
		if _, err := encodeRow(row); err != nil {
			t.Fatalf("decoded but cannot be encoded: %v", err)
		}
	})
}
