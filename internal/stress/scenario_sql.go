package stress

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/sql"
)

const (
	sqlOpInsert = iota
	sqlOpInsertDuplicate
	sqlOpUpdate
	sqlOpUpdateRange
	sqlOpDelete
	sqlOpSelectPoint
	sqlOpSelectAggregate
	sqlOpBegin
	sqlOpCommit
	sqlOpRollback
)

var sqlOpNames = []string{
	"INSERT", "INSERT duplicate key (must fail)", "UPDATE by id", "UPDATE id range", "DELETE by id",
	"SELECT by id", "SELECT COUNT, SUM", "BEGIN", "COMMIT", "ROLLBACK",
}

const (
	sqlTable         = "items"
	sqlMaxRangeWidth = 40
	sqlPreloadChunk  = 100
)

func sqlScenario() Scenario {
	return Scenario{
		Name:   "sql-mixed",
		Title:  "SQL statements from several clients",
		Proves: "SQL inserts, updates, deletes, queries and transactions give the same answers as a simple reference copy.",
		Description: "Several clients send SQL to one database at the same time: inserts (some with a key that already exists), " +
			"updates of single rows and ranges, deletes, single-row lookups, totals (COUNT and SUM), and groups of statements wrapped " +
			"in BEGIN…COMMIT or BEGIN…ROLLBACK. A plain in-memory copy of the table is updated alongside and every answer is checked " +
			"against it. Every client has a session and a table of its own and nothing keeps the clients from running at the same time, so a " +
			"statement that ends up in another client's transaction, or a conflict between tables that have nothing in common, is a failure.",
		Verified: []string{
			"Every statement reports the right number of affected rows.",
			"Lookups, COUNT and SUM always match the reference copy.",
			"Inserting a duplicate primary key is rejected and changes nothing.",
			"Statements inside an open transaction see that transaction's own changes.",
			"A rolled-back transaction leaves no trace; a committed one is fully visible.",
			"At the end the whole table matches the reference copy, before and after reopening the file.",
		},
		Budget: func(profile Profile) time.Duration { return profile.Duration + 10*time.Second },
		Headline: func(result *ScenarioResult) string {
			return fmt.Sprintf("%s statements checked", formatCount(float64(result.TotalOps)))
		},
		Run: runSQL,
	}
}

// sqlRow is the reference copy of one row. An empty tag stands for NULL.
type sqlRow struct {
	name string
	qty  int64
	tag  string
}

// sqlUndo restores one row when a transaction rolls back.
type sqlUndo struct {
	id      int64
	row     sqlRow
	existed bool
}

// sqlShared is one client: a session, a table that no other client uses, and the
// reference copy of that table.
type sqlShared struct {
	env     *Env
	session *sql.Session
	table   string
	rows    map[int64]sqlRow
	rowCap  int
	maxID   int64
	// undo is non-nil while a BEGIN block is open.
	undo []sqlUndo
	inTx bool
}

func runSQL(env *Env) error {
	profile := env.Profile
	path := env.Path("sql.db")
	options := db.Options{NoSync: true}
	engine, err := sql.OpenWithOptions(path, options)
	if err != nil {
		return err
	}
	rowCap := max(profile.SQLRowCap/profile.SQLWorkers, 20)
	clients := make([]*sqlShared, profile.SQLWorkers)
	for index := range clients {
		session := engine.NewSession()
		session.SetConcurrent(true)
		clients[index] = &sqlShared{
			env: env, session: session, table: fmt.Sprintf("items_%d", index),
			rows: map[int64]sqlRow{}, rowCap: rowCap, maxID: int64(2 * rowCap),
		}
		if err := clients[index].preload(env.RNG(uint64(900 + index))); err != nil {
			engine.Close()
			return err
		}
	}
	env.Configure(
		ConfigItem{"Clients", strconv.Itoa(profile.SQLWorkers)},
		ConfigItem{"Tables", "one per client (id INTEGER PRIMARY KEY, name TEXT NOT NULL, qty INTEGER NOT NULL, tag TEXT), with an index on tag"},
		ConfigItem{"Rows", fmt.Sprintf("up to %d per table, ids 1–%d, starts with %d", rowCap, clients[0].maxID, len(clients[0].rows))},
		ConfigItem{"Concurrency", "a session per client; BEGIN starts a concurrent transaction"},
		ConfigItem{"Durability", syncLabel(false)},
		ConfigItem{"Duration", formatDuration(profile.Duration)},
	)

	meter := env.NewMeter(sqlOpNames...)
	var workers []Worker
	for index, client := range clients {
		rng := env.RNG(uint64(index))
		workers = append(workers, func(ctx context.Context) { client.run(ctx, rng, meter.Worker()) })
	}
	env.Phase(profile.Duration, workers...)
	env.FinishMeter(meter, "", true)

	if env.Panicked() {
		// The engine may hold its lock after a panic; do not touch it again.
		return nil
	}
	for _, client := range clients {
		client.compareTable("the concurrent run")
	}
	if err := engine.Close(); err != nil {
		env.Unexpected("Closing the SQL database failed.", err)
		return nil
	}
	reopened, err := sql.OpenWithOptions(path, options)
	if err != nil {
		env.Unexpected("The SQL database could not be opened again after a clean close.", err)
		return nil
	}
	for _, client := range clients {
		client.session = reopened.NewSession()
		client.compareTable("closing and reopening the file")
		client.checkAggregate(nil)
	}
	if problems, err := reopened.Check(); err != nil || len(problems) > 0 {
		env.Violation("The integrity check found problems after the run.", "%v\n%s", err, strings.Join(problems, "\n"))
	}
	stats := dbStats(reopened.DB(), path)
	env.Update(func(result *ScenarioResult) { result.DB = stats })
	reopened.Close()
	return nil
}

func (shared *sqlShared) preload(rng *rand.Rand) error {
	if _, err := shared.session.Exec(fmt.Sprintf(`CREATE TABLE %[1]s (id INTEGER PRIMARY KEY, name TEXT NOT NULL, qty INTEGER NOT NULL, tag TEXT);
		CREATE INDEX %[1]s_tag ON %[1]s (tag)`, shared.table)); err != nil {
		return fmt.Errorf("create table: %w", err)
	}
	target := shared.rowCap / 2
	ids := rng.Perm(int(shared.maxID))[:target]
	for start := 0; start < len(ids); start += sqlPreloadChunk {
		var values []string
		for _, offset := range ids[start:min(start+sqlPreloadChunk, len(ids))] {
			id := int64(offset + 1)
			row := randomRow(rng, id)
			values = append(values, fmt.Sprintf("(%d, %s, %d, %s)", id, sql.TextValue(row.name).Literal(), row.qty, tagLiteral(row.tag)))
			shared.rows[id] = row
		}
		if _, err := shared.session.Exec("INSERT INTO " + shared.table + " VALUES " + strings.Join(values, ", ")); err != nil {
			return fmt.Errorf("preload: %w", err)
		}
	}
	return nil
}

// randomRow makes row content; some names contain a quote to exercise
// literal escaping.
func randomRow(rng *rand.Rand, id int64) sqlRow {
	name := fmt.Sprintf("item-%d-%d", id, rng.IntN(1000))
	if rng.IntN(10) == 0 {
		name = fmt.Sprintf("o'item %d", id)
	}
	tag := ""
	if rng.IntN(4) > 0 {
		tag = fmt.Sprintf("t%d", rng.IntN(5))
	}
	return sqlRow{name: name, qty: int64(rng.IntN(1000)), tag: tag}
}

func tagLiteral(tag string) string {
	if tag == "" {
		return "NULL"
	}
	return sql.TextValue(tag).Literal()
}

func (shared *sqlShared) run(ctx context.Context, rng *rand.Rand, meter *WorkerMeter) {
	for ctx.Err() == nil {
		roll := rng.IntN(100)
		var ok bool
		switch {
		case roll < 8:
			ok = shared.block(rng, meter, true)
		case roll < 12:
			ok = shared.block(rng, meter, false)
		case roll < 30:
			ok = shared.checkPoint(rng, meter)
		case roll < 36:
			ok = shared.checkAggregate(meter)
		default:
			ok = shared.randomWrite(rng, meter)
		}
		if !ok {
			return
		}
	}
}

// exec runs one statement and records its latency.
func (shared *sqlShared) exec(meter *WorkerMeter, op int, statement string) (*sql.Result, error) {
	start := time.Now()
	result, err := shared.session.Exec(statement)
	if meter != nil {
		meter.Since(op, start, err != nil && op != sqlOpInsertDuplicate)
	}
	return result, err
}

func (shared *sqlShared) randomID(rng *rand.Rand) int64 { return 1 + rng.Int64N(shared.maxID) }

// remember saves a row's state for rollback when a block is open.
func (shared *sqlShared) remember(id int64) {
	if !shared.inTx {
		return
	}
	row, existed := shared.rows[id]
	shared.undo = append(shared.undo, sqlUndo{id: id, row: row, existed: existed})
}

func (shared *sqlShared) randomWrite(rng *rand.Rand, meter *WorkerMeter) bool {
	switch roll := rng.IntN(100); {
	case roll < 40:
		return shared.insert(rng, meter)
	case roll < 70:
		return shared.updateOne(rng, meter)
	case roll < 80:
		return shared.updateRange(rng, meter)
	default:
		return shared.deleteOne(rng, meter)
	}
}

func (shared *sqlShared) insert(rng *rand.Rand, meter *WorkerMeter) bool {
	id := shared.randomID(rng)
	_, exists := shared.rows[id]
	if !exists && len(shared.rows) >= shared.rowCap {
		return shared.deleteOne(rng, meter)
	}
	row := randomRow(rng, id)
	statement := fmt.Sprintf("INSERT INTO %s (id, name, qty, tag) VALUES (%d, %s, %d, %s)", shared.table, id, sql.TextValue(row.name).Literal(), row.qty, tagLiteral(row.tag))
	op := sqlOpInsert
	if exists {
		op = sqlOpInsertDuplicate
	}
	result, err := shared.exec(meter, op, statement)
	if exists {
		if !errors.Is(err, sql.ErrConstraint) {
			shared.env.Violation("Inserting a row with an existing primary key was not rejected.",
				"%s returned err=%v, want a constraint violation", statement, err)
		}
		return shared.verifyRow(id, nil)
	}
	if err != nil {
		shared.env.Unexpected("An INSERT failed.", fmt.Errorf("%s: %w", statement, err))
		return false
	}
	shared.expectAffected(statement, result, 1)
	shared.remember(id)
	shared.rows[id] = row
	return true
}

func (shared *sqlShared) updateOne(rng *rand.Rand, meter *WorkerMeter) bool {
	id := shared.randomID(rng)
	delta := int64(rng.IntN(21) - 10)
	name := fmt.Sprintf("renamed-%d", rng.IntN(1000))
	statement := fmt.Sprintf("UPDATE %s SET qty = qty + %d, name = %s WHERE id = %d", shared.table, delta, sql.TextValue(name).Literal(), id)
	result, err := shared.exec(meter, sqlOpUpdate, statement)
	if err != nil {
		shared.env.Unexpected("An UPDATE failed.", fmt.Errorf("%s: %w", statement, err))
		return false
	}
	row, exists := shared.rows[id]
	if !exists {
		shared.expectAffected(statement, result, 0)
		return true
	}
	shared.expectAffected(statement, result, 1)
	shared.remember(id)
	row.qty += delta
	row.name = name
	shared.rows[id] = row
	return true
}

func (shared *sqlShared) updateRange(rng *rand.Rand, meter *WorkerMeter) bool {
	low := shared.randomID(rng)
	high := low + 1 + rng.Int64N(sqlMaxRangeWidth)
	tag := fmt.Sprintf("r%d", rng.IntN(5))
	statement := fmt.Sprintf("UPDATE %s SET tag = '%s' WHERE id >= %d AND id < %d", shared.table, tag, low, high)
	result, err := shared.exec(meter, sqlOpUpdateRange, statement)
	if err != nil {
		shared.env.Unexpected("A range UPDATE failed.", fmt.Errorf("%s: %w", statement, err))
		return false
	}
	matched := 0
	for id := low; id < high; id++ {
		if row, exists := shared.rows[id]; exists {
			matched++
			shared.remember(id)
			row.tag = tag
			shared.rows[id] = row
		}
	}
	shared.expectAffected(statement, result, matched)
	return true
}

func (shared *sqlShared) deleteOne(rng *rand.Rand, meter *WorkerMeter) bool {
	id := shared.randomID(rng)
	statement := fmt.Sprintf("DELETE FROM %s WHERE id = %d", shared.table, id)
	result, err := shared.exec(meter, sqlOpDelete, statement)
	if err != nil {
		shared.env.Unexpected("A DELETE failed.", fmt.Errorf("%s: %w", statement, err))
		return false
	}
	if _, exists := shared.rows[id]; exists {
		shared.expectAffected(statement, result, 1)
		shared.remember(id)
		delete(shared.rows, id)
	} else {
		shared.expectAffected(statement, result, 0)
	}
	return true
}

func (shared *sqlShared) expectAffected(statement string, result *sql.Result, want int) {
	if result.RowsAffected != want {
		shared.env.Violation("A statement reported the wrong number of changed rows.",
			"%s: RowsAffected = %d, reference says %d", statement, result.RowsAffected, want)
	}
}

func (shared *sqlShared) checkPoint(rng *rand.Rand, meter *WorkerMeter) bool {
	return shared.verifyRow(shared.randomID(rng), meter)
}

// verifyRow selects one row by id and compares it with the reference.
func (shared *sqlShared) verifyRow(id int64, meter *WorkerMeter) bool {
	statement := fmt.Sprintf("SELECT id, name, qty, tag FROM %s WHERE id = %d", shared.table, id)
	result, err := shared.exec(meter, sqlOpSelectPoint, statement)
	if err != nil {
		shared.env.Unexpected("A SELECT failed.", fmt.Errorf("%s: %w", statement, err))
		return false
	}
	shared.env.AddVerified(1)
	want, exists := shared.rows[id]
	if !exists {
		if len(result.Rows) != 0 {
			shared.env.Violation("A lookup found a row that should not exist.", "%s returned %d rows, reference has none", statement, len(result.Rows))
		}
		return true
	}
	if len(result.Rows) != 1 {
		shared.env.Violation("A lookup did not find exactly one row.", "%s returned %d rows, reference has 1", statement, len(result.Rows))
		return true
	}
	if got := rowFromValues(result.Rows[0]); got != want {
		shared.env.Violation("A lookup returned different data than was written.", "%s returned %+v, reference %+v", statement, got, want)
	}
	return true
}

func rowFromValues(values []sql.Value) sqlRow {
	row := sqlRow{}
	if len(values) < 4 {
		return row
	}
	row.name = values[1].Str
	row.qty = values[2].Int
	if !values[3].Null {
		row.tag = values[3].Str
	}
	return row
}

// checkAggregate compares COUNT(*) and SUM(qty) with the reference.
func (shared *sqlShared) checkAggregate(meter *WorkerMeter) bool {
	statement := "SELECT COUNT(*), SUM(qty) FROM " + shared.table
	result, err := shared.exec(meter, sqlOpSelectAggregate, statement)
	if err != nil {
		shared.env.Unexpected("An aggregate SELECT failed.", fmt.Errorf("%s: %w", statement, err))
		return false
	}
	shared.env.AddVerified(1)
	var wantSum int64
	for _, row := range shared.rows {
		wantSum += row.qty
	}
	if len(result.Rows) != 1 || len(result.Rows[0]) != 2 {
		shared.env.Violation("COUNT/SUM returned an unexpected shape.", "%s returned %d rows", statement, len(result.Rows))
		return true
	}
	count, sum := result.Rows[0][0], result.Rows[0][1]
	if count.Int != int64(len(shared.rows)) {
		shared.env.Violation("COUNT(*) disagreed with the reference copy.", "COUNT(*) = %d, reference has %d rows", count.Int, len(shared.rows))
	}
	sumMatches := (sum.Null && len(shared.rows) == 0) || (!sum.Null && sum.Int == wantSum)
	if !sumMatches {
		shared.env.Violation("SUM(qty) disagreed with the reference copy.", "SUM(qty) = %s, reference %d", sum.String(), wantSum)
	}
	return true
}

// block runs BEGIN, a few writes and lookups, then COMMIT or ROLLBACK.
func (shared *sqlShared) block(rng *rand.Rand, meter *WorkerMeter, commit bool) bool {
	if _, err := shared.exec(meter, sqlOpBegin, "BEGIN"); err != nil {
		shared.env.Unexpected("BEGIN failed.", err)
		return false
	}
	shared.inTx = true
	shared.undo = shared.undo[:0]
	ok := true
	statements := 2 + rng.IntN(4)
	for range statements {
		if !shared.randomWrite(rng, meter) {
			ok = false
			break
		}
		// Reads inside the block must see the block's own changes.
		if rng.IntN(2) == 0 && !shared.checkPoint(rng, meter) {
			ok = false
			break
		}
	}
	if ok && rng.IntN(2) == 0 {
		ok = shared.checkAggregate(meter)
	}
	shared.inTx = false
	if !ok || !commit {
		if _, err := shared.exec(meter, sqlOpRollback, "ROLLBACK"); err != nil {
			shared.env.Unexpected("ROLLBACK failed.", err)
			return false
		}
		shared.undoChanges()
		// Nothing of the block may remain.
		return ok && shared.checkAggregate(meter) && shared.verifyUndone(meter)
	}
	if _, err := shared.exec(meter, sqlOpCommit, "COMMIT"); err != nil {
		shared.env.Unexpected("COMMIT failed.", err)
		return false
	}
	return true
}

func (shared *sqlShared) undoChanges() {
	for index := len(shared.undo) - 1; index >= 0; index-- {
		entry := shared.undo[index]
		if entry.existed {
			shared.rows[entry.id] = entry.row
		} else {
			delete(shared.rows, entry.id)
		}
	}
}

// verifyUndone checks every row the rolled-back block touched.
func (shared *sqlShared) verifyUndone(meter *WorkerMeter) bool {
	seen := map[int64]bool{}
	for _, entry := range shared.undo {
		if seen[entry.id] {
			continue
		}
		seen[entry.id] = true
		if !shared.verifyRow(entry.id, meter) {
			return false
		}
	}
	return true
}

// compareTable reads the whole table and compares it with the reference.
func (shared *sqlShared) compareTable(stage string) {
	result, err := shared.session.Exec("SELECT id, name, qty, tag FROM " + shared.table + " ORDER BY id")
	if err != nil {
		shared.env.Unexpected("Reading the whole table failed.", err)
		return
	}
	shared.env.AddVerified(uint64(len(result.Rows)))
	ids := make([]int64, 0, len(shared.rows))
	for id := range shared.rows {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	var details []string
	mismatches := 0
	if len(result.Rows) != len(ids) {
		mismatches++
		details = append(details, fmt.Sprintf("table has %d rows, reference %d", len(result.Rows), len(ids)))
	}
	for index := 0; index < min(len(ids), len(result.Rows)); index++ {
		values := result.Rows[index]
		got := rowFromValues(values)
		if values[0].Int != ids[index] || got != shared.rows[ids[index]] {
			mismatches++
			if len(details) < maxMismatchDetails {
				details = append(details, fmt.Sprintf("row %d: id %d %+v, reference id %d %+v", index, values[0].Int, got, ids[index], shared.rows[ids[index]]))
			}
		}
	}
	if mismatches > 0 {
		shared.env.Violation(fmt.Sprintf("After %s the table did not match the reference copy.", stage),
			"%d differences:\n%s", mismatches, strings.Join(details, "\n"))
	}
}
