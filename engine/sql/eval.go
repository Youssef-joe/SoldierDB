package sql

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// ErrOverflow is returned when the result of an integer calculation does not fit
// into 64 bits.
var ErrOverflow = errors.New("sql: integer overflow")

// evalContext supplies the row that columns refer to. A zero context permits only
// expressions without columns.
type evalContext struct {
	row []Value
	// outer is the context of the enclosing query, for subqueries.
	outer *evalContext
}

// evalExpr evaluates e in ctx.
func evalExpr(e Expr, ctx *evalContext) (Value, error) {
	switch x := e.(type) {
	case *Literal:
		return x.Value, nil

	case *boundParam:
		return x.Value, nil

	case *boundColumn:
		for depth := x.depth; depth > 0; depth-- {
			ctx = ctx.outer
		}
		return ctx.row[x.index], nil

	case *boundSubquery:
		return x.eval(ctx)

	case *Unary:
		operand, err := evalExpr(x.Operand, ctx)
		if err != nil {
			return Value{}, err
		}
		switch strings.ToUpper(x.Op) {
		case "NOT":
			t, ok := Truthy(operand)
			if !ok {
				return NullValue(), nil
			}
			return BoolValue(!t), nil
		case "-":
			if operand.Null {
				return NullValue(), nil
			}
			switch operand.Type {
			case IntegerType:
				if operand.Int == math.MinInt64 {
					return Value{}, ErrOverflow
				}
				return IntValue(-operand.Int), nil
			case RealType:
				return RealValue(-operand.Real), nil
			default:
				return Value{}, fmt.Errorf("sql: cannot negate %s", operand.Type)
			}
		case "+":
			return operand, nil
		default:
			return Value{}, fmt.Errorf("sql: unknown unary operator %q", x.Op)
		}

	case *Cast:
		v, err := evalExpr(x.Operand, ctx)
		if err != nil {
			return Value{}, err
		}
		if v.Type == RealType && x.Type == IntegerType {
			v.Real = math.RoundToEven(v.Real)
		}
		v, err = CoerceColumn(v, Column{Name: "CAST", Type: x.Type, VectorDim: x.VectorDim})
		if err != nil {
			return Value{}, fmt.Errorf("sql: invalid CAST: %w", err)
		}
		return v, nil

	case *Binary:
		return evalBinary(x, ctx)

	case *IsNull:
		operand, err := evalExpr(x.Operand, ctx)
		if err != nil {
			return Value{}, err
		}
		isNull := operand.Null
		if x.Not {
			isNull = !isNull
		}
		return BoolValue(isNull), nil

	case *In:
		operand, err := evalExpr(x.Operand, ctx)
		if err != nil {
			return Value{}, err
		}
		if operand.Null {
			return NullValue(), nil
		}
		sawNull := false
		for _, item := range x.List {
			value, err := evalExpr(item, ctx)
			if err != nil {
				return Value{}, err
			}
			if value.Null {
				sawNull = true
				continue
			}
			cmp, err := CompareValues(operand, value)
			if err != nil {
				return Value{}, err
			}
			if cmp == 0 {
				return BoolValue(!x.Not), nil
			}
		}
		if sawNull {
			return NullValue(), nil
		}
		return BoolValue(x.Not), nil

	case *Between:
		operand, err := evalExpr(x.Operand, ctx)
		if err != nil {
			return Value{}, err
		}
		low, err := evalExpr(x.Low, ctx)
		if err != nil {
			return Value{}, err
		}
		high, err := evalExpr(x.High, ctx)
		if err != nil {
			return Value{}, err
		}
		if operand.Null || low.Null || high.Null {
			return NullValue(), nil
		}
		lo, err := CompareValues(operand, low)
		if err != nil {
			return Value{}, err
		}
		hi, err := CompareValues(operand, high)
		if err != nil {
			return Value{}, err
		}
		inside := lo >= 0 && hi <= 0
		if x.Not {
			inside = !inside
		}
		return BoolValue(inside), nil

	case *Like:
		operand, err := evalExpr(x.Operand, ctx)
		if err != nil {
			return Value{}, err
		}
		pattern, err := evalExpr(x.Pattern, ctx)
		if err != nil {
			return Value{}, err
		}
		if operand.Null || pattern.Null {
			return NullValue(), nil
		}
		if operand.Type != TextType || pattern.Type != TextType {
			return Value{}, fmt.Errorf("sql: LIKE requires TEXT operands")
		}
		matched := likeMatch(operand.Str, pattern.Str)
		if x.Not {
			matched = !matched
		}
		return BoolValue(matched), nil

	case *FuncCall:
		if isAggregateName(x.Name) {
			// Where aggregates are allowed the planner has replaced them.
			return Value{}, fmt.Errorf("sql: aggregate %s is not allowed here", x.Name)
		}
		return evalScalar(x, ctx)

	default:
		return Value{}, fmt.Errorf("sql: unsupported expression %T", e)
	}
}

func evalBinary(x *Binary, ctx *evalContext) (Value, error) {
	op := strings.ToUpper(x.Op)

	left, err := evalExpr(x.Left, ctx)
	if err != nil {
		return Value{}, err
	}

	// AND/OR use three-valued logic and short-circuit when the result is
	// already determined.
	switch op {
	case "AND":
		lt, lok := Truthy(left)
		if lok && !lt {
			return BoolValue(false), nil
		}
		right, err := evalExpr(x.Right, ctx)
		if err != nil {
			return Value{}, err
		}
		rt, rok := Truthy(right)
		if rok && !rt {
			return BoolValue(false), nil
		}
		if !lok || !rok {
			return NullValue(), nil
		}
		return BoolValue(true), nil
	case "OR":
		lt, lok := Truthy(left)
		if lok && lt {
			return BoolValue(true), nil
		}
		right, err := evalExpr(x.Right, ctx)
		if err != nil {
			return Value{}, err
		}
		rt, rok := Truthy(right)
		if rok && rt {
			return BoolValue(true), nil
		}
		if !lok || !rok {
			return NullValue(), nil
		}
		return BoolValue(false), nil
	}

	right, err := evalExpr(x.Right, ctx)
	if err != nil {
		return Value{}, err
	}
	if left.Null || right.Null {
		return NullValue(), nil
	}

	switch op {
	case "=", "!=", "<", "<=", ">", ">=":
		cmp, err := CompareValues(left, right)
		if err != nil {
			return Value{}, err
		}
		switch op {
		case "=":
			return BoolValue(cmp == 0), nil
		case "!=":
			return BoolValue(cmp != 0), nil
		case "<":
			return BoolValue(cmp < 0), nil
		case "<=":
			return BoolValue(cmp <= 0), nil
		case ">":
			return BoolValue(cmp > 0), nil
		default:
			return BoolValue(cmp >= 0), nil
		}
	case "||":
		return TextValue(left.String() + right.String()), nil
	case "+", "-", "*", "/", "%":
		return evalArithmetic(op, left, right)
	default:
		return Value{}, fmt.Errorf("sql: unknown operator %q", x.Op)
	}
}

func evalArithmetic(op string, a, b Value) (Value, error) {
	if !a.numeric() || !b.numeric() {
		return Value{}, fmt.Errorf("sql: operator %s requires numeric operands", op)
	}

	if a.Type == IntegerType && b.Type == IntegerType {
		n, err := intArithmetic(op, a.Int, b.Int)
		if err != nil {
			return Value{}, err
		}
		return IntValue(n), nil
	}

	af, bf := a.asFloat(), b.asFloat()
	switch op {
	case "+":
		return RealValue(af + bf), nil
	case "-":
		return RealValue(af - bf), nil
	case "*":
		return RealValue(af * bf), nil
	case "/":
		if bf == 0 {
			return Value{}, fmt.Errorf("sql: division by zero")
		}
		return RealValue(af / bf), nil
	case "%":
		if bf == 0 {
			return Value{}, fmt.Errorf("sql: division by zero")
		}
		return RealValue(math.Mod(af, bf)), nil
	}
	return Value{}, fmt.Errorf("sql: unknown operator %q", op)
}

// intArithmetic calculates a op b and reports an error instead of wrapping
// around.
func intArithmetic(op string, a, b int64) (int64, error) {
	switch op {
	case "+":
		if sum := a + b; (sum > a) == (b > 0) {
			return sum, nil
		}
	case "-":
		if diff := a - b; (diff < a) == (b > 0) {
			return diff, nil
		}
	case "*":
		if a == 0 || b == 0 {
			return 0, nil
		}
		// Dividing back finds every overflow except MinInt64 * -1, which wraps
		// around to itself.
		product := a * b
		if product/b == a && !(a == -1 && b == math.MinInt64) && !(b == -1 && a == math.MinInt64) {
			return product, nil
		}
	case "/":
		if b == 0 {
			return 0, fmt.Errorf("sql: division by zero")
		}
		if a != math.MinInt64 || b != -1 {
			return a / b, nil
		}
	case "%":
		if b == 0 {
			return 0, fmt.Errorf("sql: division by zero")
		}
		return a % b, nil
	default:
		return 0, fmt.Errorf("sql: unknown operator %q", op)
	}
	return 0, ErrOverflow
}

// isAggregateName reports whether name is an aggregate function.
func isAggregateName(name string) bool {
	switch strings.ToUpper(name) {
	case "COUNT", "SUM", "AVG", "MIN", "MAX":
		return true
	default:
		return false
	}
}

// isScalarName reports whether name is a supported scalar function.
func isScalarName(name string) bool {
	switch strings.ToUpper(name) {
	case "UPPER", "LOWER", "LENGTH", "TRIM", "ABS", "ROUND", "COALESCE", "IFNULL", "NULLIF",
		"VECTOR", "COSINE_DISTANCE", "EUCLIDEAN_DISTANCE", "INNER_PRODUCT":
		return true
	default:
		return false
	}
}

func evalScalar(call *FuncCall, ctx *evalContext) (Value, error) {
	name := strings.ToUpper(call.Name)
	args := make([]Value, len(call.Args))
	for i, arg := range call.Args {
		v, err := evalExpr(arg, ctx)
		if err != nil {
			return Value{}, err
		}
		args[i] = v
	}

	switch name {
	case "VECTOR":
		if len(args) == 0 {
			return Value{}, fmt.Errorf("sql: VECTOR expects at least one numeric argument")
		}
		vector := make([]float32, len(args))
		for i, arg := range args {
			if arg.Null {
				return NullValue(), nil
			}
			if !arg.numeric() {
				return Value{}, fmt.Errorf("sql: VECTOR components must be numeric")
			}
			component := arg.asFloat()
			if math.IsNaN(component) || math.IsInf(component, 0) {
				return Value{}, fmt.Errorf("sql: VECTOR components must be finite")
			}
			vector[i] = float32(component)
			if math.IsInf(float64(vector[i]), 0) {
				return Value{}, fmt.Errorf("sql: VECTOR component %v is out of range", component)
			}
		}
		return VectorValue(vector), nil

	case "COSINE_DISTANCE", "EUCLIDEAN_DISTANCE", "INNER_PRODUCT":
		if len(args) != 2 {
			return Value{}, fmt.Errorf("sql: %s expects two VECTOR arguments", name)
		}
		if args[0].Null || args[1].Null {
			return NullValue(), nil
		}
		if args[0].Type != VectorType || args[1].Type != VectorType {
			return Value{}, fmt.Errorf("sql: %s requires VECTOR arguments", name)
		}
		if len(args[0].Vector) != len(args[1].Vector) {
			return Value{}, fmt.Errorf("sql: %s requires vectors with the same dimension", name)
		}
		var dot, leftNorm, rightNorm, squared float64
		for i, left := range args[0].Vector {
			right := args[1].Vector[i]
			lf, rf := float64(left), float64(right)
			dot += lf * rf
			leftNorm += lf * lf
			rightNorm += rf * rf
			delta := lf - rf
			squared += delta * delta
		}
		switch name {
		case "INNER_PRODUCT":
			return RealValue(dot), nil
		case "EUCLIDEAN_DISTANCE":
			return RealValue(math.Sqrt(squared)), nil
		default:
			if leftNorm == 0 || rightNorm == 0 {
				return Value{}, fmt.Errorf("sql: COSINE_DISTANCE is undefined for a zero vector")
			}
			return RealValue(1 - dot/(math.Sqrt(leftNorm)*math.Sqrt(rightNorm))), nil
		}

	case "UPPER", "LOWER":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("sql: %s expects one argument", name)
		}
		if args[0].Null {
			return NullValue(), nil
		}
		if args[0].Type != TextType {
			return Value{}, fmt.Errorf("sql: %s requires TEXT", name)
		}
		if name == "UPPER" {
			return TextValue(strings.ToUpper(args[0].Str)), nil
		}
		return TextValue(strings.ToLower(args[0].Str)), nil

	case "LENGTH":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("sql: LENGTH expects one argument")
		}
		if args[0].Null {
			return NullValue(), nil
		}
		if args[0].Type != TextType {
			return Value{}, fmt.Errorf("sql: LENGTH requires TEXT")
		}
		return IntValue(int64(utf8.RuneCountInString(args[0].Str))), nil

	case "TRIM":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("sql: TRIM expects one argument")
		}
		if args[0].Null {
			return NullValue(), nil
		}
		if args[0].Type != TextType {
			return Value{}, fmt.Errorf("sql: TRIM requires TEXT")
		}
		return TextValue(strings.TrimSpace(args[0].Str)), nil

	case "ABS":
		if len(args) != 1 {
			return Value{}, fmt.Errorf("sql: ABS expects one argument")
		}
		if args[0].Null {
			return NullValue(), nil
		}
		switch args[0].Type {
		case IntegerType:
			if args[0].Int == math.MinInt64 {
				return Value{}, ErrOverflow
			}
			if args[0].Int < 0 {
				return IntValue(-args[0].Int), nil
			}
			return args[0], nil
		case RealType:
			return RealValue(math.Abs(args[0].Real)), nil
		default:
			return Value{}, fmt.Errorf("sql: ABS requires a numeric argument")
		}

	case "ROUND":
		if len(args) != 1 && len(args) != 2 {
			return Value{}, fmt.Errorf("sql: ROUND expects one or two arguments")
		}
		if args[0].Null || (len(args) == 2 && args[1].Null) {
			return NullValue(), nil
		}
		if !args[0].numeric() {
			return Value{}, fmt.Errorf("sql: ROUND requires a numeric argument")
		}
		digits := 0
		if len(args) == 2 {
			if args[1].Type != IntegerType {
				return Value{}, fmt.Errorf("sql: ROUND digits must be INTEGER")
			}
			digits = int(max(-400, min(args[1].Int, 400)))
		}
		if args[0].Type == IntegerType && digits >= 0 {
			return args[0], nil
		}
		return RealValue(roundTo(args[0].asFloat(), digits)), nil

	case "COALESCE", "IFNULL":
		if len(args) == 0 {
			return Value{}, fmt.Errorf("sql: %s expects at least one argument", name)
		}
		for _, v := range args {
			if !v.Null {
				return v, nil
			}
		}
		return NullValue(), nil

	case "NULLIF":
		if len(args) != 2 {
			return Value{}, fmt.Errorf("sql: NULLIF expects two arguments")
		}
		if args[0].Null {
			return NullValue(), nil
		}
		if args[1].Null {
			return args[0], nil
		}
		cmp, err := CompareValues(args[0], args[1])
		if err != nil {
			return Value{}, err
		}
		if cmp == 0 {
			return NullValue(), nil
		}
		return args[0], nil

	default:
		return Value{}, fmt.Errorf("sql: unknown function %q", call.Name)
	}
}

func roundTo(x float64, digits int) float64 {
	if digits < 0 {
		scale := math.Pow(10, float64(-digits))
		if math.IsInf(scale, 0) {
			return 0
		}
		return math.Round(x/scale) * scale
	}
	scaled := x * math.Pow(10, float64(digits))
	if math.IsInf(scaled, 0) || math.IsNaN(scaled) {
		return x // it has no digits that far behind the point
	}
	return math.Round(scaled) / math.Pow(10, float64(digits))
}

// likeMatch implements SQL LIKE with % and _ wildcards. It goes through s once
// and, when something does not fit, goes back to the last % and lets it take one
// more character. An earlier % never has to be tried again.
func likeMatch(s, pattern string) bool {
	si, pi := 0, 0
	starS, starP := 0, -1
	for si < len(s) {
		if pi < len(pattern) {
			if pattern[pi] == '%' {
				pi++
				starS, starP = si, pi
				continue
			}
			sr, sn := utf8.DecodeRuneInString(s[si:])
			pr, pn := utf8.DecodeRuneInString(pattern[pi:])
			if pattern[pi] == '_' || (sr == pr && s[si:si+sn] == pattern[pi:pi+pn]) {
				si += sn
				pi += pn
				continue
			}
		}
		if starP < 0 {
			return false
		}
		_, n := utf8.DecodeRuneInString(s[starS:])
		starS += n
		si, pi = starS, starP
	}
	return strings.Trim(pattern[pi:], "%") == ""
}

// parseOrdinal returns the value of an integer literal, which in ORDER BY is the
// position of a column.
func parseOrdinal(e Expr) (int, bool) {
	lit, ok := e.(*Literal)
	if !ok || lit.Value.Null || lit.Value.Type != IntegerType {
		return 0, false
	}
	return int(lit.Value.Int), true
}
