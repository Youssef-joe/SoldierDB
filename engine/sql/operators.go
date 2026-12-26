package sql

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"
	"time"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// ErrInterrupted is returned by a statement that Session.Interrupt has stopped.
var ErrInterrupted = errors.New("sql: interrupted")

// operator is a step of a query. Rows are pulled through the tree one at a time,
// so a LIMIT stops the scan below it early and only operators that need all of
// their input (sorting, grouping) hold rows in memory.
type operator interface {
	// open starts from the beginning, also after an earlier run. The context has
	// the row of the enclosing query as its outer row. When the operator is the
	// right side of a join, its own row holds the columns of the left side.
	open(ctx *evalContext) error
	// next returns the next row, or nil at the end. The caller may keep the row.
	next() ([]Value, error)
	explain(x *explainer)
}

// matches reports whether all conditions are true. NULL counts as false.
func matches(conds []Expr, ctx *evalContext) (bool, error) {
	for _, cond := range conds {
		v, err := evalExpr(cond, ctx)
		if err != nil {
			return false, err
		}
		if truth, known := Truthy(v); !known || !truth {
			return false, nil
		}
	}
	return true, nil
}

// oneRow is the input of a SELECT without FROM.
type oneRow struct{ done bool }

func (o *oneRow) open(*evalContext) error { o.done = false; return nil }

func (o *oneRow) next() ([]Value, error) {
	if o.done {
		return nil, nil
	}
	o.done = true
	return []Value{}, nil
}

// scan reads the rows of one table. In a join, its rows have room for the columns
// of the tables before it.
type scan struct {
	b      *binder
	table  *Table
	name   string
	offset int
	path   accessPath
	filter []Expr

	ctx    evalContext
	prefix []byte
	cursor *db.Cursor
	byPK   bool   // the cursor is on the rows and not on an index
	point  []byte // the key of the only row, instead of a cursor
}

func (s *scan) open(ctx *evalContext) error {
	s.ctx = evalContext{outer: ctx.outer}
	s.prefix = tableRowPrefix(s.table.Name)
	s.cursor, s.point = nil, nil
	s.byPK = s.path.index == nil

	start, end, ok, err := s.bounds(ctx)
	if err != nil {
		return err
	}
	if !ok {
		// The values cannot be compared as keys. Read everything and let the
		// filter decide, or fail with the proper message.
		s.byPK = true
		start, end = s.prefix, prefixEnd(s.prefix)
	}
	if start == nil {
		return nil // compared with NULL, so nothing can match
	}
	if s.byPK && ok && len(s.path.eq) == 1 {
		s.point = start
		return nil
	}
	s.cursor, err = s.b.tx.Cursor(start, end)
	return err
}

// keyValue converts a value to the type of a column if comparing the results is
// the same as comparing the originals.
func keyValue(v Value, typ DataType) (Value, bool) {
	switch {
	case v.Null || v.Type == typ:
		return v, true
	case typ == RealType && v.Type == IntegerType:
		return RealValue(float64(v.Int)), true
	case typ == IntegerType && v.Type == RealType:
		// Beyond 2^53 several integers are equal to the same REAL.
		if v.Real == math.Trunc(v.Real) && math.Abs(v.Real) < 1<<53 {
			return IntValue(int64(v.Real)), true
		}
	}
	return v, false
}

// bounds returns the keys that the access path covers. ok is false if the path
// cannot be used with the actual values, start is nil if no row can match.
func (s *scan) bounds(ctx *evalContext) (start, end []byte, ok bool, err error) {
	path := &s.path
	base := s.prefix
	columns := []int{s.table.PK}
	encode := func(key []byte, v Value) ([]byte, bool, error) {
		pk, err := encodePK(v)
		return append(slices.Clone(key), pk...), true, err
	}
	// after returns the first key behind all those that belong to a value.
	after := func(key []byte) []byte { return append(slices.Clone(key), 0) }
	if path.index != nil {
		base = indexKeyPrefix(s.table.Name, path.index.ID)
		columns = path.index.Columns
		encode = func(key []byte, v Value) ([]byte, bool, error) { return rangeKey(slices.Clone(key), v) }
		after = prefixEnd
	} else if !path.pk {
		return base, prefixEnd(base), true, nil
	}

	value := func(e Expr, col int) (Value, bool, error) {
		v, err := evalExpr(e, ctx)
		if err != nil {
			return v, false, err
		}
		v, ok := keyValue(v, s.table.Columns[col].Type)
		return v, ok, nil
	}

	key := base
	for i, e := range path.eq {
		v, ok, err := value(e, columns[i])
		if err != nil || !ok || v.Null {
			return nil, nil, err != nil || ok, err
		}
		if path.index != nil {
			key, err = appendKey(slices.Clone(key), v)
		} else {
			key, _, err = encode(key, v)
		}
		if err != nil {
			return nil, nil, false, err
		}
	}
	if path.low == nil && path.high == nil {
		if path.index == nil {
			return key, after(key), true, nil
		}
		return key, prefixEnd(key), true, nil
	}

	col := columns[len(path.eq)]
	start, end = key, prefixEnd(key)
	if path.index != nil {
		start = append(slices.Clone(key), keyPresent) // leaves out NULL
	}
	if path.low != nil {
		v, ok, err := value(path.low.expr, col)
		if err != nil || !ok || v.Null {
			return nil, nil, err != nil || ok, err
		}
		encoded, exact, err := encode(key, v)
		if err != nil {
			return nil, nil, false, err
		}
		if start = encoded; exact && !path.low.inclusive {
			start = after(encoded)
		}
	}
	if path.high != nil {
		v, ok, err := value(path.high.expr, col)
		if err != nil || !ok || v.Null {
			return nil, nil, err != nil || ok, err
		}
		encoded, exact, err := encode(key, v)
		if err != nil {
			return nil, nil, false, err
		}
		if end = encoded; !exact || path.high.inclusive {
			end = after(encoded)
		}
	}
	return start, end, true, nil
}

func (s *scan) next() ([]Value, error) {
	for {
		if s.b.interrupt != nil && s.b.interrupt.Load() {
			return nil, ErrInterrupted
		}
		data, err := s.fetch()
		if err != nil || data == nil {
			return nil, err
		}
		row, keep, err := s.decode(data)
		if err != nil {
			return nil, err
		}
		if keep {
			return row, nil
		}
	}
}

// fetch returns the next stored row, or nil at the end.
func (s *scan) fetch() ([]byte, error) {
	if s.point != nil {
		data, err := s.b.tx.Get(s.point)
		s.point = nil
		if errors.Is(err, db.ErrNotFound) {
			return nil, nil
		}
		return data, err
	}
	if s.cursor == nil {
		return nil, nil
	}
	key, value, err := s.cursor.Next()
	if err != nil || key == nil {
		s.cursor = nil
		return nil, err
	}
	if s.byPK {
		return value, nil
	}
	data, err := s.b.tx.Get(slices.Concat(s.prefix, value))
	if errors.Is(err, db.ErrNotFound) {
		return nil, fmt.Errorf("sql: index %s is damaged: it points to a missing row", s.path.index.Name)
	}
	return data, err
}

func (s *scan) decode(data []byte) (row []Value, keep bool, err error) {
	row = make([]Value, s.offset+len(s.table.Columns))
	if err := decodeInto(row[s.offset:], data, s.table); err != nil {
		return nil, false, err
	}
	s.ctx.row = row
	keep, err = matches(s.filter, &s.ctx)
	return row, keep, err
}

// vectorScan returns the rows closest to a vector. It does not sort them: a
// sorter above it does, by the exact distance.
type vectorScan struct {
	scan  *scan
	index *Index
	query Expr
	fetch int
	ef    int
	// nullsFirst is set if rows without a vector belong at the top of the result.
	nullsFirst bool

	exact bool
	rows  [][]Value
}

func (v *vectorScan) open(ctx *evalContext) error {
	v.rows, v.exact = nil, false
	done, err := v.search(ctx)
	if err != nil || done {
		return err
	}
	// The index is no help. Calculate all distances.
	v.exact = true
	return v.scan.open(ctx)
}

// search looks for the rows with the index. It returns false if it cannot
// guarantee to find enough of them.
func (v *vectorScan) search(ctx *evalContext) (bool, error) {
	query, err := evalExpr(v.query, ctx)
	if err != nil {
		return false, err
	}
	s := v.scan
	if query.Null || query.Type != VectorType || len(query.Vector) != s.table.Columns[v.index.Columns[0]].VectorDim {
		return false, nil
	}
	if v.index.Metric == metricCosine && !slices.ContainsFunc(query.Vector, func(x float32) bool { return x != 0 }) {
		return false, nil
	}
	g, err := openGraph(s.b.tx, s.table, v.index)
	if err != nil {
		return false, err
	}
	if g.meta.nulls > 0 && v.nullsFirst {
		return false, nil
	}

	// When another index narrows the table down to a few rows, comparing them
	// all is both faster and exact.
	if s.path.pk || s.path.index != nil {
		few := max(1000, 10*min(v.fetch, math.MaxInt/10))
		if err := s.open(ctx); err != nil {
			return false, err
		}
		for len(v.rows) <= few {
			row, err := s.next()
			if err != nil {
				return false, err
			}
			if row == nil {
				return true, nil
			}
			v.rows = append(v.rows, row)
		}
	}

	// Otherwise search the graph and drop what the filter rejects. If too few
	// rows are left, search wider, by as much as the share of rejected rows
	// suggests. Reading the nodes of a graph in random order costs several times
	// as much as scanning, so beyond an eighth of the table a scan is cheaper.
	s.ctx = evalContext{outer: ctx.outer}
	s.prefix = tableRowPrefix(s.table.Name)
	live := int(g.meta.live)
	need := v.fetch
	if g.meta.nulls == 0 {
		need = min(need, live)
	}
	for ef := max(v.ef, v.fetch); ; {
		if ef > live/8 && len(s.filter) > 0 {
			return false, nil
		}
		if s.b.interrupt != nil && s.b.interrupt.Load() {
			return false, ErrInterrupted
		}
		keys, err := g.search(query.Vector, ef)
		if err != nil {
			return false, err
		}
		v.rows = v.rows[:0]
		for _, pk := range keys {
			data, err := s.b.tx.Get(slices.Concat(s.prefix, pk))
			if errors.Is(err, db.ErrNotFound) {
				return false, g.corrupt("it points to a missing row")
			}
			if err != nil {
				return false, err
			}
			row, keep, err := s.decode(data)
			if err != nil {
				return false, err
			}
			if keep {
				v.rows = append(v.rows, row)
			}
		}
		if len(v.rows) >= need {
			return true, nil
		}
		if ef >= live || len(v.rows) == 0 {
			return false, nil
		}
		ef = max(2*ef, int(1.5*float64(ef)*float64(need)/float64(len(v.rows))))
	}
}

func (v *vectorScan) next() ([]Value, error) {
	if v.exact {
		return v.scan.next()
	}
	if len(v.rows) == 0 {
		return nil, nil
	}
	row := v.rows[0]
	v.rows = v.rows[1:]
	return row, nil
}

// nestedLoop joins every row of the left side with the matching rows of the
// right side.
type nestedLoop struct {
	left  operator
	right operator
	scan  *scan // the scan behind right
	on    []Expr
	outer bool // LEFT JOIN
	// repeat is set when the right side is the same for every left row. It is
	// then read once and kept.
	repeat bool

	ctx     evalContext // its row is the current left row
	kept    [][]Value
	filled  bool
	pos     int
	matched bool
}

func (j *nestedLoop) open(ctx *evalContext) error {
	j.ctx = evalContext{outer: ctx.outer}
	j.kept, j.filled = nil, false
	return j.left.open(ctx)
}

func (j *nestedLoop) openRight() error {
	j.pos = 0
	if j.filled {
		return nil
	}
	if err := j.right.open(&j.ctx); err != nil || !j.repeat {
		return err
	}
	for {
		row, err := j.right.next()
		if err != nil {
			return err
		}
		if row == nil {
			j.filled = true
			return nil
		}
		j.kept = append(j.kept, row)
	}
}

func (j *nestedLoop) nextRight() ([]Value, error) {
	if !j.repeat {
		return j.right.next()
	}
	if j.pos == len(j.kept) {
		return nil, nil
	}
	if b := j.scan.b; b.interrupt != nil && b.interrupt.Load() {
		return nil, ErrInterrupted
	}
	j.pos++
	return slices.Clone(j.kept[j.pos-1]), nil
}

func (j *nestedLoop) next() ([]Value, error) {
	for {
		if j.ctx.row == nil {
			row, err := j.left.next()
			if err != nil || row == nil {
				return nil, err
			}
			j.ctx.row = row
			j.matched = false
			if err := j.openRight(); err != nil {
				return nil, err
			}
		}
		row, err := j.nextRight()
		if err != nil {
			return nil, err
		}
		if row == nil {
			left := j.ctx.row
			j.ctx.row = nil
			if !j.outer || j.matched {
				continue
			}
			row = slices.Clone(left)
			for _, col := range j.scan.table.Columns {
				row = append(row, Value{Type: col.Type, Null: true})
			}
			return row, nil
		}
		copy(row[:j.scan.offset], j.ctx.row)
		keep, err := matches(j.on, &evalContext{row: row, outer: j.ctx.outer})
		if err != nil {
			return nil, err
		}
		if keep {
			j.matched = true
			return row, nil
		}
	}
}

// filter keeps the rows for which all conditions are true.
type filter struct {
	input operator
	conds []Expr
	ctx   evalContext
}

func (f *filter) open(ctx *evalContext) error {
	f.ctx = evalContext{outer: ctx.outer}
	return f.input.open(ctx)
}

func (f *filter) next() ([]Value, error) {
	for {
		row, err := f.input.next()
		if err != nil || row == nil {
			return nil, err
		}
		f.ctx.row = row
		if keep, err := matches(f.conds, &f.ctx); err != nil {
			return nil, err
		} else if keep {
			return row, nil
		}
	}
}

// project calculates the output columns.
type project struct {
	input operator
	exprs []Expr
	ctx   evalContext
}

func (p *project) open(ctx *evalContext) error {
	p.ctx = evalContext{outer: ctx.outer}
	return p.input.open(ctx)
}

func (p *project) next() ([]Value, error) {
	row, err := p.input.next()
	if err != nil || row == nil {
		return nil, err
	}
	p.ctx.row = row
	out := make([]Value, len(p.exprs))
	for i, e := range p.exprs {
		if out[i], err = evalExpr(e, &p.ctx); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// rowKeyForValues returns a string that is equal for equal rows.
func rowKeyForValues(values []Value) string {
	var b strings.Builder
	for _, v := range values {
		k := v.Key()
		fmt.Fprintf(&b, "%d:%s", len(k), k)
	}
	return b.String()
}

// distinct drops rows whose first width columns were seen before.
type distinct struct {
	input operator
	width int
	seen  map[string]bool
}

func (d *distinct) open(ctx *evalContext) error {
	d.seen = make(map[string]bool)
	return d.input.open(ctx)
}

func (d *distinct) next() ([]Value, error) {
	for {
		row, err := d.input.next()
		if err != nil || row == nil {
			return nil, err
		}
		if key := rowKeyForValues(row[:d.width]); !d.seen[key] {
			d.seen[key] = true
			return row, nil
		}
	}
}

type sortKey struct {
	index int
	desc  bool
}

// sorter returns its input in order. Rows that compare equal stay in the order
// they came in.
type sorter struct {
	input operator
	keys  []sortKey
	names []OrderItem // for EXPLAIN
	fetch int         // how many rows are needed, or -1 for all

	rows   [][]Value
	sorted bool
}

func (s *sorter) open(ctx *evalContext) error {
	s.rows, s.sorted = nil, false
	return s.input.open(ctx)
}

func (s *sorter) compare(a, b []Value) int {
	for _, key := range s.keys {
		if cmp := CompareOrder(a[key.index], b[key.index]); cmp != 0 {
			if key.desc {
				return -cmp
			}
			return cmp
		}
	}
	return 0
}

func (s *sorter) next() ([]Value, error) {
	if !s.sorted {
		for {
			row, err := s.input.next()
			if err != nil {
				return nil, err
			}
			if row == nil {
				break
			}
			s.rows = append(s.rows, row)
			// With a LIMIT only the best rows have to stay in memory.
			if s.fetch >= 0 && len(s.rows) >= 1024 && len(s.rows)/2 >= s.fetch {
				slices.SortStableFunc(s.rows, s.compare)
				clear(s.rows[s.fetch:])
				s.rows = s.rows[:s.fetch]
			}
		}
		slices.SortStableFunc(s.rows, s.compare)
		s.sorted = true
	}
	if len(s.rows) == 0 {
		return nil, nil
	}
	row := s.rows[0]
	s.rows = s.rows[1:]
	return row, nil
}

// limiter skips the first offset rows and stops after limit rows, unless that is
// negative.
type limiter struct {
	input         operator
	limit, offset int
	skipped, sent int
}

func (l *limiter) open(ctx *evalContext) error {
	l.skipped, l.sent = 0, 0
	return l.input.open(ctx)
}

func (l *limiter) next() ([]Value, error) {
	if l.sent == l.limit {
		return nil, nil
	}
	for ; l.skipped < l.offset; l.skipped++ {
		if row, err := l.input.next(); err != nil || row == nil {
			return nil, err
		}
	}
	l.sent++
	return l.input.next()
}

// aggregate groups its input and calculates the aggregate functions. An output
// row is the first row of the group followed by the results, so expressions keep
// their column positions and find the results behind them.
type aggregate struct {
	input   operator
	groupBy []Expr
	calls   []*FuncCall
	width   int // columns in an input row

	groups []*group
}

type group struct {
	row  []Value
	accs []accumulator
}

// extract replaces the aggregate functions in e with references to their results.
func (a *aggregate) extract(e Expr) Expr {
	switch x := e.(type) {
	case *FuncCall:
		if isAggregateName(x.Name) {
			a.calls = append(a.calls, x)
			typ, _ := exprType(x)
			return &boundColumn{index: a.width + len(a.calls) - 1, name: FormatExpr(x), typ: typ}
		}
		for i := range x.Args {
			x.Args[i] = a.extract(x.Args[i])
		}
	case *Unary:
		x.Operand = a.extract(x.Operand)
	case *Cast:
		x.Operand = a.extract(x.Operand)
	case *Binary:
		x.Left, x.Right = a.extract(x.Left), a.extract(x.Right)
	case *IsNull:
		x.Operand = a.extract(x.Operand)
	case *Between:
		x.Operand, x.Low, x.High = a.extract(x.Operand), a.extract(x.Low), a.extract(x.High)
	case *Like:
		x.Operand, x.Pattern = a.extract(x.Operand), a.extract(x.Pattern)
	case *In:
		x.Operand = a.extract(x.Operand)
		for i := range x.List {
			x.List[i] = a.extract(x.List[i])
		}
	case *boundSubquery:
		if x.operand != nil {
			x.operand = a.extract(x.operand)
		}
	}
	return e
}

func (a *aggregate) open(ctx *evalContext) error {
	a.groups = nil
	if err := a.input.open(ctx); err != nil {
		return err
	}
	index := make(map[string]*group)
	rowCtx := &evalContext{outer: ctx.outer}
	key := make([]Value, len(a.groupBy))
	for {
		row, err := a.input.next()
		if err != nil {
			return err
		}
		if row == nil {
			break
		}
		rowCtx.row = row
		for i, e := range a.groupBy {
			if key[i], err = evalExpr(e, rowCtx); err != nil {
				return err
			}
		}
		k := rowKeyForValues(key)
		g := index[k]
		if g == nil {
			g = &group{row: row, accs: make([]accumulator, len(a.calls))}
			index[k] = g
			a.groups = append(a.groups, g)
		}
		for i, call := range a.calls {
			v := IntValue(1)
			if !call.Star {
				if v, err = evalExpr(call.Args[0], rowCtx); err != nil {
					return err
				}
			}
			if err := g.accs[i].add(call.Name, v); err != nil {
				return err
			}
		}
	}
	if len(a.groups) == 0 && len(a.groupBy) == 0 {
		// Without GROUP BY there is one group, even if it is empty.
		g := &group{row: make([]Value, a.width), accs: make([]accumulator, len(a.calls))}
		for i := range g.row {
			g.row[i] = NullValue()
		}
		a.groups = append(a.groups, g)
	}
	return nil
}

func (a *aggregate) next() ([]Value, error) {
	if len(a.groups) == 0 {
		return nil, nil
	}
	g := a.groups[0]
	a.groups = a.groups[1:]
	row := make([]Value, a.width, a.width+len(a.calls))
	copy(row, g.row)
	for i, call := range a.calls {
		v, err := g.accs[i].result(call.Name)
		if err != nil {
			return nil, err
		}
		row = append(row, v)
	}
	return row, nil
}

// accumulator is the state of one aggregate function for one group.
type accumulator struct {
	count  int64
	real   float64
	isReal bool
	// The sum of integers has 128 bits. It may leave the range of INTEGER on the
	// way as long as the result is inside.
	hi int64
	lo uint64
	// best is the smallest or largest value so far.
	best Value
}

func (a *accumulator) add(name string, v Value) error {
	if v.Null {
		return nil
	}
	a.count++
	switch name {
	case "SUM", "AVG":
		if !v.numeric() {
			return fmt.Errorf("sql: %s requires a numeric argument", name)
		}
		a.real += v.asFloat()
		if v.Type == RealType {
			a.isReal = true
			return nil
		}
		var carry uint64
		a.lo, carry = bits.Add64(a.lo, uint64(v.Int), 0)
		a.hi += v.Int>>63 + int64(carry)
	case "MIN", "MAX":
		if a.count == 1 {
			a.best = v
			return nil
		}
		cmp, err := CompareValues(v, a.best)
		if err != nil {
			return err
		}
		if (name == "MIN" && cmp < 0) || (name == "MAX" && cmp > 0) {
			a.best = v
		}
	}
	return nil
}

func (a *accumulator) result(name string) (Value, error) {
	if name == "COUNT" {
		return IntValue(a.count), nil
	}
	if a.count == 0 {
		return NullValue(), nil
	}
	switch name {
	case "SUM":
		if a.isReal {
			return RealValue(a.real), nil
		}
		if a.hi != int64(a.lo)>>63 {
			return Value{}, fmt.Errorf("%w in SUM", ErrOverflow)
		}
		return IntValue(int64(a.lo)), nil
	case "AVG":
		return RealValue(a.real / float64(a.count)), nil
	default:
		return a.best, nil
	}
}

// measured counts what the operator below it does, for EXPLAIN ANALYZE. Time and
// pages include the operators further down, because next calls them.
type measured struct {
	input operator
	tx    *db.Tx
	runs  int // calls of open: the right side of a join and a subquery can run often
	rows  int // of all runs together
	pages int64
	time  time.Duration
}

func (m *measured) open(ctx *evalContext) error {
	m.runs++
	start, pages := time.Now(), m.tx.PagesRead()
	err := m.input.open(ctx)
	m.time += time.Since(start)
	m.pages += m.tx.PagesRead() - pages
	return err
}

func (m *measured) next() ([]Value, error) {
	start, pages := time.Now(), m.tx.PagesRead()
	row, err := m.input.next()
	m.time += time.Since(start)
	m.pages += m.tx.PagesRead() - pages
	if row != nil {
		m.rows++
	}
	return row, err
}

// explain adds the numbers to the first line of the operator, the others belong
// to operators and subqueries below it.
func (m *measured) explain(x *explainer) {
	at := len(x.lines)
	m.input.explain(x)
	x.lines[at] += " " + m.String()
}

func (m *measured) String() string {
	if m.runs == 0 {
		return "(not run)"
	}
	count := func(n int64, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	rows := count(int64(m.rows), "row")
	if m.runs > 1 {
		rows += fmt.Sprintf(" in %d runs", m.runs)
	}
	return fmt.Sprintf("(%s, %.3f ms, %s)", rows, float64(m.time.Microseconds())/1000, count(m.pages, "page"))
}

// explainer collects the lines of an EXPLAIN.
type explainer struct {
	lines []string
	depth int
}

func (x *explainer) line(format string, args ...any) {
	x.lines = append(x.lines, strings.Repeat("  ", x.depth)+fmt.Sprintf(format, args...))
}

// child explains an input of the current operator, and the subqueries in exprs.
func (x *explainer) child(input operator, exprs ...Expr) {
	x.depth++
	if input != nil {
		input.explain(x)
	}
	for _, e := range exprs {
		walk(e, func(e Expr) bool {
			if sub, ok := e.(*boundSubquery); ok {
				if sub.correlated {
					x.line("SUBQUERY for every row")
				} else {
					x.line("SUBQUERY once")
				}
				x.child(sub.plan.root)
			}
			return true
		})
	}
	x.depth--
}

func formatConds(conds []Expr) string {
	parts := make([]string, len(conds))
	for i, cond := range conds {
		parts[i] = FormatExpr(cond)
	}
	return strings.Join(parts, " AND ")
}

func (o *oneRow) explain(x *explainer) { x.line("ONE ROW") }

func (s *scan) describe() string {
	name := s.table.Name
	if !strings.EqualFold(name, s.name) {
		name += " AS " + s.name
	}
	var how string
	columns := []int{s.table.PK}
	switch {
	case s.path.index != nil:
		columns = s.path.index.Columns
		how = "INDEX " + s.path.index.Name
	case s.path.pk:
		how = "PRIMARY KEY"
	default:
		return "SCAN " + name
	}
	var parts []string
	for i, e := range s.path.eq {
		parts = append(parts, s.table.Columns[columns[i]].Name+" = "+FormatExpr(e))
	}
	limit := func(b *bound, op string) {
		if b == nil {
			return
		}
		if b.inclusive {
			op += "="
		}
		parts = append(parts, s.table.Columns[columns[len(s.path.eq)]].Name+" "+op+" "+FormatExpr(b.expr))
	}
	limit(s.path.low, ">")
	limit(s.path.high, "<")
	return fmt.Sprintf("SEARCH %s USING %s (%s)", name, how, strings.Join(parts, " AND "))
}

func (s *scan) explain(x *explainer) {
	line := s.describe()
	if len(s.filter) > 0 {
		line += " FILTER " + formatConds(s.filter)
	}
	x.line("%s", line)
	x.child(nil, s.filter...)
}

func (v *vectorScan) explain(x *explainer) {
	line := fmt.Sprintf("NEAREST %d IN %s USING INDEX %s", v.fetch, v.scan.table.Name, v.index.Name)
	if len(v.scan.filter) > 0 {
		line += " FILTER " + formatConds(v.scan.filter)
	}
	x.line("%s", line)
	if v.scan.path.pk || v.scan.path.index != nil {
		x.depth++
		x.line("OR IF THAT GIVES FEW ROWS: %s", v.scan.describe())
		x.depth--
	}
	x.child(nil, append(slices.Clone(v.scan.filter), v.query)...)
}

func (j *nestedLoop) explain(x *explainer) {
	line := "JOIN"
	if j.outer {
		line = "LEFT JOIN"
	}
	if len(j.on) > 0 {
		line += " ON " + formatConds(j.on)
	}
	x.line("%s", line)
	x.child(j.left)
	x.child(j.right, j.on...)
}

func (f *filter) explain(x *explainer) {
	x.line("FILTER %s", formatConds(f.conds))
	x.child(f.input, f.conds...)
}

// project has no line of its own, every SELECT has one.
func (p *project) explain(x *explainer) {
	p.input.explain(x)
	x.child(nil, p.exprs...)
}

func (d *distinct) explain(x *explainer) {
	x.line("DISTINCT")
	x.child(d.input)
}

func (s *sorter) explain(x *explainer) {
	parts := make([]string, len(s.names))
	for i, item := range s.names {
		if parts[i] = FormatExpr(item.Expr); item.Desc {
			parts[i] += " DESC"
		}
	}
	line := "SORT BY " + strings.Join(parts, ", ")
	if s.fetch >= 0 {
		line += fmt.Sprintf(" KEEPING %d", s.fetch)
	}
	x.line("%s", line)
	x.child(s.input)
}

func (l *limiter) explain(x *explainer) {
	switch {
	case l.limit < 0:
		x.line("OFFSET %d", l.offset)
	case l.offset > 0:
		x.line("LIMIT %d OFFSET %d", l.limit, l.offset)
	default:
		x.line("LIMIT %d", l.limit)
	}
	x.child(l.input)
}

func (a *aggregate) explain(x *explainer) {
	line := "AGGREGATE"
	if len(a.calls) > 0 {
		names := make([]string, len(a.calls))
		for i, call := range a.calls {
			names[i] = FormatExpr(call)
		}
		line += " " + strings.Join(names, ", ")
	}
	if len(a.groupBy) > 0 {
		parts := make([]string, len(a.groupBy))
		for i, e := range a.groupBy {
			parts[i] = FormatExpr(e)
		}
		line += " GROUP BY " + strings.Join(parts, ", ")
	}
	x.line("%s", line)
	x.child(a.input)
}
