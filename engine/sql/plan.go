package sql

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// The planner turns a SELECT into a tree of operators, see operators.go. It uses
// fixed rules and no statistics. The most important decision is how to find the
// rows of a table, in choosePath.

// selectPlan is a SELECT that is ready to run. The rows of root start with the
// output columns. Sort keys may follow them.
type selectPlan struct {
	root    operator
	columns []string
	types   []DataType // 0 where the type is not known before the query runs
}

func (p *selectPlan) width() int { return len(p.columns) }

// conjuncts splits a condition at its ANDs.
func conjuncts(e Expr, list []Expr) []Expr {
	if e == nil {
		return list
	}
	if b, ok := e.(*Binary); ok && strings.EqualFold(b.Op, "AND") {
		return conjuncts(b.Right, conjuncts(b.Left, list))
	}
	return append(list, e)
}

// bindCondition binds an expression that is evaluated for single rows, where
// aggregates make no sense.
func (b *binder) bindCondition(e Expr, s *scope, clause string) (Expr, error) {
	if e == nil {
		return nil, nil
	}
	bound, err := b.bind(e, s)
	if err != nil {
		return nil, err
	}
	if containsAggregate(bound) {
		return nil, fmt.Errorf("sql: aggregate functions are not allowed in %s", clause)
	}
	return bound, b.typeParam(bound, Column{Type: BooleanType})
}

// planSelect plans sel as a subquery of the scope parent, or as a statement if
// that is nil. reach is how many enclosing queries up it refers to, 0 if it
// stands alone.
func (b *binder) planSelect(sel *Select, parent *scope) (plan *selectPlan, reach int, err error) {
	s := &scope{parent: parent}
	if sel.Table == "" {
		if sel.Where != nil {
			return nil, 0, fmt.Errorf("sql: WHERE requires a FROM clause")
		}
		if len(sel.GroupBy) > 0 || sel.Having != nil {
			return nil, 0, fmt.Errorf("sql: GROUP BY and HAVING require a FROM clause")
		}
	}

	var on []Expr // the condition of each table, nil for the first
	if sel.Table != "" {
		for _, join := range append([]Join{{Table: sel.Table, Alias: sel.Alias}}, sel.Joins...) {
			table, err := LoadTable(b.tx, join.Table)
			if err != nil {
				return nil, 0, err
			}
			if err := s.add(join.Table, join.Alias, table); err != nil {
				return nil, 0, err
			}
			cond, err := b.bindCondition(join.On, s, "ON")
			if err != nil {
				return nil, 0, err
			}
			on = append(on, cond)
		}
	}

	plan = &selectPlan{}
	exprs, err := b.selectItems(plan, sel.Items, s)
	if err != nil {
		return nil, 0, err
	}
	where, err := b.bindCondition(sel.Where, s, "WHERE")
	if err != nil {
		return nil, 0, err
	}
	groupBy := make([]Expr, len(sel.GroupBy))
	for i, e := range sel.GroupBy {
		if groupBy[i], err = b.bindCondition(e, s, "GROUP BY"); err != nil {
			return nil, 0, err
		}
	}
	var having Expr
	if sel.Having != nil {
		if having, err = b.bind(sel.Having, s); err != nil {
			return nil, 0, err
		}
	}

	// A sort key is an output column, or an extra column after them.
	outputs := len(exprs)
	keys := make([]sortKey, len(sel.OrderBy))
	for i, item := range sel.OrderBy {
		index, err := outputIndex(item.Expr, plan.columns)
		if err != nil {
			return nil, 0, err
		}
		if index < 0 {
			e, err := b.bind(item.Expr, s)
			if err != nil {
				return nil, 0, err
			}
			index = len(exprs)
			exprs = append(exprs, e)
		}
		keys[i] = sortKey{index: index, desc: item.Desc}
	}
	limit, err := b.limit(sel.Limit, sel.LimitParam)
	if err != nil {
		return nil, 0, err
	}
	offset, err := b.limit(sel.Offset, sel.OffsetParam)
	if err != nil {
		return nil, 0, err
	}
	offset = max(offset, 0)
	// Everything after the first fetch rows is thrown away.
	fetch := -1
	if limit >= 0 && limit <= math.MaxInt-offset {
		fetch = limit + offset
	}

	grouped := len(groupBy) > 0 || having != nil || slices.ContainsFunc(exprs, containsAggregate)

	input := b.step(&oneRow{})
	sorted := len(keys) == 0
	if len(s.tables) > 0 {
		first := b.planJoins(&input, s, sel.Joins, on, where)
		if len(s.tables) == 1 && !grouped && len(keys) > 0 {
			// Rows come in the order of the primary key unless an index is used.
			key, isColumn := exprs[keys[0].index].(*boundColumn)
			if isColumn && key.depth == 0 && key.index == first.table.PK && !keys[0].desc && first.path.index == nil {
				sorted = true
			}
			if len(keys) == 1 && fetch >= 0 && !sel.Distinct {
				if search := b.vectorSearch(first, exprs[keys[0].index], keys[0].desc, fetch); search != nil {
					input = b.step(search)
				}
			}
		}
	}

	if grouped {
		agg := &aggregate{input: input, groupBy: groupBy, width: s.width()}
		for i := range exprs {
			exprs[i] = agg.extract(exprs[i])
		}
		input = b.step(agg)
		if having != nil {
			input = b.step(&filter{input: input, conds: conjuncts(agg.extract(having), nil)})
		}
	}
	input = b.step(&project{input: input, exprs: exprs})
	if sel.Distinct {
		input = b.step(&distinct{input: input, width: outputs})
	}
	if !sorted {
		input = b.step(&sorter{input: input, keys: keys, names: sel.OrderBy, fetch: fetch})
	}
	if limit >= 0 || offset > 0 {
		input = b.step(&limiter{input: input, limit: limit, offset: offset})
	}
	plan.root = input
	return plan, s.reach, nil
}

// step is called with every operator of a plan. For EXPLAIN ANALYZE it wraps the
// operator in one that measures it. Any other query runs without a wrapper.
func (b *binder) step(op operator) operator {
	if !b.analyze {
		return op
	}
	if p, ok := op.(*project); ok {
		// It shares the line of its input and returns the same rows, so measure the
		// two as one. The time then covers the subqueries of the select list.
		p.input = p.input.(*measured).input
	}
	return &measured{input: op, tx: b.tx}
}

// limit returns the value of a LIMIT or OFFSET, or -1 if there is none.
func (b *binder) limit(n *int, param *Param) (int, error) {
	if n != nil {
		return max(*n, 0), nil
	}
	if param == nil {
		return -1, nil
	}
	e, err := b.param(param)
	if err != nil {
		return 0, err
	}
	if err := b.typeParam(e, Column{Type: IntegerType}); err != nil {
		return 0, err
	}
	value := e.(*boundParam).Value
	if value.Null {
		return -1, nil
	}
	if value.Type != IntegerType {
		return 0, fmt.Errorf("sql: LIMIT and OFFSET must be INTEGER, not %s", value.Type)
	}
	return int(max(value.Int, 0)), nil
}

// selectItems binds the select list and fills in the names and types.
func (b *binder) selectItems(plan *selectPlan, items []SelectItem, s *scope) ([]Expr, error) {
	var exprs []Expr
	add := func(name string, e Expr) {
		typ, _ := exprType(e)
		plan.columns = append(plan.columns, name)
		plan.types = append(plan.types, typ)
		exprs = append(exprs, e)
	}
	for _, item := range items {
		if !item.Star {
			e, err := b.bind(item.Expr, s)
			if err != nil {
				return nil, err
			}
			name := item.Alias
			if name == "" {
				if ref, ok := item.Expr.(*ColumnRef); ok {
					name = ref.Name
				} else {
					name = FormatExpr(item.Expr)
				}
			}
			add(name, e)
			continue
		}
		if len(s.tables) == 0 {
			return nil, fmt.Errorf("sql: SELECT * requires a FROM clause")
		}
		found := false
		for _, t := range s.tables {
			if item.Table != "" && !strings.EqualFold(item.Table, t.name) {
				continue
			}
			found = true
			for _, i := range t.table.VisibleColumns() {
				col := t.table.Columns[i]
				add(col.Name, &boundColumn{index: t.offset + i, name: col.Name, typ: col.Type})
			}
		}
		if !found {
			return nil, fmt.Errorf("sql: unknown table %q", item.Table)
		}
	}
	if len(exprs) == 0 {
		return nil, fmt.Errorf("sql: SELECT list is empty")
	}
	return exprs, nil
}

// outputIndex returns the output column that an ORDER BY term names, by position
// or by name, or -1.
func outputIndex(e Expr, columns []string) (int, error) {
	if n, ok := parseOrdinal(e); ok {
		if n < 1 || n > len(columns) {
			return 0, fmt.Errorf("sql: ORDER BY position %d is out of range", n)
		}
		return n - 1, nil
	}
	if ref, ok := e.(*ColumnRef); ok && ref.Table == "" {
		return slices.IndexFunc(columns, func(name string) bool { return strings.EqualFold(name, ref.Name) }), nil
	}
	return -1, nil
}

// columnsIn returns the lowest and highest position in the current row that e
// uses. If e uses none, low is above high. fixed is false when e contains a
// subquery that depends on the row, whose columns are not known.
func columnsIn(e Expr) (low, high int, fixed bool) {
	low, high, fixed = math.MaxInt, -1, true
	walk(e, func(e Expr) bool {
		switch x := e.(type) {
		case *boundColumn:
			if x.depth == 0 {
				low, high = min(low, x.index), max(high, x.index)
			}
		case *boundSubquery:
			fixed = fixed && !x.correlated
		}
		return true
	})
	return low, high, fixed
}

// availableBefore reports whether e can be evaluated when only the columns before
// offset are known.
func availableBefore(e Expr, offset int) bool {
	_, high, fixed := columnsIn(e)
	return fixed && high < offset
}

// planJoins joins the tables from left to right. Every condition is applied as
// early as its columns allow, and helps to choose the access path of that table.
// It returns the scan of the first table.
func (b *binder) planJoins(root *operator, s *scope, joins []Join, on []Expr, where Expr) *scan {
	last := len(s.tables) - 1
	conds := make([][]Expr, len(s.tables)) // parts of WHERE by table
	for _, cond := range conjuncts(where, nil) {
		at := last
		if _, high, fixed := columnsIn(cond); fixed {
			for at > 0 && high < s.tables[at].offset {
				at--
			}
		}
		conds[at] = append(conds[at], cond)
	}

	var first *scan
	for i, t := range s.tables {
		left := i > 0 && joins[i-1].Left
		usable := conjuncts(on[i], nil)
		if !left {
			usable = append(usable, conds[i]...)
		}
		sc := &scan{b: b, table: t.table, name: t.name, offset: t.offset}
		sc.path = choosePath(t.table, t.offset, usable)

		// Conditions on this table alone are checked while scanning it.
		var rest []Expr
		for _, cond := range usable {
			if low, _, fixed := columnsIn(cond); i == 0 || (fixed && low >= t.offset) {
				sc.filter = append(sc.filter, cond)
			} else {
				rest = append(rest, cond)
			}
		}
		if i == 0 {
			first = sc
			*root = b.step(sc)
			continue
		}
		*root = b.step(&nestedLoop{left: *root, right: b.step(sc), scan: sc, on: rest, outer: left, repeat: sc.path.fixed()})
		if left && len(conds[i]) > 0 {
			*root = b.step(&filter{input: *root, conds: conds[i]})
		}
	}
	return first
}

// accessPath says which part of a table to read. The zero value is all of it.
type accessPath struct {
	pk    bool   // a range of primary keys
	index *Index // or a range of an index

	eq        []Expr // the values of the leading columns
	low, high *bound // limits for the column after those
}

type bound struct {
	expr      Expr
	inclusive bool
}

func (p *accessPath) exprs() []Expr {
	list := slices.Clone(p.eq)
	for _, b := range []*bound{p.low, p.high} {
		if b != nil {
			list = append(list, b.expr)
		}
	}
	return list
}

// fixed reports whether the path is the same for every row of the other tables.
func (p *accessPath) fixed() bool {
	return !slices.ContainsFunc(p.exprs(), func(e Expr) bool { return !availableBefore(e, 0) })
}

// limits are the conditions on one column.
type limits struct {
	eq        Expr
	low, high *bound
}

// choosePath picks the way to read a table that needs the fewest rows, judged by
// the kind of condition:
//
//	one row by primary key, one row by unique index, some rows by index,
//	a range of primary keys, a range of an index, all rows
//
// The conditions are checked again for every row, so a path may return more rows
// than necessary but never fewer.
func choosePath(table *Table, offset int, conds []Expr) accessPath {
	columns := make(map[int]*limits)
	add := func(col Expr, op string, value Expr) {
		c, ok := col.(*boundColumn)
		if !ok || c.depth != 0 || c.index < offset || !availableBefore(value, offset) {
			return
		}
		l := columns[c.index-offset]
		if l == nil {
			l = &limits{}
			columns[c.index-offset] = l
		}
		switch op {
		case "=":
			if l.eq == nil {
				l.eq = value
			}
		case ">", ">=":
			if l.low == nil {
				l.low = &bound{value, op == ">="}
			}
		case "<", "<=":
			if l.high == nil {
				l.high = &bound{value, op == "<="}
			}
		}
	}
	mirrored := map[string]string{"=": "=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}
	for _, cond := range conds {
		switch x := cond.(type) {
		case *Binary:
			if other, ok := mirrored[x.Op]; ok {
				add(x.Left, x.Op, x.Right)
				add(x.Right, other, x.Left)
			}
		case *Between:
			if !x.Not {
				add(x.Operand, ">=", x.Low)
				add(x.Operand, "<=", x.High)
			}
		}
	}

	var best accessPath
	bestScore := 0
	consider := func(score int, path accessPath) {
		if score > bestScore {
			best, bestScore = path, score
		}
	}
	rangeScore := func(l *limits) int {
		score := 0
		if l != nil && l.low != nil {
			score++
		}
		if l != nil && l.high != nil {
			score++
		}
		return score
	}
	if l := columns[table.PK]; l != nil {
		if l.eq != nil {
			return accessPath{pk: true, eq: []Expr{l.eq}}
		}
		if score := rangeScore(l); score > 0 {
			consider(50+score, accessPath{pk: true, low: l.low, high: l.high})
		}
	}
	for i := range table.Indexes {
		idx := &table.Indexes[i]
		if idx.Using != methodBTree {
			continue
		}
		path := accessPath{index: idx}
		for _, col := range idx.Columns {
			l := columns[col]
			if l != nil && l.eq != nil {
				path.eq = append(path.eq, l.eq)
				continue
			}
			if l != nil {
				path.low, path.high = l.low, l.high
			}
			break
		}
		n := len(path.eq)
		score := 0
		switch {
		case n == len(idx.Columns) && idx.Unique:
			score = 1000
		case n > 0:
			score = 100 + 10*n
		case path.low != nil || path.high != nil:
			score = 10
		default:
			continue
		}
		if path.low != nil {
			score++
		}
		if path.high != nil {
			score++
		}
		consider(score, path)
	}
	return best
}

// vectorSearch returns an operator that finds the nearest rows with an HNSW
// index, or nil if the query does not have the right form: ORDER BY a distance
// to a fixed vector, closest first, with a LIMIT.
func (b *binder) vectorSearch(sc *scan, key Expr, desc bool, fetch int) operator {
	call, ok := key.(*FuncCall)
	if !ok || !isDistance(call.Name) || len(call.Args) != 2 {
		return nil
	}
	metric := strings.ToLower(strings.TrimSuffix(call.Name, "_DISTANCE"))
	if desc != (metric == metricInnerProduct) {
		return nil // a larger inner product means closer
	}
	col, query := call.Args[0], call.Args[1]
	if _, ok := col.(*boundColumn); !ok {
		col, query = query, col
	}
	c, ok := col.(*boundColumn)
	if !ok || c.depth != 0 || !availableBefore(query, 0) {
		return nil
	}
	for i := range sc.table.Indexes {
		idx := &sc.table.Indexes[i]
		if idx.Using != methodHNSW || idx.Columns[0] != c.index || idx.Metric != metric {
			continue
		}
		search := &vectorScan{scan: sc, index: idx, query: query, fetch: fetch, ef: b.efSearch, nullsFirst: !desc}
		for _, cond := range sc.filter {
			// NULLs sort first, but not if the query leaves them out.
			if x, ok := cond.(*IsNull); ok && x.Not {
				if operand, ok := x.Operand.(*boundColumn); ok && operand.depth == 0 && operand.index == c.index {
					search.nullsFirst = false
				}
			}
		}
		return search
	}
	return nil
}
