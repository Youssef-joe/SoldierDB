package sql

import (
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// Binding turns the parsed form of a statement into one that can be run: column
// names become positions in a row, parameters become values, and subqueries
// become plans. It works on a copy, so a prepared statement can be bound again
// and again. Everything that can be checked without reading rows is checked
// here, so that a misspelled column fails on an empty table too.

// boundColumn is a column of the current row, or of the row of an enclosing
// query if depth is not zero.
type boundColumn struct {
	depth int
	index int
	name  string
	typ   DataType
}

func (*boundColumn) expression() {}

// boundParam is a parameter with its value. It is a literal in every way except
// that an untyped value can still take on the type of what it is used with.
type boundParam struct {
	Literal
	index   int
	untyped bool
}

type subqueryKind int

const (
	scalarSubquery subqueryKind = iota
	existsSubquery
	inSubquery
)

// boundSubquery is a planned subquery.
type boundSubquery struct {
	kind    subqueryKind
	plan    *selectPlan
	operand Expr // for inSubquery
	not     bool
	// correlated is set when the subquery uses columns of an enclosing query.
	// Otherwise it gives the same answer for every row and runs only once.
	correlated bool
	cached     *subqueryResult
}

func (*boundSubquery) expression() {}

// binder holds what is needed to bind one execution of a statement.
type binder struct {
	tx     *db.Tx
	params []Argument
	// describing is set when only the shape of a statement is wanted. The
	// parameters have no values then.
	describing bool
	// analyze makes the plan measure its steps, for EXPLAIN ANALYZE.
	analyze bool
	// types collects the types that parameters are used as.
	types []DataType
	// efSearch is the session's search width for HNSW indexes.
	efSearch int
	// interrupt stops the statement when it becomes true. It may be nil.
	interrupt *atomic.Bool
}

// Argument is a parameter value. Untyped marks text whose type depends on where
// the parameter is used, which is how the PostgreSQL protocol sends values.
type Argument struct {
	Value   Value
	Untyped bool
}

// scope is the set of tables whose columns an expression can name.
type scope struct {
	tables []scopeTable
	parent *scope
	// reach is how many enclosing queries up the expressions refer to.
	reach int
}

type scopeTable struct {
	name   string // the alias, or the table's own name
	table  *Table
	offset int // position of the first column in a joined row
}

func (s *scope) width() int {
	if s == nil || len(s.tables) == 0 {
		return 0
	}
	last := s.tables[len(s.tables)-1]
	return last.offset + len(last.table.Columns)
}

func (s *scope) add(name, alias string, table *Table) error {
	if alias != "" {
		name = alias
	}
	for _, t := range s.tables {
		if strings.EqualFold(t.name, name) {
			return fmt.Errorf("sql: table name %q is used more than once, give it an alias", name)
		}
	}
	s.tables = append(s.tables, scopeTable{name: name, table: table, offset: s.width()})
	return nil
}

// find looks a column up in this scope only.
func (s *scope) find(ref *ColumnRef) (*boundColumn, error) {
	var found *boundColumn
	known := ref.Table == ""
	for _, t := range s.tables {
		if ref.Table != "" && !strings.EqualFold(ref.Table, t.name) {
			continue
		}
		known = true
		idx, ok := t.table.ColumnIndex(ref.Name)
		if !ok {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("sql: column name %q is ambiguous", ref.Name)
		}
		name := t.table.Columns[idx].Name
		if len(s.tables) > 1 {
			name = t.name + "." + name
		}
		found = &boundColumn{index: t.offset + idx, name: name, typ: t.table.Columns[idx].Type}
	}
	if !known {
		return nil, fmt.Errorf("sql: unknown table %q", ref.Table)
	}
	return found, nil
}

func (s *scope) resolve(ref *ColumnRef) (*boundColumn, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: %s (no FROM clause)", ErrColumnNotFound, ref.Name)
	}
	var firstErr error
	for depth, at := 0, s; at != nil; depth, at = depth+1, at.parent {
		col, err := at.find(ref)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if col == nil {
			continue
		}
		col.depth = depth
		// Every query between here and there depends on the outer row.
		for up, inner := depth, s; up > 0; up, inner = up-1, inner.parent {
			inner.reach = max(inner.reach, up)
		}
		return col, nil
	}
	if firstErr != nil {
		return nil, firstErr
	}
	if len(s.tables) == 0 {
		return nil, fmt.Errorf("%w: %s (no FROM clause)", ErrColumnNotFound, ref.Name)
	}
	return nil, fmt.Errorf("%w: %s", ErrColumnNotFound, ref.Name)
}

func (b *binder) bindAll(exprs []Expr, s *scope) ([]Expr, error) {
	bound := make([]Expr, len(exprs))
	for i, e := range exprs {
		var err error
		if bound[i], err = b.bind(e, s); err != nil {
			return nil, err
		}
	}
	return bound, nil
}

// bind resolves e against s. A nil scope allows no columns.
func (b *binder) bind(e Expr, s *scope) (Expr, error) {
	switch x := e.(type) {
	case *Literal:
		return x, nil
	case *Param:
		return b.param(x)
	case *ColumnRef:
		return s.resolve(x)
	case *Unary:
		operand, err := b.bind(x.Operand, s)
		if err != nil {
			return nil, err
		}
		return &Unary{Op: x.Op, Operand: operand}, nil
	case *Cast:
		operand, err := b.bind(x.Operand, s)
		if err != nil {
			return nil, err
		}
		cast := &Cast{Operand: operand, Type: x.Type, VectorDim: x.VectorDim}
		return cast, b.typeParam(operand, Column{Type: x.Type})
	case *Binary:
		sides, err := b.bindAll([]Expr{x.Left, x.Right}, s)
		if err != nil {
			return nil, err
		}
		switch strings.ToUpper(x.Op) {
		case "AND", "OR", "||":
		default:
			if err := b.unify(sides); err != nil {
				return nil, err
			}
		}
		return &Binary{Op: x.Op, Left: sides[0], Right: sides[1]}, nil
	case *IsNull:
		operand, err := b.bind(x.Operand, s)
		if err != nil {
			return nil, err
		}
		return &IsNull{Operand: operand, Not: x.Not}, nil
	case *Between:
		parts, err := b.bindAll([]Expr{x.Operand, x.Low, x.High}, s)
		if err != nil {
			return nil, err
		}
		if err := b.unify(parts); err != nil {
			return nil, err
		}
		return &Between{Operand: parts[0], Low: parts[1], High: parts[2], Not: x.Not}, nil
	case *Like:
		parts, err := b.bindAll([]Expr{x.Operand, x.Pattern}, s)
		if err != nil {
			return nil, err
		}
		return &Like{Operand: parts[0], Pattern: parts[1], Not: x.Not}, nil
	case *In:
		if x.Select != nil {
			return b.bindIn(x, s)
		}
		parts, err := b.bindAll(append([]Expr{x.Operand}, x.List...), s)
		if err != nil {
			return nil, err
		}
		if err := b.unify(parts); err != nil {
			return nil, err
		}
		return &In{Operand: parts[0], List: parts[1:], Not: x.Not}, nil
	case *Subquery:
		kind := scalarSubquery
		if x.Exists {
			kind = existsSubquery
		}
		return b.subquery(x.Select, kind, s)
	case *FuncCall:
		return b.bindCall(x, s)
	default:
		return nil, fmt.Errorf("sql: unsupported expression %T", e)
	}
}

func (b *binder) param(p *Param) (Expr, error) {
	if b.describing {
		for len(b.types) <= p.Index {
			b.types = append(b.types, 0)
		}
		return &boundParam{Literal: Literal{Value: NullValue()}, index: p.Index, untyped: true}, nil
	}
	if p.Index >= len(b.params) {
		return nil, fmt.Errorf("sql: parameter $%d has no value (%d given)", p.Index+1, len(b.params))
	}
	param := b.params[p.Index]
	return &boundParam{Literal: Literal{Value: param.Value}, index: p.Index, untyped: param.Untyped}, nil
}

// unify gives untyped parameters the type of the first expression that has one.
func (b *binder) unify(exprs []Expr) error {
	for _, e := range exprs {
		if typ, ok := exprType(e); ok {
			for _, other := range exprs {
				if err := b.typeParam(other, Column{Type: typ}); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return nil
}

// typeParam converts e to the type of col if it is an untyped parameter.
func (b *binder) typeParam(e Expr, col Column) error {
	p, ok := e.(*boundParam)
	if !ok || !p.untyped {
		return nil
	}
	if b.describing {
		if b.types[p.index] == 0 {
			b.types[p.index] = col.Type
		}
		return nil
	}
	value, err := Coerce(p.Value, col.Type)
	if err != nil {
		return fmt.Errorf("sql: parameter $%d: %w", p.index+1, err)
	}
	p.Value = value
	p.untyped = false
	return nil
}

func (b *binder) subquery(sel *Select, kind subqueryKind, s *scope) (*boundSubquery, error) {
	plan, reach, err := b.planSelect(sel, s)
	if err != nil {
		return nil, err
	}
	if kind != existsSubquery && plan.width() != 1 {
		return nil, fmt.Errorf("sql: a subquery used as a value must return one column, not %d", plan.width())
	}
	return &boundSubquery{kind: kind, plan: plan, correlated: reach > 0}, nil
}

func (b *binder) bindIn(x *In, s *scope) (Expr, error) {
	operand, err := b.bind(x.Operand, s)
	if err != nil {
		return nil, err
	}
	sub, err := b.subquery(x.Select, inSubquery, s)
	if err != nil {
		return nil, err
	}
	if err := b.typeParam(operand, Column{Type: sub.plan.types[0]}); err != nil {
		return nil, err
	}
	sub.operand, sub.not = operand, x.Not
	return sub, nil
}

func (b *binder) bindCall(x *FuncCall, s *scope) (Expr, error) {
	name := strings.ToUpper(x.Name)
	args, err := b.bindAll(x.Args, s)
	if err != nil {
		return nil, err
	}
	call := &FuncCall{Name: name, Args: args, Star: x.Star}
	if isAggregateName(name) {
		if x.Star {
			if name != "COUNT" {
				return nil, fmt.Errorf("sql: %s(*) is not valid", name)
			}
			return call, nil
		}
		if len(args) != 1 {
			return nil, fmt.Errorf("sql: %s expects exactly one argument", name)
		}
		if containsAggregate(args[0]) {
			return nil, fmt.Errorf("sql: aggregate functions cannot be nested")
		}
		if name == "SUM" || name == "AVG" {
			if typ, ok := exprType(args[0]); ok && typ != IntegerType && typ != RealType {
				return nil, fmt.Errorf("sql: %s requires a numeric argument", name)
			}
		}
		return call, nil
	}
	if !isScalarName(name) || x.Star {
		return nil, fmt.Errorf("sql: unknown function %q", x.Name)
	}
	switch {
	case isDistance(name):
		for _, arg := range args {
			if err := b.typeParam(arg, Column{Type: VectorType}); err != nil {
				return nil, err
			}
		}
	case name == "VECTOR":
		for _, arg := range args {
			if err := b.typeParam(arg, Column{Type: RealType}); err != nil {
				return nil, err
			}
		}
	case name == "COALESCE", name == "IFNULL", name == "NULLIF":
		if err := b.unify(args); err != nil {
			return nil, err
		}
	}
	return call, nil
}

func isDistance(name string) bool {
	return name == "COSINE_DISTANCE" || name == "EUCLIDEAN_DISTANCE" || name == "INNER_PRODUCT"
}

// exprType returns the type of a bound expression if it is known before the
// expression is evaluated.
func exprType(e Expr) (DataType, bool) {
	switch x := e.(type) {
	case *Literal:
		return x.Value.Type, x.Value.Type != 0
	case *boundParam:
		return x.Value.Type, !x.untyped && x.Value.Type != 0
	case *boundColumn:
		return x.typ, x.typ != 0
	case *boundSubquery:
		if x.kind == scalarSubquery {
			return x.plan.types[0], x.plan.types[0] != 0
		}
		return BooleanType, true
	case *Unary:
		if strings.EqualFold(x.Op, "NOT") {
			return BooleanType, true
		}
		return exprType(x.Operand)
	case *Cast:
		return x.Type, true
	case *Binary:
		switch strings.ToUpper(x.Op) {
		case "+", "-", "*", "/", "%":
			left, lok := exprType(x.Left)
			right, rok := exprType(x.Right)
			if left == RealType || right == RealType {
				return RealType, true
			}
			return IntegerType, lok && rok
		case "||":
			return TextType, true
		}
		return BooleanType, true
	case *IsNull, *In, *Between, *Like:
		return BooleanType, true
	case *FuncCall:
		switch x.Name {
		case "COUNT", "LENGTH":
			return IntegerType, true
		case "AVG", "COSINE_DISTANCE", "EUCLIDEAN_DISTANCE", "INNER_PRODUCT":
			return RealType, true
		case "UPPER", "LOWER", "TRIM":
			return TextType, true
		case "VECTOR":
			return VectorType, true
		case "ROUND":
			if len(x.Args) == 2 {
				return 0, false // ROUND(int, n) is INTEGER or REAL depending on n
			}
		}
		for _, arg := range x.Args { // SUM, MIN, MAX, ABS, ROUND, COALESCE, NULLIF
			if typ, ok := exprType(arg); ok {
				return typ, true
			}
		}
	}
	return 0, false
}

// walk calls visit for e and everything in it, except inside subqueries. It
// stops going deeper where visit returns false.
func walk(e Expr, visit func(Expr) bool) {
	if e == nil || !visit(e) {
		return
	}
	switch x := e.(type) {
	case *Unary:
		walk(x.Operand, visit)
	case *Cast:
		walk(x.Operand, visit)
	case *Binary:
		walk(x.Left, visit)
		walk(x.Right, visit)
	case *IsNull:
		walk(x.Operand, visit)
	case *Between:
		walk(x.Operand, visit)
		walk(x.Low, visit)
		walk(x.High, visit)
	case *Like:
		walk(x.Operand, visit)
		walk(x.Pattern, visit)
	case *In:
		walk(x.Operand, visit)
		for _, item := range x.List {
			walk(item, visit)
		}
	case *FuncCall:
		for _, arg := range x.Args {
			walk(arg, visit)
		}
	case *boundSubquery:
		if x.operand != nil {
			walk(x.operand, visit)
		}
	}
}

// containsAggregate reports whether e contains an aggregate function call.
func containsAggregate(e Expr) bool {
	found := false
	walk(e, func(e Expr) bool {
		if call, ok := e.(*FuncCall); ok && isAggregateName(call.Name) {
			found = true
		}
		return !found
	})
	return found
}

type subqueryResult struct {
	value   Value // for scalarSubquery and existsSubquery
	list    []Value
	set     map[string]bool // the keys of list, if they can be compared by key
	hasNull bool
}

func (x *boundSubquery) run(ctx *evalContext) (*subqueryResult, error) {
	if x.cached != nil {
		return x.cached, nil
	}
	if err := x.plan.root.open(&evalContext{outer: ctx}); err != nil {
		return nil, err
	}
	result := &subqueryResult{value: NullValue()}
	for n := 0; ; n++ {
		row, err := x.plan.root.next()
		if err != nil {
			return nil, err
		}
		if row == nil {
			break
		}
		switch x.kind {
		case existsSubquery:
			result.value = BoolValue(true)
		case scalarSubquery:
			if n > 0 {
				return nil, fmt.Errorf("sql: a subquery used as a value returned more than one row")
			}
			result.value = row[0]
		case inSubquery:
			if row[0].Null {
				result.hasNull = true
			} else {
				result.list = append(result.list, row[0])
			}
		}
		if x.kind == existsSubquery {
			break
		}
	}
	if x.kind == existsSubquery && result.value.Null {
		result.value = BoolValue(false)
	}
	if !x.correlated {
		result.index()
		x.cached = result
	}
	return result, nil
}

// index prepares the list for lookups by key. That gives the same answer as
// comparing values only if all of them have one type, and not REAL, where
// different values can be equal.
func (r *subqueryResult) index() {
	if len(r.list) == 0 {
		return
	}
	typ := r.list[0].Type
	if typ != IntegerType && typ != TextType {
		return
	}
	set := make(map[string]bool, len(r.list))
	for _, v := range r.list {
		if v.Type != typ {
			return
		}
		set[v.Key()] = true
	}
	r.set = set
}

func (x *boundSubquery) eval(ctx *evalContext) (Value, error) {
	var operand Value
	if x.kind == inSubquery {
		var err error
		if operand, err = evalExpr(x.operand, ctx); err != nil {
			return Value{}, err
		}
	}
	result, err := x.run(ctx)
	if err != nil || x.kind != inSubquery {
		if err != nil {
			return Value{}, err
		}
		return result.value, nil
	}
	if len(result.list) == 0 && !result.hasNull {
		return BoolValue(x.not), nil // nothing is in an empty set, not even NULL
	}
	if operand.Null {
		return NullValue(), nil
	}
	found := false
	if result.set != nil && operand.Type == result.list[0].Type {
		found = result.set[operand.Key()]
	} else {
		for _, v := range result.list {
			cmp, err := CompareValues(operand, v)
			if err != nil {
				return Value{}, err
			}
			if cmp == 0 {
				found = true
				break
			}
		}
	}
	if !found && result.hasNull {
		return NullValue(), nil
	}
	return BoolValue(found != x.not), nil
}
