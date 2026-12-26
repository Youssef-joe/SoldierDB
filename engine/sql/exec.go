package sql

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// ErrConstraint is returned when a row violates a schema constraint.
var ErrConstraint = errors.New("sql: constraint violation")

// Result is the outcome of executing SQL.
type Result struct {
	Columns []string
	// Types are the column types, 0 where a column has no fixed type.
	Types        []DataType
	Rows         [][]Value
	RowsAffected int
	Message      string
	// PagesRead is the number of database pages the statement looked at.
	PagesRead int64
}

// execStatement runs a statement that works inside a transaction.
func (b *binder) execStatement(stmt Statement) (*Result, error) {
	switch s := stmt.(type) {
	case *CreateTable:
		return b.execCreateTable(s)
	case *DropTable:
		return execDropTable(b.tx, s)
	case *AddColumn:
		return b.execAddColumn(s)
	case *CreateIndex:
		return execCreateIndex(b.tx, s)
	case *DropIndex:
		return execDropIndex(b.tx, s)
	case *Insert:
		return b.execInsert(s)
	case *Select:
		return b.execSelect(s)
	case *Update:
		return b.execUpdate(s)
	case *Delete:
		return b.execDelete(s)
	case *Explain:
		return b.execExplain(s)
	case *ShowTables:
		return execShowTables(b.tx)
	case *ShowIndexes:
		return execShowIndexes(b.tx, s)
	case *Describe:
		return execDescribe(b.tx, s)
	default:
		return nil, fmt.Errorf("sql: unsupported statement %T", stmt)
	}
}

// changesData reports whether a statement needs a writable transaction.
func changesData(stmt Statement) bool {
	switch stmt.(type) {
	case *Select, *Explain, *ShowTables, *ShowIndexes, *Describe:
		return false
	}
	return true
}

func (b *binder) execCreateTable(stmt *CreateTable) (*Result, error) {
	if _, err := LoadTable(b.tx, stmt.Name); err == nil {
		if stmt.IfNotExists {
			return &Result{Message: fmt.Sprintf("table %s already exists", stmt.Name)}, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrTableExists, stmt.Name)
	} else if !errors.Is(err, ErrTableNotFound) {
		return nil, err
	}
	table, err := b.buildTable(stmt)
	if err != nil {
		return nil, err
	}
	if err := addUniqueIndexes(b.tx, table); err != nil {
		return nil, err
	}
	if err := SaveTable(b.tx, table); err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("table %s created", table.Name)}, nil
}

func execDropTable(tx *db.Tx, stmt *DropTable) (*Result, error) {
	table, err := LoadTable(tx, stmt.Name)
	if errors.Is(err, ErrTableNotFound) && stmt.IfExists {
		return &Result{Message: fmt.Sprintf("table %s does not exist", stmt.Name)}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := DropTableSchema(tx, table); err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("table %s dropped", table.Name)}, nil
}

// execAddColumn changes only the schema. The rows stay as they are and get the
// default value when they are read, so the cost does not depend on their number.
func (b *binder) execAddColumn(stmt *AddColumn) (*Result, error) {
	table, err := LoadTable(b.tx, stmt.Table)
	if err != nil {
		return nil, err
	}
	name := stmt.Column.Name
	if _, exists := table.ColumnIndex(name); exists {
		return nil, fmt.Errorf("sql: table %s already has a column %q", table.Name, name)
	}
	if stmt.Column.PrimaryKey || stmt.Column.Unique {
		return nil, fmt.Errorf("sql: ADD COLUMN cannot add a PRIMARY KEY or UNIQUE column; add the column and create a unique index")
	}
	col, err := b.buildColumn(stmt.Column)
	if err != nil {
		return nil, err
	}
	if col.NotNull && col.Default == nil {
		prefix := tableRowPrefix(table.Name)
		empty := true
		if err := b.tx.Scan(prefix, prefixEnd(prefix), func(_, _ []byte) bool { empty = false; return false }); err != nil {
			return nil, err
		}
		if !empty {
			return nil, fmt.Errorf("%w: column %s is NOT NULL and needs a DEFAULT for the existing rows", ErrConstraint, name)
		}
	}
	col.Added = true
	table.Columns = append(table.Columns, col)
	if err := SaveTable(b.tx, table); err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("column %s added to %s", name, table.Name)}, nil
}

func (b *binder) execSelect(stmt *Select) (*Result, error) {
	plan, _, err := b.planSelect(stmt, nil)
	if err != nil {
		return nil, err
	}
	res := &Result{Columns: plan.columns, Types: plan.types}
	err = plan.run(func(row []Value) {
		res.Rows = append(res.Rows, row[:plan.width():plan.width()])
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// run calls fn with every row of the result.
func (p *selectPlan) run(fn func(row []Value)) error {
	if err := p.root.open(&evalContext{}); err != nil {
		return err
	}
	for {
		row, err := p.root.next()
		if err != nil || row == nil {
			return err
		}
		fn(row)
	}
}

func (b *binder) execExplain(stmt *Explain) (*Result, error) {
	x := &explainer{}
	switch s := stmt.Statement.(type) {
	case *Select:
		b.analyze = stmt.Analyze
		plan, _, err := b.planSelect(s, nil)
		if err != nil {
			return nil, err
		}
		if stmt.Analyze && !b.describing {
			// The rows are thrown away, only the numbers are shown.
			if err := plan.run(func([]Value) {}); err != nil {
				return nil, err
			}
		}
		plan.root.explain(x)
	case *Update:
		change, err := b.planUpdate(s)
		if err != nil {
			return nil, err
		}
		x.line("UPDATE %s", change.table.Name)
		x.child(change.rows, change.values...)
	case *Delete:
		table, rows, err := b.planRows(s.Table, s.Where)
		if err != nil {
			return nil, err
		}
		x.line("DELETE FROM %s", table.Name)
		x.child(rows)
	default:
		return nil, fmt.Errorf("sql: EXPLAIN supports SELECT, UPDATE and DELETE")
	}
	res := &Result{Columns: []string{"plan"}, Types: []DataType{TextType}}
	for _, line := range x.lines {
		res.Rows = append(res.Rows, []Value{TextValue(line)})
	}
	return res, nil
}

// insertion is an INSERT with bound values.
type insertion struct {
	table  *Table
	target []int
	rows   [][]Expr
}

func (b *binder) planInsert(stmt *Insert) (*insertion, error) {
	table, err := LoadTable(b.tx, stmt.Table)
	if err != nil {
		return nil, err
	}
	ins := &insertion{table: table}
	if len(stmt.Columns) == 0 {
		ins.target = table.VisibleColumns()
	}
	for _, name := range stmt.Columns {
		idx, ok := table.ColumnIndex(name)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrColumnNotFound, name)
		}
		if slices.Contains(ins.target, idx) {
			return nil, fmt.Errorf("sql: column %q specified more than once", name)
		}
		ins.target = append(ins.target, idx)
	}
	for _, values := range stmt.Rows {
		if len(values) != len(ins.target) {
			return nil, fmt.Errorf("sql: INSERT has %d values for %d columns", len(values), len(ins.target))
		}
		bound, err := b.bindAll(values, nil)
		if err != nil {
			return nil, err
		}
		for i, e := range bound {
			if err := b.typeParam(e, table.Columns[ins.target[i]]); err != nil {
				return nil, err
			}
		}
		ins.rows = append(ins.rows, bound)
	}
	return ins, nil
}

func (b *binder) execInsert(stmt *Insert) (*Result, error) {
	ins, err := b.planInsert(stmt)
	if err != nil {
		return nil, err
	}
	table := ins.table
	ids := &rowIDs{tx: b.tx, table: table}
	w := newTableWriter(b.tx, table)
	for _, exprs := range ins.rows {
		row := make([]Value, len(table.Columns))
		for i, col := range table.Columns {
			row[i] = Value{Type: col.Type, Null: true}
			if col.Default != nil {
				row[i] = *col.Default
			}
		}
		given := make([]bool, len(table.Columns))
		for i, expr := range exprs {
			idx := ins.target[i]
			if row[idx], err = columnValue(expr, &evalContext{}, table.Columns[idx]); err != nil {
				return nil, err
			}
			given[idx] = true
		}
		if table.Columns[table.PK].Hidden {
			if err := ids.assign(row, given[table.PK]); err != nil {
				return nil, err
			}
		}
		if err := checkNotNull(table, row); err != nil {
			return nil, err
		}
		if err := w.insert(row); err != nil {
			return nil, err
		}
	}
	if err := w.finish(); err != nil {
		return nil, err
	}
	if err := ids.save(); err != nil {
		return nil, err
	}
	n := len(ins.rows)
	return &Result{RowsAffected: n, Message: fmt.Sprintf("%d row(s) inserted", n)}, nil
}

// columnValue evaluates an expression and converts the result for a column.
func columnValue(e Expr, ctx *evalContext, col Column) (Value, error) {
	v, err := evalExpr(e, ctx)
	if err != nil {
		return Value{}, err
	}
	if v, err = CoerceColumn(v, col); err != nil {
		return Value{}, fmt.Errorf("sql: column %s: %w", col.Name, err)
	}
	return v, nil
}

func checkNotNull(table *Table, row []Value) error {
	for i, col := range table.Columns {
		if col.NotNull && row[i].Null {
			return fmt.Errorf("%w: column %s cannot be NULL", ErrConstraint, col.Name)
		}
	}
	return nil
}

// rowIDs gives out the keys of a table without a primary key.
type rowIDs struct {
	tx     *db.Tx
	table  *Table
	next   int64 // 0 after the last possible id is used
	loaded bool
	dirty  bool
}

func (r *rowIDs) load() error {
	if r.loaded {
		return nil
	}
	r.loaded = true
	data, err := r.tx.Get(rowIDKey(r.table.Name))
	switch {
	case errors.Is(err, db.ErrNotFound):
		r.next = max(r.table.NextRowID, 0)
		return nil
	case err != nil:
		return err
	case len(data) != 8:
		return fmt.Errorf("sql: the rowid counter of table %s is damaged", r.table.Name)
	}
	r.next = int64(binary.LittleEndian.Uint64(data))
	return nil
}

// assign sets the rowid of a row, or takes note of the one that was given.
func (r *rowIDs) assign(row []Value, given bool) error {
	if err := r.load(); err != nil {
		return err
	}
	if !given {
		if r.next <= 0 {
			return fmt.Errorf("sql: table %s has no rowids left", r.table.Name)
		}
		row[r.table.PK] = IntValue(r.next)
	}
	id := row[r.table.PK]
	if id.Null || r.next <= 0 || id.Int < r.next {
		return nil
	}
	r.dirty = true
	r.next = 0
	if id.Int < math.MaxInt64 {
		r.next = id.Int + 1
	}
	return nil
}

func (r *rowIDs) save() error {
	if !r.dirty {
		return nil
	}
	return r.tx.Set(rowIDKey(r.table.Name), binary.LittleEndian.AppendUint64(nil, uint64(r.next)))
}

// planRows returns the operator that finds the rows of an UPDATE or DELETE.
func (b *binder) planRows(name string, where Expr) (*Table, *scan, error) {
	table, err := LoadTable(b.tx, name)
	if err != nil {
		return nil, nil, err
	}
	s := &scope{}
	if err := s.add(table.Name, "", table); err != nil {
		return nil, nil, err
	}
	cond, err := b.bindCondition(where, s, "WHERE")
	if err != nil {
		return nil, nil, err
	}
	var root operator
	return table, b.planJoins(&root, s, nil, []Expr{nil}, cond), nil
}

// collect reads all rows before the first one is changed, so that a statement
// never sees its own changes.
func collect(rows operator) ([][]Value, error) {
	if err := rows.open(&evalContext{}); err != nil {
		return nil, err
	}
	var list [][]Value
	for {
		row, err := rows.next()
		if err != nil || row == nil {
			return list, err
		}
		list = append(list, row)
	}
}

// change is an UPDATE with bound expressions.
type change struct {
	table   *Table
	rows    *scan
	columns []int
	values  []Expr
}

func (b *binder) planUpdate(stmt *Update) (*change, error) {
	table, rows, err := b.planRows(stmt.Table, stmt.Where)
	if err != nil {
		return nil, err
	}
	c := &change{table: table, rows: rows}
	s := &scope{tables: []scopeTable{{name: table.Name, table: table}}}
	for _, a := range stmt.Assignments {
		idx, ok := table.ColumnIndex(a.Column)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrColumnNotFound, a.Column)
		}
		if slices.Contains(c.columns, idx) {
			return nil, fmt.Errorf("sql: column %q assigned more than once", a.Column)
		}
		value, err := b.bindCondition(a.Value, s, "UPDATE")
		if err != nil {
			return nil, err
		}
		if err := b.typeParam(value, table.Columns[idx]); err != nil {
			return nil, err
		}
		c.columns = append(c.columns, idx)
		c.values = append(c.values, value)
	}
	return c, nil
}

func (b *binder) execUpdate(stmt *Update) (*Result, error) {
	c, err := b.planUpdate(stmt)
	if err != nil {
		return nil, err
	}
	table := c.table
	oldRows, err := collect(c.rows)
	if err != nil {
		return nil, err
	}
	ids := &rowIDs{tx: b.tx, table: table}
	newRows := make([][]Value, len(oldRows))
	for i, old := range oldRows {
		row := slices.Clone(old)
		for j, col := range c.columns {
			if row[col], err = columnValue(c.values[j], &evalContext{row: old}, table.Columns[col]); err != nil {
				return nil, err
			}
		}
		if err := checkNotNull(table, row); err != nil {
			return nil, err
		}
		if table.Columns[table.PK].Hidden && slices.Contains(c.columns, table.PK) {
			if err := ids.assign(row, true); err != nil {
				return nil, err
			}
		}
		newRows[i] = row
	}

	w := newTableWriter(b.tx, table)
	if len(oldRows) > 1 && table.anyUnique(c.columns) {
		// Row by row, "SET n = n + 1" would collide with the next row's old
		// value. Take all rows out first.
		for _, old := range oldRows {
			if err := w.replace(old, nil); err != nil {
				return nil, err
			}
		}
		clear(oldRows)
	}
	for i, row := range newRows {
		if err := w.replace(oldRows[i], row); err != nil {
			return nil, err
		}
	}
	if err := w.finish(); err != nil {
		return nil, err
	}
	if err := ids.save(); err != nil {
		return nil, err
	}
	n := len(newRows)
	return &Result{RowsAffected: n, Message: fmt.Sprintf("%d row(s) updated", n)}, nil
}

// anyUnique reports whether one of the columns must have distinct values.
func (t *Table) anyUnique(columns []int) bool {
	if slices.Contains(columns, t.PK) {
		return true
	}
	for _, idx := range t.Indexes {
		if idx.Unique && slices.ContainsFunc(idx.Columns, func(col int) bool { return slices.Contains(columns, col) }) {
			return true
		}
	}
	return false
}

func (b *binder) execDelete(stmt *Delete) (*Result, error) {
	table, rows, err := b.planRows(stmt.Table, stmt.Where)
	if err != nil {
		return nil, err
	}
	doomed, err := collect(rows)
	if err != nil {
		return nil, err
	}
	w := newTableWriter(b.tx, table)
	for _, row := range doomed {
		if err := w.replace(row, nil); err != nil {
			return nil, err
		}
	}
	if err := w.finish(); err != nil {
		return nil, err
	}
	return &Result{RowsAffected: len(doomed), Message: fmt.Sprintf("%d row(s) deleted", len(doomed))}, nil
}

func execShowTables(tx *db.Tx) (*Result, error) {
	tables, err := ListTables(tx)
	if err != nil {
		return nil, err
	}
	rows := make([][]Value, len(tables))
	for i, table := range tables {
		rows[i] = []Value{TextValue(table.Name)}
	}
	return &Result{Columns: []string{"table"}, Types: []DataType{TextType}, Rows: rows}, nil
}

func yesNo(b bool) Value {
	if b {
		return TextValue("YES")
	}
	return TextValue("NO")
}

func execDescribe(tx *db.Tx, stmt *Describe) (*Result, error) {
	table, err := LoadTable(tx, stmt.Table)
	if err != nil {
		return nil, err
	}
	res := &Result{
		Columns: []string{"column", "type", "nullable", "default", "primary_key"},
		Types:   []DataType{TextType, TextType, TextType, 0, TextType},
	}
	for _, col := range table.Columns {
		defaultValue := NullValue()
		if col.Default != nil {
			defaultValue = *col.Default
		}
		typeName := col.Type.String()
		if col.Type == VectorType {
			typeName = fmt.Sprintf("VECTOR(%d)", col.VectorDim)
		}
		res.Rows = append(res.Rows, []Value{
			TextValue(col.Name), TextValue(typeName), yesNo(!col.NotNull), defaultValue, yesNo(col.PrimaryKey),
		})
	}
	return res, nil
}

// scanRows calls visit for every row of a table, in the order of the primary key.
func scanRows(tx *db.Tx, table *Table, visit func(row []Value) error) error {
	prefix := tableRowPrefix(table.Name)
	var visitErr error
	err := tx.Scan(prefix, prefixEnd(prefix), func(_, value []byte) bool {
		var row []Value
		if row, visitErr = decodeRow(value, table); visitErr == nil {
			visitErr = visit(row)
		}
		return visitErr == nil
	})
	if visitErr != nil {
		return visitErr
	}
	return err
}
