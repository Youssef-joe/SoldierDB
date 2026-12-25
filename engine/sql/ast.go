package sql

import (
	"fmt"
	"strings"
)

// Statement is a parsed SQL statement.
type Statement interface {
	statement()
}

// Expr is a parsed SQL expression.
type Expr interface {
	expression()
}

// ColumnDef declares a column in CREATE TABLE.
type ColumnDef struct {
	Name       string
	Type       DataType
	VectorDim  int
	PrimaryKey bool
	NotNull    bool
	Unique     bool
	Default    Expr
}

// CreateTable is CREATE TABLE.
type CreateTable struct {
	Name        string
	IfNotExists bool
	Columns     []ColumnDef
}

func (*CreateTable) statement() {}

// DropTable is DROP TABLE.
type DropTable struct {
	Name     string
	IfExists bool
}

func (*DropTable) statement() {}

// Insert is INSERT INTO.
type Insert struct {
	Table   string
	Columns []string
	Rows    [][]Expr
}

func (*Insert) statement() {}

// SelectItem is one projection in SELECT.
type SelectItem struct {
	Star  bool
	Table string
	Expr  Expr
	Alias string
}

// OrderItem is one ORDER BY term.
type OrderItem struct {
	Expr Expr
	Desc bool
}

// Join is one table joined to those before it.
type Join struct {
	Table string
	Alias string
	// Left is set for LEFT JOIN, which keeps rows without a match.
	Left bool
	// On is nil for a cross join.
	On Expr
}

// Select is SELECT.
type Select struct {
	Distinct bool
	Items    []SelectItem
	Table    string
	Alias    string
	Joins    []Join
	Where    Expr
	GroupBy  []Expr
	Having   Expr
	OrderBy  []OrderItem
	Limit    *int
	Offset   *int
	// LimitParam and OffsetParam are used instead when the number is a
	// parameter.
	LimitParam  *Param
	OffsetParam *Param
}

func (*Select) statement() {}

// Assignment is one SET term in UPDATE.
type Assignment struct {
	Column string
	Value  Expr
}

// Update is UPDATE.
type Update struct {
	Table       string
	Assignments []Assignment
	Where       Expr
}

func (*Update) statement() {}

// Delete is DELETE FROM.
type Delete struct {
	Table string
	Where Expr
}

func (*Delete) statement() {}

// CreateIndex is CREATE INDEX.
type CreateIndex struct {
	Name        string
	Table       string
	Columns     []string
	Unique      bool
	IfNotExists bool
	// Using is "btree" or "hnsw".
	Using string
	// Metric is the distance of an HNSW index: "euclidean", "cosine" or
	// "inner_product".
	Metric string
	// Options holds the numbers in the WITH clause.
	Options map[string]int
}

func (*CreateIndex) statement() {}

// DropIndex is DROP INDEX.
type DropIndex struct {
	Name     string
	IfExists bool
}

func (*DropIndex) statement() {}

// AddColumn is ALTER TABLE ... ADD COLUMN.
type AddColumn struct {
	Table  string
	Column ColumnDef
}

func (*AddColumn) statement() {}

// Explain is EXPLAIN.
type Explain struct {
	Statement Statement
	Analyze   bool // run the statement and show what each step did
}

func (*Explain) statement() {}

// Vacuum is VACUUM.
type Vacuum struct{}

func (*Vacuum) statement() {}

// Pragma is PRAGMA name [= value].
type Pragma struct {
	Name  string
	Value *int
}

func (*Pragma) statement() {}

// ShowIndexes is SHOW INDEXES [FROM table].
type ShowIndexes struct {
	Table string
}

func (*ShowIndexes) statement() {}

// BeginMode is the kind of transaction that BEGIN starts.
type BeginMode int

const (
	// BeginDefault leaves the choice to the session.
	BeginDefault BeginMode = iota
	// BeginExclusive keeps other writers waiting until the transaction ends.
	BeginExclusive
	// BeginConcurrent lets others write, and checks for conflicts at COMMIT.
	BeginConcurrent
)

// Begin is BEGIN.
type Begin struct {
	Mode BeginMode
}

func (*Begin) statement() {}

// Commit is COMMIT.
type Commit struct{}

func (*Commit) statement() {}

// Rollback is ROLLBACK.
type Rollback struct{}

func (*Rollback) statement() {}

// Savepoint is SAVEPOINT name.
type Savepoint struct {
	Name string
}

func (*Savepoint) statement() {}

// RollbackTo is ROLLBACK [TRANSACTION] TO [SAVEPOINT] name.
type RollbackTo struct {
	Name string
}

func (*RollbackTo) statement() {}

// Release is RELEASE [SAVEPOINT] name.
type Release struct {
	Name string
}

func (*Release) statement() {}

// ShowTables is SHOW TABLES.
type ShowTables struct{}

func (*ShowTables) statement() {}

// Describe is DESCRIBE table.
type Describe struct {
	Table string
}

func (*Describe) statement() {}

// Literal is a constant.
type Literal struct {
	Value Value
}

func (*Literal) expression() {}

// ColumnRef is a column reference.
type ColumnRef struct {
	Table string
	Name  string
}

func (*ColumnRef) expression() {}

// Param is a statement parameter. Index counts from 0.
type Param struct {
	Index int
}

func (*Param) expression() {}

// Subquery is a SELECT inside an expression: a single value, or a test for the
// existence of rows if Exists is set.
type Subquery struct {
	Select *Select
	Exists bool
}

func (*Subquery) expression() {}

// Binary is a binary operation.
type Binary struct {
	Op    string
	Left  Expr
	Right Expr
}

func (*Binary) expression() {}

// Unary is a unary operation.
type Unary struct {
	Op      string
	Operand Expr
}

func (*Unary) expression() {}

// FuncCall is a scalar or aggregate function call.
type FuncCall struct {
	Name     string
	Args     []Expr
	Star     bool
	Distinct bool
}

func (*FuncCall) expression() {}

// IsNull is IS [NOT] NULL.
type IsNull struct {
	Operand Expr
	Not     bool
}

func (*IsNull) expression() {}

// In is [NOT] IN, with either a list or a subquery.
type In struct {
	Operand Expr
	List    []Expr
	Select  *Select
	Not     bool
}

func (*In) expression() {}

// Between is [NOT] BETWEEN.
type Between struct {
	Operand Expr
	Low     Expr
	High    Expr
	Not     bool
}

func (*Between) expression() {}

// Like is [NOT] LIKE.
type Like struct {
	Operand Expr
	Pattern Expr
	Not     bool
}

func (*Like) expression() {}

// Cast is CAST(operand AS type), or operand::type.
type Cast struct {
	Operand   Expr
	Type      DataType
	VectorDim int
}

func (*Cast) expression() {}

// FormatExpr renders an expression as SQL text.
func FormatExpr(e Expr) string {
	switch x := e.(type) {
	case *Literal:
		return x.Value.Literal()
	case *ColumnRef:
		if x.Table != "" {
			return x.Table + "." + x.Name
		}
		return x.Name
	case *Param:
		return fmt.Sprintf("$%d", x.Index+1)
	case *Subquery:
		if x.Exists {
			return "EXISTS (SELECT ...)"
		}
		return "(SELECT ...)"
	case *boundColumn:
		return x.name
	case *boundParam:
		return FormatExpr(&x.Literal)
	case *boundSubquery:
		switch x.kind {
		case existsSubquery:
			return "EXISTS (SELECT ...)"
		case inSubquery:
			if x.not {
				return FormatExpr(x.operand) + " NOT IN (SELECT ...)"
			}
			return FormatExpr(x.operand) + " IN (SELECT ...)"
		}
		return "(SELECT ...)"
	case *Binary:
		return FormatExpr(x.Left) + " " + x.Op + " " + FormatExpr(x.Right)
	case *Unary:
		if x.Op == "NOT" {
			return "NOT " + FormatExpr(x.Operand)
		}
		return x.Op + FormatExpr(x.Operand)
	case *FuncCall:
		if x.Star {
			return x.Name + "(*)"
		}
		args := make([]string, len(x.Args))
		for i, arg := range x.Args {
			args[i] = FormatExpr(arg)
		}
		list := strings.Join(args, ", ")
		if x.Distinct {
			list = "DISTINCT " + list
		}
		return x.Name + "(" + list + ")"
	case *Cast:
		typ := x.Type.String()
		if x.Type == VectorType {
			typ = fmt.Sprintf("VECTOR(%d)", x.VectorDim)
		}
		return "CAST(" + FormatExpr(x.Operand) + " AS " + typ + ")"
	case *IsNull:
		if x.Not {
			return FormatExpr(x.Operand) + " IS NOT NULL"
		}
		return FormatExpr(x.Operand) + " IS NULL"
	case *In:
		if x.Select != nil {
			if x.Not {
				return FormatExpr(x.Operand) + " NOT IN (SELECT ...)"
			}
			return FormatExpr(x.Operand) + " IN (SELECT ...)"
		}
		items := make([]string, len(x.List))
		for i, item := range x.List {
			items[i] = FormatExpr(item)
		}
		op := " IN ("
		if x.Not {
			op = " NOT IN ("
		}
		return FormatExpr(x.Operand) + op + strings.Join(items, ", ") + ")"
	case *Between:
		op := " BETWEEN "
		if x.Not {
			op = " NOT BETWEEN "
		}
		return FormatExpr(x.Operand) + op + FormatExpr(x.Low) + " AND " + FormatExpr(x.High)
	case *Like:
		op := " LIKE "
		if x.Not {
			op = " NOT LIKE "
		}
		return FormatExpr(x.Operand) + op + FormatExpr(x.Pattern)
	default:
		return "?"
	}
}
