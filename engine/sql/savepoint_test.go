package sql

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

func TestSavepoints(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()

	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER)`)
	mustExec(t, e, `INSERT INTO t VALUES (1, 10)`)

	mustExec(t, e, `BEGIN`)
	mustExec(t, e, `INSERT INTO t VALUES (2, 20)`)
	mustExec(t, e, `SAVEPOINT a`)
	mustExec(t, e, `INSERT INTO t VALUES (3, 30)`)
	mustExec(t, e, `UPDATE t SET v = 99 WHERE id = 1`)
	res := mustExec(t, e, `SELECT id, v FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1", "99"}, {"2", "20"}, {"3", "30"}})

	mustExec(t, e, `ROLLBACK TO SAVEPOINT a`)
	res = mustExec(t, e, `SELECT id, v FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1", "10"}, {"2", "20"}})

	// ROLLBACK TO keeps the savepoint itself, so it can be used again.
	mustExec(t, e, `INSERT INTO t VALUES (4, 40)`)
	mustExec(t, e, `ROLLBACK TO a`)
	res = mustExec(t, e, `SELECT id, v FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1", "10"}, {"2", "20"}})

	mustExec(t, e, `INSERT INTO t VALUES (5, 50)`)
	mustExec(t, e, `RELEASE SAVEPOINT a`)
	mustExec(t, e, `COMMIT`)
	res = mustExec(t, e, `SELECT id, v FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1", "10"}, {"2", "20"}, {"5", "50"}})
}

func TestSavepointNamesCanRepeat(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()

	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY)`)
	mustExec(t, e, `BEGIN`)
	mustExec(t, e, `INSERT INTO t VALUES (1)`)
	mustExec(t, e, `SAVEPOINT a`)
	mustExec(t, e, `INSERT INTO t VALUES (2)`)
	mustExec(t, e, `SAVEPOINT a`)
	mustExec(t, e, `INSERT INTO t VALUES (3)`)

	// ROLLBACK TO and RELEASE find the newest savepoint with the name.
	mustExec(t, e, `ROLLBACK TO a`)
	res := mustExec(t, e, `SELECT id FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1"}, {"2"}})
	mustExec(t, e, `ROLLBACK TO a`)
	res = mustExec(t, e, `SELECT id FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1"}, {"2"}})
	mustExec(t, e, `RELEASE a`)
	// The older savepoint with the same name is still there.
	mustExec(t, e, `ROLLBACK TO a`)
	res = mustExec(t, e, `SELECT id FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1"}})
	mustExec(t, e, `ROLLBACK`)
}

func TestNestedSavepoints(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()

	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY)`)
	mustExec(t, e, `BEGIN`)
	mustExec(t, e, `SAVEPOINT a`)
	mustExec(t, e, `INSERT INTO t VALUES (1)`)
	mustExec(t, e, `SAVEPOINT b`)
	mustExec(t, e, `INSERT INTO t VALUES (2)`)
	mustExec(t, e, `SAVEPOINT c`)
	mustExec(t, e, `INSERT INTO t VALUES (3)`)

	// ROLLBACK TO a undoes everything after it and ends b and c.
	mustExec(t, e, `ROLLBACK TO a`)
	res := mustExec(t, e, `SELECT COUNT(*) FROM t`)
	checkRows(t, res, [][]string{{"0"}})
	for _, q := range []string{`ROLLBACK TO b`, `ROLLBACK TO c`, `RELEASE b`, `RELEASE c`} {
		if _, err := e.Exec(q); !errors.Is(err, ErrSavepointNotFound) {
			t.Fatalf("%s after ROLLBACK TO a = %v, want ErrSavepointNotFound", q, err)
		}
	}

	mustExec(t, e, `INSERT INTO t VALUES (10)`)
	mustExec(t, e, `SAVEPOINT b`)
	mustExec(t, e, `INSERT INTO t VALUES (11)`)
	mustExec(t, e, `SAVEPOINT c`)
	mustExec(t, e, `INSERT INTO t VALUES (12)`)
	// RELEASE b ends b and c but keeps their writes.
	mustExec(t, e, `RELEASE b`)
	if _, err := e.Exec(`ROLLBACK TO c`); !errors.Is(err, ErrSavepointNotFound) {
		t.Fatalf("ROLLBACK TO c after RELEASE b = %v", err)
	}
	res = mustExec(t, e, `SELECT id FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"10"}, {"11"}, {"12"}})
	mustExec(t, e, `ROLLBACK TO a`)
	res = mustExec(t, e, `SELECT COUNT(*) FROM t`)
	checkRows(t, res, [][]string{{"0"}})
	mustExec(t, e, `COMMIT`)
}

func TestSavepointErrors(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()

	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY)`)
	for _, q := range []string{
		`SAVEPOINT a`, `ROLLBACK TO a`, `ROLLBACK TO SAVEPOINT a`,
		`RELEASE a`, `RELEASE SAVEPOINT a`,
	} {
		if _, err := e.Exec(q); !errors.Is(err, ErrNoTransaction) {
			t.Errorf("%s without BEGIN = %v, want ErrNoTransaction", q, err)
		}
	}

	mustExec(t, e, `BEGIN`)
	for _, q := range []string{`ROLLBACK TO a`, `RELEASE a`} {
		if _, err := e.Exec(q); !errors.Is(err, ErrSavepointNotFound) {
			t.Errorf("%s without SAVEPOINT = %v, want ErrSavepointNotFound", q, err)
		}
	}
	mustExec(t, e, `SAVEPOINT a`)
	mustExec(t, e, `COMMIT`)

	// A savepoint does not survive the transaction that made it.
	mustExec(t, e, `BEGIN`)
	if _, err := e.Exec(`ROLLBACK TO a`); !errors.Is(err, ErrSavepointNotFound) {
		t.Errorf("ROLLBACK TO a after COMMIT = %v, want ErrSavepointNotFound", err)
	}
	mustExec(t, e, `ROLLBACK`)
}

func TestSavepointWithFailedStatement(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()

	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY)`)
	mustExec(t, e, `BEGIN`)
	mustExec(t, e, `INSERT INTO t VALUES (1)`)
	mustExec(t, e, `SAVEPOINT a`)
	mustExec(t, e, `INSERT INTO t VALUES (2)`)
	// The failed statement is undone without touching the row before it or the
	// savepoint.
	if _, err := e.Exec(`INSERT INTO t VALUES (1)`); !errors.Is(err, ErrConstraint) {
		t.Fatalf("duplicate insert = %v", err)
	}
	res := mustExec(t, e, `SELECT id FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1"}, {"2"}})
	mustExec(t, e, `ROLLBACK TO a`)
	res = mustExec(t, e, `SELECT id FROM t ORDER BY id`)
	checkRows(t, res, [][]string{{"1"}})
	mustExec(t, e, `COMMIT`)
}

// TestSavepointsRandomNesting runs random writes, savepoints, rollbacks and
// releases in nested transactions, checking the table against a copy kept in
// memory.
func TestSavepointsRandomNesting(t *testing.T) {
	e, _ := openEngine(t)
	defer e.Close()
	mustExec(t, e, `CREATE TABLE t (id INTEGER PRIMARY KEY, v INTEGER)`)

	type frame struct {
		name string
		rows map[int]int
	}
	clone := func(m map[int]int) map[int]int {
		c := make(map[int]int, len(m))
		for k, v := range m {
			c[k] = v
		}
		return c
	}
	topmost := func(frames []frame, name string) int {
		for i := len(frames) - 1; i >= 0; i-- {
			if frames[i].name == name {
				return i
			}
		}
		return -1
	}
	check := func(rows map[int]int) {
		t.Helper()
		res := mustExec(t, e, `SELECT id, v FROM t ORDER BY id`)
		if len(res.Rows) != len(rows) {
			t.Fatalf("row count = %d, want %d: %s", len(res.Rows), len(rows), dumpRows(res.Rows))
		}
		for _, row := range res.Rows {
			id, v := int(row[0].Int), int(row[1].Int)
			if want, ok := rows[id]; !ok || want != v {
				t.Fatalf("id=%d has v=%d, the copy has v=%d (%v): %s", id, v, want, ok, dumpRows(res.Rows))
			}
		}
	}

	rng := rand.New(rand.NewSource(1))
	names := []string{"a", "b", "c"}
	rows := map[int]int{}
	var frames []frame
	nextID := 1

	write := func() {
		switch rng.Intn(3) {
		case 0:
			id, v := nextID, rng.Intn(100)
			nextID++
			mustExec(t, e, fmt.Sprintf(`INSERT INTO t VALUES (%d, %d)`, id, v))
			rows[id] = v
		case 1:
			if len(rows) == 0 {
				return
			}
			ids := make([]int, 0, len(rows))
			for id := range rows {
				ids = append(ids, id)
			}
			sort.Ints(ids)
			id, v := ids[rng.Intn(len(ids))], rng.Intn(100)
			mustExec(t, e, fmt.Sprintf(`UPDATE t SET v = %d WHERE id = %d`, v, id))
			rows[id] = v
		case 2:
			if len(rows) == 0 {
				return
			}
			ids := make([]int, 0, len(rows))
			for id := range rows {
				ids = append(ids, id)
			}
			sort.Ints(ids)
			id := ids[rng.Intn(len(ids))]
			mustExec(t, e, fmt.Sprintf(`DELETE FROM t WHERE id = %d`, id))
			delete(rows, id)
		}
		check(rows)
	}

	for tx := 0; tx < 8; tx++ {
		before := clone(rows)
		mustExec(t, e, `BEGIN`)
		frames = frames[:0]
		steps := 40 + rng.Intn(40)
		for step := 0; step < steps; step++ {
			op := rng.Intn(7)
			switch {
			case op <= 1:
				write()
			case op == 2:
				check(rows)
			case op == 3 && len(frames) < 8:
				name := names[rng.Intn(len(names))]
				mustExec(t, e, fmt.Sprintf(`SAVEPOINT %s`, name))
				frames = append(frames, frame{name: name, rows: clone(rows)})
			case op == 4 && len(frames) > 0:
				name := frames[rng.Intn(len(frames))].name
				if rng.Intn(2) == 0 {
					mustExec(t, e, fmt.Sprintf(`ROLLBACK TO %s`, name))
				} else {
					mustExec(t, e, fmt.Sprintf(`ROLLBACK TO SAVEPOINT %s`, name))
				}
				i := topmost(frames, name)
				rows = clone(frames[i].rows)
				frames = frames[:i+1]
				check(rows)
			case op == 5 && len(frames) > 0:
				name := frames[rng.Intn(len(frames))].name
				if rng.Intn(2) == 0 {
					mustExec(t, e, fmt.Sprintf(`RELEASE %s`, name))
				} else {
					mustExec(t, e, fmt.Sprintf(`RELEASE SAVEPOINT %s`, name))
				}
				frames = frames[:topmost(frames, name)]
				check(rows)
			default:
				write()
			}
		}
		if rng.Intn(2) == 0 {
			mustExec(t, e, `COMMIT`)
		} else {
			mustExec(t, e, `ROLLBACK`)
			rows = before
		}
		check(rows)
	}
}
