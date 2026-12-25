package sql

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Parser is a recursive-descent SQL parser.
type Parser struct {
	lexer *Lexer
	tok   Token
	ahead []Token

	// depth is the current nesting of expressions and subqueries.
	depth int
	// params is the number of parameters in the current statement, and
	// numbered says that they are written $1 and not ?.
	params   int
	numbered bool
}

const (
	// maxDepth and maxChain bound how deep an expression tree can get. The
	// executor walks it recursively, and a Go program cannot recover from a
	// stack overflow.
	maxDepth = 500
	maxChain = 10000
	// maxParams is the limit of the PostgreSQL protocol.
	maxParams = 65535
)

func (p *Parser) enter() error {
	p.depth++
	if p.depth > maxDepth {
		return p.errorf("expression is nested too deeply")
	}
	return nil
}

func (p *Parser) leave() { p.depth-- }

// NewParser creates a parser and reads the first token.
func NewParser(input string) (*Parser, error) {
	p := &Parser{lexer: NewLexer(input)}
	if err := p.next(); err != nil {
		return nil, err
	}
	return p, nil
}

// Parse parses one or more semicolon-separated statements.
func Parse(input string) ([]Statement, error) {
	list, err := parseAll(input)
	if err != nil {
		return nil, err
	}
	var stmts []Statement
	for _, p := range list {
		stmts = append(stmts, p.stmt)
	}
	return stmts, nil
}

// parsed is a statement with the number of its parameters.
type parsed struct {
	stmt   Statement
	params int
}

func parseAll(input string) ([]parsed, error) {
	p, err := NewParser(input)
	if err != nil {
		return nil, err
	}
	var stmts []parsed
	for {
		for p.isSymbol(";") {
			if err := p.next(); err != nil {
				return nil, err
			}
		}
		if p.tok.Kind == TokenEOF {
			return stmts, nil
		}
		p.params, p.numbered = 0, false
		stmt, err := p.parseStatement()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, parsed{stmt, p.params})
		if p.isSymbol(";") {
			if err := p.next(); err != nil {
				return nil, err
			}
			continue
		}
		if p.tok.Kind != TokenEOF {
			return nil, p.errorf("expected ; or end of input, got %s", p.tok)
		}
	}
}

// ParseOne parses exactly one statement.
func ParseOne(input string) (Statement, error) {
	stmts, err := Parse(input)
	if err != nil {
		return nil, err
	}
	if len(stmts) == 0 {
		return nil, &SyntaxError{Pos: 0, Msg: "empty statement"}
	}
	if len(stmts) > 1 {
		return nil, &SyntaxError{Pos: 0, Msg: "expected one statement"}
	}
	return stmts[0], nil
}

func (p *Parser) next() error {
	if len(p.ahead) > 0 {
		p.tok = p.ahead[0]
		p.ahead = p.ahead[1:]
		return nil
	}
	tok, err := p.lexer.Next()
	if err != nil {
		return err
	}
	p.tok = tok
	return nil
}

func (p *Parser) peekN(n int) (Token, error) {
	for len(p.ahead) < n {
		tok, err := p.lexer.Next()
		if err != nil {
			return Token{}, err
		}
		p.ahead = append(p.ahead, tok)
	}
	return p.ahead[n-1], nil
}

func (p *Parser) errorf(format string, args ...any) error {
	return &SyntaxError{Pos: p.tok.Pos, Msg: fmt.Sprintf(format, args...)}
}

func (p *Parser) isKeyword(kw string) bool {
	return p.tok.Kind == TokenKeyword && p.tok.Text == kw
}

// isWord reports whether the token is a word of the grammar that is not reserved.
// Reserving it would break tables that already use it as a name.
func (p *Parser) isWord(word string) bool { return tokenIsWord(p.tok, word) }

func tokenIsWord(tok Token, word string) bool {
	return !tok.Quoted && (tok.Kind == TokenIdent || tok.Kind == TokenKeyword) && strings.EqualFold(tok.Text, word)
}

func (p *Parser) acceptWord(word string) (bool, error) {
	if !p.isWord(word) {
		return false, nil
	}
	return true, p.next()
}

func (p *Parser) expectWord(word string) error {
	if !p.isWord(word) {
		return p.errorf("expected %s, got %s", word, p.tok)
	}
	return p.next()
}

// parseIfExists parses an optional IF EXISTS, or IF NOT EXISTS.
func (p *Parser) parseIfExists(not bool) (bool, error) {
	if found, err := p.acceptKeyword("IF"); !found || err != nil {
		return false, err
	}
	if not {
		if err := p.expectKeyword("NOT"); err != nil {
			return false, err
		}
	}
	return true, p.expectKeyword("EXISTS")
}

// parseNames parses a parenthesized list of names.
func (p *Parser) parseNames() ([]string, error) {
	if err := p.expectSymbol("("); err != nil {
		return nil, err
	}
	var names []string
	for {
		name, err := p.parseName()
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		if more, err := p.acceptSymbol(","); err != nil {
			return nil, err
		} else if !more {
			return names, p.expectSymbol(")")
		}
	}
}

func (p *Parser) isSymbol(sym string) bool {
	return p.tok.Kind == TokenSymbol && p.tok.Text == sym
}

func (p *Parser) acceptKeyword(kw string) (bool, error) {
	if !p.isKeyword(kw) {
		return false, nil
	}
	return true, p.next()
}

func (p *Parser) acceptSymbol(sym string) (bool, error) {
	if !p.isSymbol(sym) {
		return false, nil
	}
	return true, p.next()
}

func (p *Parser) expectKeyword(kw string) error {
	if !p.isKeyword(kw) {
		return p.errorf("expected %s, got %s", kw, p.tok)
	}
	return p.next()
}

func (p *Parser) expectSymbol(sym string) error {
	if !p.isSymbol(sym) {
		return p.errorf("expected %q, got %s", sym, p.tok)
	}
	return p.next()
}

func (p *Parser) parseName() (string, error) {
	if p.tok.Kind != TokenIdent && p.tok.Kind != TokenKeyword {
		return "", p.errorf("expected a name, got %s", p.tok)
	}
	name := p.tok.Text
	if err := p.next(); err != nil {
		return "", err
	}
	return name, nil
}

func (p *Parser) parseStatement() (Statement, error) {
	if p.tok.Kind == TokenKeyword {
		switch p.tok.Text {
		case "CREATE":
			return p.parseCreate()
		case "DROP":
			return p.parseDrop()
		case "INSERT":
			return p.parseInsert()
		case "SELECT":
			sel, err := p.parseSelect()
			if err != nil {
				return nil, err
			}
			return sel, nil
		case "UPDATE":
			return p.parseUpdate()
		case "DELETE":
			return p.parseDelete()
		case "BEGIN":
			return p.parseBegin()
		case "COMMIT":
			return &Commit{}, p.skipTransactionWord()
		case "ROLLBACK":
			return p.parseRollback()
		case "SHOW":
			if err := p.next(); err != nil {
				return nil, err
			}
			if found, err := p.acceptWord("INDEXES"); err != nil {
				return nil, err
			} else if found {
				return p.parseShowIndexes()
			}
			if err := p.expectKeyword("TABLES"); err != nil {
				return nil, err
			}
			return &ShowTables{}, nil
		case "DESCRIBE", "DESC":
			if err := p.next(); err != nil {
				return nil, err
			}
			name, err := p.parseName()
			if err != nil {
				return nil, err
			}
			return &Describe{Table: name}, nil
		}
	}
	switch {
	case p.isWord("EXPLAIN"):
		if err := p.next(); err != nil {
			return nil, err
		}
		if p.isWord("EXPLAIN") {
			return nil, p.errorf("EXPLAIN cannot be nested")
		}
		analyze := p.isWord("ANALYZE")
		if analyze {
			if err := p.next(); err != nil {
				return nil, err
			}
			if !p.isKeyword("SELECT") {
				return nil, p.errorf("EXPLAIN ANALYZE runs the statement and supports only SELECT")
			}
		}
		stmt, err := p.parseStatement()
		if err != nil {
			return nil, err
		}
		return &Explain{Statement: stmt, Analyze: analyze}, nil
	case p.isWord("ALTER"):
		return p.parseAlter()
	case p.isWord("PRAGMA"):
		return p.parsePragma()
	case p.isWord("VACUUM"):
		return &Vacuum{}, p.next()
	case p.isWord("SAVEPOINT"):
		return p.parseSavepoint()
	case p.isWord("RELEASE"):
		return p.parseRelease()
	}
	return nil, p.errorf("unexpected %s at start of statement", p.tok)
}

func (p *Parser) skipTransactionWord() error {
	if err := p.next(); err != nil {
		return err
	}
	_, err := p.acceptKeyword("TRANSACTION")
	return err
}

// parseRollback parses ROLLBACK [TRANSACTION] and ROLLBACK [TRANSACTION] TO
// [SAVEPOINT] name.
func (p *Parser) parseRollback() (Statement, error) {
	if err := p.next(); err != nil { // ROLLBACK
		return nil, err
	}
	if _, err := p.acceptKeyword("TRANSACTION"); err != nil {
		return nil, err
	}
	to, err := p.acceptWord("TO")
	if err != nil {
		return nil, err
	}
	if !to {
		return &Rollback{}, nil
	}
	if _, err := p.acceptWord("SAVEPOINT"); err != nil {
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	return &RollbackTo{Name: name}, nil
}

// parseSavepoint parses SAVEPOINT name.
func (p *Parser) parseSavepoint() (Statement, error) {
	if err := p.next(); err != nil { // SAVEPOINT
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	return &Savepoint{Name: name}, nil
}

// parseRelease parses RELEASE [SAVEPOINT] name.
func (p *Parser) parseRelease() (Statement, error) {
	if err := p.next(); err != nil { // RELEASE
		return nil, err
	}
	if _, err := p.acceptWord("SAVEPOINT"); err != nil {
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	return &Release{Name: name}, nil
}

func (p *Parser) parseBegin() (Statement, error) {
	if err := p.next(); err != nil { // BEGIN
		return nil, err
	}
	stmt := &Begin{}
	for word, mode := range map[string]BeginMode{"CONCURRENT": BeginConcurrent, "EXCLUSIVE": BeginExclusive, "IMMEDIATE": BeginExclusive} {
		if found, err := p.acceptWord(word); err != nil {
			return nil, err
		} else if found {
			stmt.Mode = mode
			break
		}
	}
	_, err := p.acceptKeyword("TRANSACTION")
	return stmt, err
}

func (p *Parser) parseShowIndexes() (Statement, error) {
	stmt := &ShowIndexes{}
	found, err := p.acceptKeyword("FROM")
	if found && err == nil {
		stmt.Table, err = p.parseName()
	}
	return stmt, err
}

func (p *Parser) parseAlter() (Statement, error) {
	if err := p.next(); err != nil { // ALTER
		return nil, err
	}
	if err := p.expectKeyword("TABLE"); err != nil {
		return nil, err
	}
	stmt := &AddColumn{}
	var err error
	if stmt.Table, err = p.parseName(); err != nil {
		return nil, err
	}
	if !p.isWord("ADD") {
		return nil, p.errorf("only ALTER TABLE ... ADD COLUMN is supported")
	}
	if err := p.next(); err != nil {
		return nil, err
	}
	if _, err := p.acceptWord("COLUMN"); err != nil {
		return nil, err
	}
	stmt.Column, err = p.parseColumnDef()
	return stmt, err
}

func (p *Parser) parsePragma() (Statement, error) {
	if err := p.next(); err != nil { // PRAGMA
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &Pragma{Name: strings.ToLower(name)}
	if found, err := p.acceptSymbol("="); err != nil {
		return nil, err
	} else if found {
		n, err := p.parseInt()
		if err != nil {
			return nil, err
		}
		stmt.Value = &n
	}
	return stmt, nil
}

func (p *Parser) parseCreateIndex(unique bool) (Statement, error) {
	if err := p.expectKeyword("INDEX"); err != nil {
		return nil, err
	}
	stmt := &CreateIndex{Unique: unique, Using: "btree"}
	var err error
	if stmt.IfNotExists, err = p.parseIfExists(true); err != nil {
		return nil, err
	}
	if stmt.Name, err = p.parseName(); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("ON"); err != nil {
		return nil, err
	}
	if stmt.Table, err = p.parseName(); err != nil {
		return nil, err
	}
	if found, err := p.acceptWord("USING"); err != nil {
		return nil, err
	} else if found {
		method, err := p.parseName()
		if err != nil {
			return nil, err
		}
		stmt.Using = strings.ToLower(method)
		if stmt.Using != "btree" && stmt.Using != "hnsw" {
			return nil, p.errorf("unknown index method %q, expected btree or hnsw", method)
		}
	}
	if stmt.Using == "hnsw" {
		return stmt, p.parseHNSW(stmt)
	}
	stmt.Columns, err = p.parseNames()
	return stmt, err
}

// parseHNSW parses (column [metric]) [WITH (name = number, ...)].
func (p *Parser) parseHNSW(stmt *CreateIndex) error {
	if stmt.Unique {
		return p.errorf("an hnsw index cannot be UNIQUE")
	}
	if err := p.expectSymbol("("); err != nil {
		return err
	}
	column, err := p.parseName()
	if err != nil {
		return err
	}
	stmt.Columns = []string{column}
	stmt.Metric = metricEuclidean
	if !p.isSymbol(")") {
		name, err := p.parseName()
		if err != nil {
			return err
		}
		switch strings.ToLower(name) {
		case metricEuclidean, metricCosine, metricInnerProduct:
			stmt.Metric = strings.ToLower(name)
		default:
			return p.errorf("unknown distance %q, expected euclidean, cosine or inner_product", name)
		}
	}
	if err := p.expectSymbol(")"); err != nil {
		return err
	}
	if found, err := p.acceptWord("WITH"); !found || err != nil {
		return err
	}
	if err := p.expectSymbol("("); err != nil {
		return err
	}
	stmt.Options = make(map[string]int)
	for {
		name, err := p.parseName()
		if err != nil {
			return err
		}
		if err := p.expectSymbol("="); err != nil {
			return err
		}
		if stmt.Options[strings.ToLower(name)], err = p.parseInt(); err != nil {
			return err
		}
		if more, err := p.acceptSymbol(","); err != nil {
			return err
		} else if !more {
			return p.expectSymbol(")")
		}
	}
}

func (p *Parser) parseCreate() (Statement, error) {
	if err := p.next(); err != nil { // CREATE
		return nil, err
	}
	if unique, err := p.acceptKeyword("UNIQUE"); err != nil {
		return nil, err
	} else if unique || p.isKeyword("INDEX") {
		return p.parseCreateIndex(unique)
	}
	if !p.isKeyword("TABLE") {
		return nil, p.errorf("expected TABLE or INDEX after CREATE, got %s", p.tok)
	}
	if err := p.next(); err != nil {
		return nil, err
	}

	stmt := &CreateTable{}
	if p.isKeyword("IF") {
		if err := p.next(); err != nil {
			return nil, err
		}
		if err := p.expectKeyword("NOT"); err != nil {
			return nil, err
		}
		if err := p.expectKeyword("EXISTS"); err != nil {
			return nil, err
		}
		stmt.IfNotExists = true
	}

	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt.Name = name

	if err := p.expectSymbol("("); err != nil {
		return nil, err
	}

	var tablePK string
	for {
		if p.isKeyword("PRIMARY") {
			if tablePK != "" {
				return nil, p.errorf("multiple PRIMARY KEY declarations")
			}
			if err := p.next(); err != nil {
				return nil, err
			}
			if err := p.expectKeyword("KEY"); err != nil {
				return nil, err
			}
			if err := p.expectSymbol("("); err != nil {
				return nil, err
			}
			tablePK, err = p.parseName()
			if err != nil {
				return nil, err
			}
			if p.isSymbol(",") {
				return nil, p.errorf("composite PRIMARY KEY is not supported")
			}
			if err := p.expectSymbol(")"); err != nil {
				return nil, err
			}
		} else {
			col, err := p.parseColumnDef()
			if err != nil {
				return nil, err
			}
			stmt.Columns = append(stmt.Columns, col)
		}
		if p.isSymbol(",") {
			if err := p.next(); err != nil {
				return nil, err
			}
			continue
		}
		break
	}
	if err := p.expectSymbol(")"); err != nil {
		return nil, err
	}

	if tablePK != "" {
		found := false
		for i := range stmt.Columns {
			if stmt.Columns[i].Name == tablePK {
				stmt.Columns[i].PrimaryKey = true
				found = true
			}
		}
		if !found {
			return nil, p.errorf("PRIMARY KEY column %q is not defined", tablePK)
		}
	}
	return stmt, nil
}

// parseType parses the name of a type. The length in VARCHAR(n) is accepted and
// ignored.
func (p *Parser) parseType() (typ DataType, dim int, err error) {
	if p.tok.Kind != TokenKeyword && p.tok.Kind != TokenIdent {
		return 0, 0, p.errorf("expected a type, got %s", p.tok)
	}
	name := p.tok.Text
	typ, ok := ParseDataType(name)
	if !ok {
		return 0, 0, p.errorf("unknown column type %q", name)
	}
	if err := p.next(); err != nil {
		return 0, 0, err
	}
	if strings.EqualFold(name, "DOUBLE") {
		if _, err := p.acceptWord("PRECISION"); err != nil {
			return 0, 0, err
		}
	}
	if p.isSymbol("(") {
		if err := p.next(); err != nil {
			return 0, 0, err
		}
		if p.tok.Kind != TokenInt {
			return 0, 0, p.errorf("expected a length")
		}
		length, err := strconv.Atoi(p.tok.Text)
		if err != nil {
			return 0, 0, p.errorf("invalid type length %q", p.tok.Text)
		}
		if typ == VectorType {
			if length <= 0 {
				return 0, 0, p.errorf("VECTOR dimension must be positive")
			}
			dim = length
		}
		if err := p.next(); err != nil {
			return 0, 0, err
		}
		if err := p.expectSymbol(")"); err != nil {
			return 0, 0, err
		}
	}
	if typ == VectorType && dim == 0 {
		return 0, 0, p.errorf("VECTOR requires a dimension, for example VECTOR(3)")
	}
	return typ, dim, nil
}

func (p *Parser) parseColumnDef() (ColumnDef, error) {
	var col ColumnDef
	name, err := p.parseName()
	if err != nil {
		return col, err
	}
	col.Name = name

	if col.Type, col.VectorDim, err = p.parseType(); err != nil {
		return col, err
	}

	for {
		switch {
		case p.isKeyword("PRIMARY"):
			if err := p.next(); err != nil {
				return col, err
			}
			if err := p.expectKeyword("KEY"); err != nil {
				return col, err
			}
			col.PrimaryKey = true
		case p.isKeyword("NOT"):
			if err := p.next(); err != nil {
				return col, err
			}
			if err := p.expectKeyword("NULL"); err != nil {
				return col, err
			}
			col.NotNull = true
		case p.isKeyword("UNIQUE"):
			if err := p.next(); err != nil {
				return col, err
			}
			col.Unique = true
		case p.isKeyword("DEFAULT"):
			if err := p.next(); err != nil {
				return col, err
			}
			expr, err := p.parseExpr()
			if err != nil {
				return col, err
			}
			col.Default = expr
		case p.isKeyword("NULL"):
			if err := p.next(); err != nil {
				return col, err
			}
		default:
			return col, nil
		}
	}
}

func (p *Parser) parseDrop() (Statement, error) {
	if err := p.next(); err != nil {
		return nil, err
	}
	if found, err := p.acceptKeyword("INDEX"); err != nil {
		return nil, err
	} else if found {
		stmt := &DropIndex{}
		var err error
		if stmt.IfExists, err = p.parseIfExists(false); err != nil {
			return nil, err
		}
		stmt.Name, err = p.parseName()
		return stmt, err
	}
	if err := p.expectKeyword("TABLE"); err != nil {
		return nil, err
	}
	stmt := &DropTable{}
	if p.isKeyword("IF") {
		if err := p.next(); err != nil {
			return nil, err
		}
		if err := p.expectKeyword("EXISTS"); err != nil {
			return nil, err
		}
		stmt.IfExists = true
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt.Name = name
	return stmt, nil
}

func (p *Parser) parseInsert() (Statement, error) {
	if err := p.next(); err != nil { // INSERT
		return nil, err
	}
	if err := p.expectKeyword("INTO"); err != nil {
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &Insert{Table: name}

	if p.isSymbol("(") {
		if err := p.next(); err != nil {
			return nil, err
		}
		for {
			col, err := p.parseName()
			if err != nil {
				return nil, err
			}
			stmt.Columns = append(stmt.Columns, col)
			if p.isSymbol(",") {
				if err := p.next(); err != nil {
					return nil, err
				}
				continue
			}
			break
		}
		if err := p.expectSymbol(")"); err != nil {
			return nil, err
		}
	}

	if err := p.expectKeyword("VALUES"); err != nil {
		return nil, err
	}
	for {
		if err := p.expectSymbol("("); err != nil {
			return nil, err
		}
		var row []Expr
		if !p.isSymbol(")") {
			for {
				expr, err := p.parseExpr()
				if err != nil {
					return nil, err
				}
				row = append(row, expr)
				if p.isSymbol(",") {
					if err := p.next(); err != nil {
						return nil, err
					}
					continue
				}
				break
			}
		}
		if err := p.expectSymbol(")"); err != nil {
			return nil, err
		}
		stmt.Rows = append(stmt.Rows, row)
		if p.isSymbol(",") {
			if err := p.next(); err != nil {
				return nil, err
			}
			continue
		}
		break
	}
	return stmt, nil
}

func (p *Parser) parseSelect() (*Select, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	if err := p.next(); err != nil { // SELECT
		return nil, err
	}
	stmt := &Select{}
	var err error
	if p.isKeyword("DISTINCT") {
		stmt.Distinct = true
		if err := p.next(); err != nil {
			return nil, err
		}
	}

	for {
		if p.isSymbol("*") {
			if err := p.next(); err != nil {
				return nil, err
			}
			stmt.Items = append(stmt.Items, SelectItem{Star: true})
		} else if table, ok, err := p.parseTableStar(); err != nil {
			return nil, err
		} else if ok {
			stmt.Items = append(stmt.Items, SelectItem{Star: true, Table: table})
		} else {
			expr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			item := SelectItem{Expr: expr}
			if p.isKeyword("AS") {
				if err := p.next(); err != nil {
					return nil, err
				}
				alias, err := p.parseName()
				if err != nil {
					return nil, err
				}
				item.Alias = alias
			} else if p.tok.Kind == TokenIdent {
				item.Alias = p.tok.Text
				if err := p.next(); err != nil {
					return nil, err
				}
			}
			stmt.Items = append(stmt.Items, item)
		}
		if p.isSymbol(",") {
			if err := p.next(); err != nil {
				return nil, err
			}
			continue
		}
		break
	}

	if p.isKeyword("FROM") {
		if err := p.next(); err != nil {
			return nil, err
		}
		if stmt.Table, stmt.Alias, err = p.parseTableRef(); err != nil {
			return nil, err
		}
		if stmt.Joins, err = p.parseJoins(); err != nil {
			return nil, err
		}
	}

	if p.isKeyword("WHERE") {
		if err := p.next(); err != nil {
			return nil, err
		}
		stmt.Where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}

	if p.isKeyword("GROUP") {
		if err := p.next(); err != nil {
			return nil, err
		}
		if err := p.expectKeyword("BY"); err != nil {
			return nil, err
		}
		for {
			expr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			stmt.GroupBy = append(stmt.GroupBy, expr)
			if p.isSymbol(",") {
				if err := p.next(); err != nil {
					return nil, err
				}
				continue
			}
			break
		}
	}

	if p.isKeyword("HAVING") {
		if err := p.next(); err != nil {
			return nil, err
		}
		stmt.Having, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}

	if p.isKeyword("ORDER") {
		if err := p.next(); err != nil {
			return nil, err
		}
		if err := p.expectKeyword("BY"); err != nil {
			return nil, err
		}
		for {
			expr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			item := OrderItem{Expr: expr}
			if p.isKeyword("ASC") {
				if err := p.next(); err != nil {
					return nil, err
				}
			} else if p.isKeyword("DESC") {
				item.Desc = true
				if err := p.next(); err != nil {
					return nil, err
				}
			}
			stmt.OrderBy = append(stmt.OrderBy, item)
			if p.isSymbol(",") {
				if err := p.next(); err != nil {
					return nil, err
				}
				continue
			}
			break
		}
	}

	if p.isKeyword("LIMIT") {
		if err := p.next(); err != nil {
			return nil, err
		}
		n, param, err := p.parseCount()
		if err != nil {
			return nil, err
		}
		if found, err := p.acceptSymbol(","); err != nil {
			return nil, err
		} else if found { // LIMIT offset, count
			stmt.Offset, stmt.OffsetParam = n, param
			if stmt.Limit, stmt.LimitParam, err = p.parseCount(); err != nil {
				return nil, err
			}
			return stmt, nil
		}
		stmt.Limit, stmt.LimitParam = n, param
	}
	if found, err := p.acceptKeyword("OFFSET"); err != nil {
		return nil, err
	} else if found {
		if stmt.Offset, stmt.OffsetParam, err = p.parseCount(); err != nil {
			return nil, err
		}
	}
	return stmt, nil
}

// parseCount parses the number of a LIMIT or OFFSET clause, or a parameter.
func (p *Parser) parseCount() (*int, *Param, error) {
	if p.tok.Kind == TokenParam {
		param, err := p.parseParam()
		return nil, param, err
	}
	n, err := p.parseInt()
	return &n, nil, err
}

// parseTableStar parses table.* if that is what comes next.
func (p *Parser) parseTableStar() (string, bool, error) {
	if p.tok.Kind != TokenIdent {
		return "", false, nil
	}
	dot, err := p.peekN(1)
	if err != nil || dot.Kind != TokenSymbol || dot.Text != "." {
		return "", false, err
	}
	star, err := p.peekN(2)
	if err != nil || star.Kind != TokenSymbol || star.Text != "*" {
		return "", false, err
	}
	table := p.tok.Text
	for range 3 {
		if err := p.next(); err != nil {
			return "", false, err
		}
	}
	return table, true, nil
}

// parseTableRef parses a table name with an optional alias.
func (p *Parser) parseTableRef() (name, alias string, err error) {
	if name, err = p.parseName(); err != nil {
		return "", "", err
	}
	if found, err := p.acceptKeyword("AS"); err != nil {
		return "", "", err
	} else if found {
		alias, err = p.parseName()
		return name, alias, err
	}
	if p.tok.Kind == TokenIdent && !p.atJoin() {
		alias = p.tok.Text
		err = p.next()
	}
	return name, alias, err
}

func (p *Parser) atJoin() bool {
	for _, word := range []string{"JOIN", "INNER", "LEFT", "CROSS", "RIGHT", "FULL", "NATURAL"} {
		if p.isWord(word) {
			return true
		}
	}
	return false
}

func (p *Parser) parseJoins() ([]Join, error) {
	var joins []Join
	for {
		if found, err := p.acceptSymbol(","); err != nil {
			return nil, err
		} else if found {
			var join Join
			if join.Table, join.Alias, err = p.parseTableRef(); err != nil {
				return nil, err
			}
			joins = append(joins, join)
			continue
		}
		if !p.atJoin() {
			return joins, nil
		}
		var join Join
		cross := false
		switch {
		case p.isWord("LEFT"):
			join.Left = true
			if err := p.next(); err != nil {
				return nil, err
			}
			if _, err := p.acceptWord("OUTER"); err != nil {
				return nil, err
			}
		case p.isWord("CROSS"), p.isWord("INNER"):
			cross = p.isWord("CROSS")
			if err := p.next(); err != nil {
				return nil, err
			}
		case !p.isWord("JOIN"):
			return nil, p.errorf("%s JOIN is not supported, use JOIN or LEFT JOIN", strings.ToUpper(p.tok.Text))
		}
		if err := p.expectWord("JOIN"); err != nil {
			return nil, err
		}
		var err error
		if join.Table, join.Alias, err = p.parseTableRef(); err != nil {
			return nil, err
		}
		if !cross {
			if err := p.expectKeyword("ON"); err != nil {
				return nil, err
			}
			if join.On, err = p.parseExpr(); err != nil {
				return nil, err
			}
		}
		joins = append(joins, join)
	}
}

func (p *Parser) parseUpdate() (Statement, error) {
	if err := p.next(); err != nil { // UPDATE
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &Update{Table: name}
	if err := p.expectKeyword("SET"); err != nil {
		return nil, err
	}
	for {
		col, err := p.parseName()
		if err != nil {
			return nil, err
		}
		if err := p.expectSymbol("="); err != nil {
			return nil, err
		}
		value, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		stmt.Assignments = append(stmt.Assignments, Assignment{Column: col, Value: value})
		if p.isSymbol(",") {
			if err := p.next(); err != nil {
				return nil, err
			}
			continue
		}
		break
	}
	if p.isKeyword("WHERE") {
		if err := p.next(); err != nil {
			return nil, err
		}
		stmt.Where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	return stmt, nil
}

func (p *Parser) parseDelete() (Statement, error) {
	if err := p.next(); err != nil { // DELETE
		return nil, err
	}
	if err := p.expectKeyword("FROM"); err != nil {
		return nil, err
	}
	name, err := p.parseName()
	if err != nil {
		return nil, err
	}
	stmt := &Delete{Table: name}
	if p.isKeyword("WHERE") {
		if err := p.next(); err != nil {
			return nil, err
		}
		stmt.Where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	return stmt, nil
}

func (p *Parser) parseInt() (int, error) {
	if p.tok.Kind != TokenInt {
		return 0, p.errorf("expected an integer, got %s", p.tok)
	}
	n, err := strconv.Atoi(p.tok.Text)
	if err != nil {
		return 0, p.errorf("invalid integer %q", p.tok.Text)
	}
	if err := p.next(); err != nil {
		return 0, err
	}
	return n, nil
}

// Expression parsing.

func (p *Parser) parseExpr() (Expr, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer p.leave()
	return p.parseOr()
}

// parseParam parses ? or $1.
func (p *Parser) parseParam() (*Param, error) {
	numbered := p.tok.Text != "?"
	if p.params > 0 && numbered != p.numbered {
		return nil, p.errorf("parameters must be all ? or all numbered")
	}
	p.numbered = numbered
	index := p.params
	if numbered {
		n, err := strconv.Atoi(p.tok.Text[1:])
		if err != nil || n < 1 {
			return nil, p.errorf("invalid parameter %q", p.tok.Text)
		}
		index = n - 1
	}
	if index >= maxParams {
		return nil, p.errorf("too many parameters")
	}
	p.params = max(p.params, index+1)
	return &Param{Index: index}, p.next()
}

// parseSubselect parses the rest of a subquery after the opening parenthesis.
func (p *Parser) parseSubselect() (*Select, error) {
	sel, err := p.parseSelect()
	if err != nil {
		return nil, err
	}
	return sel, p.expectSymbol(")")
}

// atSubquery reports whether the parser is at ( SELECT.
func (p *Parser) atSubquery() (bool, error) {
	if !p.isSymbol("(") {
		return false, nil
	}
	tok, err := p.peekN(1)
	return tok.Kind == TokenKeyword && tok.Text == "SELECT", err
}

// parseIn parses what follows IN.
func (p *Parser) parseIn(operand Expr, not bool) (Expr, error) {
	sub, err := p.atSubquery()
	if err != nil {
		return nil, err
	}
	if sub {
		if err := p.next(); err != nil {
			return nil, err
		}
		sel, err := p.parseSubselect()
		return &In{Operand: operand, Select: sel, Not: not}, err
	}
	list, err := p.parseExprList()
	return &In{Operand: operand, List: list, Not: not}, err
}

func (p *Parser) parseOr() (Expr, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for n := 0; p.isKeyword("OR"); n++ {
		if n == maxChain {
			return nil, p.errorf("expression is too long")
		}
		if err := p.next(); err != nil {
			return nil, err
		}
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &Binary{Op: "OR", Left: left, Right: right}
	}
	return left, nil
}

func (p *Parser) parseAnd() (Expr, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for n := 0; p.isKeyword("AND"); n++ {
		if n == maxChain {
			return nil, p.errorf("expression is too long")
		}
		if err := p.next(); err != nil {
			return nil, err
		}
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		left = &Binary{Op: "AND", Left: left, Right: right}
	}
	return left, nil
}

func (p *Parser) parseNot() (Expr, error) {
	if p.isKeyword("NOT") {
		if err := p.enter(); err != nil {
			return nil, err
		}
		defer p.leave()
		if err := p.next(); err != nil {
			return nil, err
		}
		operand, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &Unary{Op: "NOT", Operand: operand}, nil
	}
	return p.parseComparison()
}

func (p *Parser) parseComparison() (Expr, error) {
	left, err := p.parseAdditive()
	if err != nil {
		return nil, err
	}

	for n := 0; ; n++ {
		if n == maxChain {
			return nil, p.errorf("expression is too long")
		}
		switch {
		case p.isSymbol("="), p.isSymbol("!="), p.isSymbol("<>"), p.isSymbol("<"),
			p.isSymbol("<="), p.isSymbol(">"), p.isSymbol(">="):
			op := p.tok.Text
			if op == "<>" {
				op = "!="
			}
			if err := p.next(); err != nil {
				return nil, err
			}
			right, err := p.parseAdditive()
			if err != nil {
				return nil, err
			}
			left = &Binary{Op: op, Left: left, Right: right}
		case p.isKeyword("IS"):
			if err := p.next(); err != nil {
				return nil, err
			}
			not := false
			if p.isKeyword("NOT") {
				not = true
				if err := p.next(); err != nil {
					return nil, err
				}
			}
			if err := p.expectKeyword("NULL"); err != nil {
				return nil, err
			}
			left = &IsNull{Operand: left, Not: not}
		case p.isKeyword("IN"):
			if err := p.next(); err != nil {
				return nil, err
			}
			if left, err = p.parseIn(left, false); err != nil {
				return nil, err
			}
		case p.isKeyword("BETWEEN"):
			if err := p.next(); err != nil {
				return nil, err
			}
			low, err := p.parseAdditive()
			if err != nil {
				return nil, err
			}
			if err := p.expectKeyword("AND"); err != nil {
				return nil, err
			}
			high, err := p.parseAdditive()
			if err != nil {
				return nil, err
			}
			left = &Between{Operand: left, Low: low, High: high}
		case p.isKeyword("LIKE"):
			if err := p.next(); err != nil {
				return nil, err
			}
			pattern, err := p.parseAdditive()
			if err != nil {
				return nil, err
			}
			left = &Like{Operand: left, Pattern: pattern}
		case p.isKeyword("NOT"):
			next, err := p.peekN(1)
			if err != nil {
				return nil, err
			}
			if next.Kind != TokenKeyword {
				return left, nil
			}
			switch next.Text {
			case "IN":
				if err := p.next(); err != nil { // NOT
					return nil, err
				}
				if err := p.next(); err != nil { // IN
					return nil, err
				}
				if left, err = p.parseIn(left, true); err != nil {
					return nil, err
				}
			case "BETWEEN":
				if err := p.next(); err != nil {
					return nil, err
				}
				if err := p.next(); err != nil {
					return nil, err
				}
				low, err := p.parseAdditive()
				if err != nil {
					return nil, err
				}
				if err := p.expectKeyword("AND"); err != nil {
					return nil, err
				}
				high, err := p.parseAdditive()
				if err != nil {
					return nil, err
				}
				left = &Between{Operand: left, Low: low, High: high, Not: true}
			case "LIKE":
				if err := p.next(); err != nil {
					return nil, err
				}
				if err := p.next(); err != nil {
					return nil, err
				}
				pattern, err := p.parseAdditive()
				if err != nil {
					return nil, err
				}
				left = &Like{Operand: left, Pattern: pattern, Not: true}
			default:
				return left, nil
			}
		default:
			return left, nil
		}
	}
}

func (p *Parser) parseExprList() ([]Expr, error) {
	if err := p.expectSymbol("("); err != nil {
		return nil, err
	}
	var list []Expr
	if !p.isSymbol(")") {
		for {
			expr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			list = append(list, expr)
			if p.isSymbol(",") {
				if err := p.next(); err != nil {
					return nil, err
				}
				continue
			}
			break
		}
	}
	if err := p.expectSymbol(")"); err != nil {
		return nil, err
	}
	return list, nil
}

func (p *Parser) parseAdditive() (Expr, error) {
	left, err := p.parseMultiplicative()
	if err != nil {
		return nil, err
	}
	for n := 0; p.isSymbol("+") || p.isSymbol("-"); n++ {
		if n == maxChain {
			return nil, p.errorf("expression is too long")
		}
		op := p.tok.Text
		if err := p.next(); err != nil {
			return nil, err
		}
		right, err := p.parseMultiplicative()
		if err != nil {
			return nil, err
		}
		left = &Binary{Op: op, Left: left, Right: right}
	}
	return left, nil
}

func (p *Parser) parseMultiplicative() (Expr, error) {
	left, err := p.parseConcat()
	if err != nil {
		return nil, err
	}
	for n := 0; p.isSymbol("*") || p.isSymbol("/") || p.isSymbol("%"); n++ {
		if n == maxChain {
			return nil, p.errorf("expression is too long")
		}
		op := p.tok.Text
		if err := p.next(); err != nil {
			return nil, err
		}
		right, err := p.parseConcat()
		if err != nil {
			return nil, err
		}
		left = &Binary{Op: op, Left: left, Right: right}
	}
	return left, nil
}

func (p *Parser) parseConcat() (Expr, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for n := 0; p.isSymbol("||"); n++ {
		if n == maxChain {
			return nil, p.errorf("expression is too long")
		}
		if err := p.next(); err != nil {
			return nil, err
		}
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = &Binary{Op: "||", Left: left, Right: right}
	}
	return left, nil
}

func (p *Parser) parseUnary() (Expr, error) {
	if p.isSymbol("+") || p.isSymbol("-") {
		if err := p.enter(); err != nil {
			return nil, err
		}
		defer p.leave()
		op := p.tok.Text
		if err := p.next(); err != nil {
			return nil, err
		}
		// The smallest integer has no positive counterpart, so its literal only
		// exists together with the minus.
		if op == "-" && p.tok.Kind == TokenInt && strings.TrimLeft(p.tok.Text, "0") == "9223372036854775808" {
			return &Literal{Value: IntValue(math.MinInt64)}, p.next()
		}
		operand, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &Unary{Op: op, Operand: operand}, nil
	}
	e, err := p.parsePrimary()
	if err != nil {
		return nil, err
	}
	for n := 0; p.isSymbol("::"); n++ { // the PostgreSQL way to write CAST
		if n == maxDepth {
			return nil, p.errorf("expression is too long")
		}
		if err := p.next(); err != nil {
			return nil, err
		}
		cast := &Cast{Operand: e}
		if cast.Type, cast.VectorDim, err = p.parseType(); err != nil {
			return nil, err
		}
		e = cast
	}
	return e, nil
}

// atCast reports whether the parser is at CAST followed by a parenthesis. CAST
// alone can still be a name.
func (p *Parser) atCast() bool {
	if !p.isWord("CAST") {
		return false
	}
	next, err := p.peekN(1)
	return err == nil && next.Kind == TokenSymbol && next.Text == "("
}

func (p *Parser) parseCast() (Expr, error) {
	if err := p.next(); err != nil { // CAST
		return nil, err
	}
	if err := p.next(); err != nil { // (
		return nil, err
	}
	operand, err := p.parseExpr()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("AS"); err != nil {
		return nil, err
	}
	cast := &Cast{Operand: operand}
	if cast.Type, cast.VectorDim, err = p.parseType(); err != nil {
		return nil, err
	}
	return cast, p.expectSymbol(")")
}

func (p *Parser) parsePrimary() (Expr, error) {
	if p.atCast() {
		return p.parseCast()
	}
	switch p.tok.Kind {
	case TokenParam:
		return p.parseParam()
	case TokenInt:
		n, err := strconv.ParseInt(p.tok.Text, 10, 64)
		if err != nil {
			return nil, p.errorf("invalid integer %q", p.tok.Text)
		}
		if err := p.next(); err != nil {
			return nil, err
		}
		return &Literal{Value: IntValue(n)}, nil
	case TokenFloat:
		f, err := strconv.ParseFloat(p.tok.Text, 64)
		if err != nil {
			return nil, p.errorf("invalid float %q", p.tok.Text)
		}
		if err := p.next(); err != nil {
			return nil, err
		}
		return &Literal{Value: RealValue(f)}, nil
	case TokenString:
		value := TextValue(p.tok.Text)
		if err := p.next(); err != nil {
			return nil, err
		}
		return &Literal{Value: value}, nil
	case TokenKeyword:
		switch p.tok.Text {
		case "EXISTS":
			if err := p.next(); err != nil {
				return nil, err
			}
			if sub, err := p.atSubquery(); err != nil {
				return nil, err
			} else if !sub {
				return nil, p.errorf("expected a subquery after EXISTS")
			}
			if err := p.next(); err != nil {
				return nil, err
			}
			sel, err := p.parseSubselect()
			return &Subquery{Select: sel, Exists: true}, err
		case "NULL":
			if err := p.next(); err != nil {
				return nil, err
			}
			return &Literal{Value: NullValue()}, nil
		case "TRUE":
			if err := p.next(); err != nil {
				return nil, err
			}
			return &Literal{Value: BoolValue(true)}, nil
		case "FALSE":
			if err := p.next(); err != nil {
				return nil, err
			}
			return &Literal{Value: BoolValue(false)}, nil
		}
	case TokenIdent:
		name := p.tok.Text
		if err := p.next(); err != nil {
			return nil, err
		}
		if p.isSymbol("(") {
			return p.parseFuncCall(name)
		}
		if p.isSymbol(".") {
			if err := p.next(); err != nil {
				return nil, err
			}
			col, err := p.parseName()
			if err != nil {
				return nil, err
			}
			return &ColumnRef{Table: name, Name: col}, nil
		}
		return &ColumnRef{Name: name}, nil
	case TokenSymbol:
		if p.isSymbol("(") {
			if err := p.next(); err != nil {
				return nil, err
			}
			if p.isKeyword("SELECT") {
				sel, err := p.parseSubselect()
				return &Subquery{Select: sel}, err
			}
			expr, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			if err := p.expectSymbol(")"); err != nil {
				return nil, err
			}
			return expr, nil
		}
	}
	return nil, p.errorf("expected an expression, got %s", p.tok)
}

func (p *Parser) parseFuncCall(name string) (Expr, error) {
	if err := p.expectSymbol("("); err != nil {
		return nil, err
	}
	call := &FuncCall{Name: strings.ToUpper(name)}
	if p.isKeyword("DISTINCT") {
		if !isAggregateName(call.Name) {
			return nil, p.errorf("DISTINCT requires an aggregate function")
		}
		call.Distinct = true
		if err := p.next(); err != nil {
			return nil, err
		}
	}
	if p.isSymbol("*") {
		if call.Distinct {
			return nil, p.errorf("DISTINCT requires an expression, got *")
		}
		call.Star = true
		if err := p.next(); err != nil {
			return nil, err
		}
		if err := p.expectSymbol(")"); err != nil {
			return nil, err
		}
		return call, nil
	}
	if p.isSymbol(")") {
		if err := p.next(); err != nil {
			return nil, err
		}
		return call, nil
	}
	for {
		arg, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		call.Args = append(call.Args, arg)
		if p.isSymbol(",") {
			if err := p.next(); err != nil {
				return nil, err
			}
			continue
		}
		break
	}
	if err := p.expectSymbol(")"); err != nil {
		return nil, err
	}
	return call, nil
}
