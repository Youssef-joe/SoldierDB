package sql

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

var (
	// ErrNoTransaction is returned by COMMIT/ROLLBACK without BEGIN.
	ErrNoTransaction = errors.New("sql: no active transaction")
	// ErrTxActive is returned by BEGIN while a transaction is active, and by
	// statements that cannot run inside one.
	ErrTxActive = errors.New("sql: transaction already active")
	// ErrSavepointNotFound is returned by ROLLBACK TO and RELEASE for a name
	// that is not an active savepoint.
	ErrSavepointNotFound = errors.New("sql: savepoint not found")
)

// Engine is a SQL database backed by the durable KV store. It is safe for
// concurrent use.
//
// A transaction belongs to a session. The methods of Engine use one session that
// everybody shares, which is convenient for a program with a single thread of
// control. Goroutines that use BEGIN each need a session from NewSession.
type Engine struct {
	db *db.DB
	*Session

	mu       sync.Mutex
	sessions map[*Session]bool
	closed   bool
}

// Open opens or creates a SQL database file.
func Open(path string) (*Engine, error) {
	return OpenWithOptions(path, db.Options{})
}

// OpenWithOptions opens a SQL database with explicit options.
func OpenWithOptions(path string, opts db.Options) (*Engine, error) {
	d, err := db.OpenWithOptions(path, opts)
	if err != nil {
		return nil, err
	}
	e := &Engine{db: d, sessions: make(map[*Session]bool)}
	if err := e.upgrade(); err != nil {
		return nil, errors.Join(err, d.Close())
	}
	e.Session = e.NewSession()
	return e, nil
}

// upgrade creates the indexes behind UNIQUE columns, which files from before 0.2
// do not have.
func (e *Engine) upgrade() error {
	var old []string
	err := e.db.View(func(tx *db.Tx) error {
		tables, err := ListTables(tx)
		for _, table := range tables {
			if len(table.missingUnique()) > 0 {
				old = append(old, table.Name)
			}
		}
		return err
	})
	if err != nil {
		return err
	}
	for _, name := range old {
		err := e.db.Update(func(tx *db.Tx) error {
			table, err := LoadTable(tx, name)
			if err != nil {
				return err
			}
			if err := addUniqueIndexes(tx, table); err != nil {
				return err
			}
			return SaveTable(tx, table)
		})
		// If the rows cannot be indexed the table stays usable. Uniqueness is
		// then checked by reading all of it, as before.
		if err != nil && !errors.Is(err, ErrConstraint) {
			return fmt.Errorf("sql: index the UNIQUE columns of %s: %w", name, err)
		}
	}
	return nil
}

// Close rolls back the transactions of all sessions and closes the database.
func (e *Engine) Close() error {
	e.mu.Lock()
	e.closed = true
	sessions := e.sessions
	e.sessions = nil
	e.mu.Unlock()
	// At the same time, because one session may be waiting in BEGIN for the
	// transaction of another to end.
	var wg sync.WaitGroup
	for s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.shut()
		}()
	}
	wg.Wait()
	return e.db.Close()
}

// DB returns the underlying key-value database.
func (e *Engine) DB() *db.DB { return e.db }

// Session runs statements and holds the state of a transaction. It is safe for
// concurrent use, but goroutines that share a session also share its transaction.
type Session struct {
	engine    *Engine
	interrupt atomic.Bool

	// mu protects the fields below. It is held while a statement runs inside a
	// transaction, and not for statements outside of one.
	mu         sync.Mutex
	tx         *db.Tx
	savepoints []namedSavepoint
	closed     bool
	concurrent bool
	efSearch   int
}

// namedSavepoint is a SAVEPOINT of the active transaction. The slice of them in
// a session follows the order of the transaction's savepoints; a name can occur
// more than once.
type namedSavepoint struct {
	name string
	sp   db.Savepoint
}

// NewSession returns a session of its own. Close it when it is no longer needed.
func (e *Engine) NewSession() *Session {
	s := &Session{engine: e, efSearch: defaultEfSearch}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		s.closed = true
		return s
	}
	e.sessions[s] = true
	return s
}

// SetConcurrent makes BEGIN start a concurrent transaction unless it says
// otherwise. A concurrent transaction does not keep others from writing, but its
// COMMIT can fail with db.ErrConflict.
func (s *Session) SetConcurrent(on bool) {
	s.mu.Lock()
	s.concurrent = on
	s.mu.Unlock()
}

// Close rolls back an active transaction. The session cannot be used afterwards.
func (s *Session) Close() error {
	s.engine.mu.Lock()
	delete(s.engine.sessions, s)
	s.engine.mu.Unlock()
	s.shut()
	return nil
}

func (s *Session) shut() {
	s.Interrupt()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.tx != nil {
		s.tx.Rollback()
		s.tx = nil
	}
	s.savepoints = nil
}

// Interrupt stops the statement that is running, which fails with ErrInterrupted.
// Statements after it fail as well until Resume is called. An active transaction
// stays active.
func (s *Session) Interrupt() { s.interrupt.Store(true) }

// Resume ends the effect of Interrupt.
func (s *Session) Resume() { s.interrupt.Store(false) }

// InTransaction reports whether an explicit transaction is active.
func (s *Session) InTransaction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tx != nil
}

// Stmt is a prepared statement: parsed once, to be executed any number of times
// with different arguments.
type Stmt struct {
	session *Session
	stmt    Statement
	params  int
}

// ParseAll prepares every statement of the input.
func (s *Session) ParseAll(input string) ([]*Stmt, error) {
	list, err := parseAll(input)
	if err != nil {
		return nil, err
	}
	stmts := make([]*Stmt, len(list))
	for i, p := range list {
		stmts[i] = &Stmt{session: s, stmt: p.stmt, params: p.params}
	}
	return stmts, nil
}

// Prepare parses a single statement. It may contain parameters, written as ? or
// as $1, $2 and so on.
func (s *Session) Prepare(input string) (*Stmt, error) {
	stmts, err := s.ParseAll(input)
	if err != nil {
		return nil, err
	}
	if len(stmts) != 1 {
		return nil, fmt.Errorf("sql: expected one statement, got %d", len(stmts))
	}
	return stmts[0], nil
}

// Exec executes one or more semicolon-separated statements and returns the
// result of the last one. Outside a transaction every statement is committed on
// its own. With arguments, which take the place of the parameters, there can be
// only one statement.
func (s *Session) Exec(input string, args ...any) (*Result, error) {
	stmts, err := s.ParseAll(input)
	if err != nil {
		return nil, err
	}
	if len(args) > 0 && len(stmts) != 1 {
		return nil, fmt.Errorf("sql: arguments need exactly one statement, got %d", len(stmts))
	}
	last := &Result{}
	for _, stmt := range stmts {
		if last, err = stmt.Exec(args...); err != nil {
			return nil, err
		}
	}
	return last, nil
}

// ValueOf converts a Go value to a SQL value: nil, bool, integers, floats,
// strings, []float32 and []float64, and Value itself.
func ValueOf(arg any) (Value, error) {
	switch v := arg.(type) {
	case nil:
		return NullValue(), nil
	case Value:
		return v, nil
	case bool:
		return BoolValue(v), nil
	case int:
		return IntValue(int64(v)), nil
	case int8:
		return IntValue(int64(v)), nil
	case int16:
		return IntValue(int64(v)), nil
	case int32:
		return IntValue(int64(v)), nil
	case int64:
		return IntValue(v), nil
	case uint8:
		return IntValue(int64(v)), nil
	case uint16:
		return IntValue(int64(v)), nil
	case uint32:
		return IntValue(int64(v)), nil
	case uint:
		return ValueOf(uint64(v))
	case uint64:
		if v > math.MaxInt64 {
			return Value{}, fmt.Errorf("sql: argument %d is out of range for INTEGER", v)
		}
		return IntValue(int64(v)), nil
	case float32:
		return RealValue(float64(v)), nil
	case float64:
		return RealValue(v), nil
	case string:
		return TextValue(v), nil
	case []float32:
		return checkVector(VectorValue(v))
	case []float64:
		vector := make([]float32, len(v))
		for i, x := range v {
			vector[i] = float32(x)
		}
		return checkVector(Value{Type: VectorType, Vector: vector})
	default:
		return Value{}, fmt.Errorf("sql: unsupported argument type %T", arg)
	}
}

func checkVector(v Value) (Value, error) {
	if len(v.Vector) == 0 {
		return Value{}, fmt.Errorf("sql: a vector needs at least one component")
	}
	for _, x := range v.Vector {
		if f := float64(x); math.IsNaN(f) || math.IsInf(f, 0) {
			return Value{}, fmt.Errorf("sql: VECTOR components must be finite")
		}
	}
	return v, nil
}

// NumParams returns the number of parameters.
func (st *Stmt) NumParams() int { return st.params }

// Statement returns the parsed statement. It must not be modified.
func (st *Stmt) Statement() Statement { return st.stmt }

// Exec runs the statement with a value for every parameter. Values are never
// parsed as SQL. See ValueOf for the accepted types; an Argument can be passed
// as well.
func (st *Stmt) Exec(args ...any) (*Result, error) {
	if len(args) != st.params {
		return nil, fmt.Errorf("sql: statement has %d parameters, got %d arguments", st.params, len(args))
	}
	b := &binder{params: make([]Argument, len(args))}
	for i, arg := range args {
		if typed, ok := arg.(Argument); ok {
			b.params[i] = typed
			continue
		}
		value, err := ValueOf(arg)
		if err != nil {
			return nil, fmt.Errorf("sql: parameter $%d: %w", i+1, err)
		}
		b.params[i] = Argument{Value: value}
	}
	return st.session.execute(st.stmt, b)
}

// Description is the shape of a statement.
type Description struct {
	// Columns and Types describe the result. Columns is nil if the statement
	// returns no rows.
	Columns []string
	Types   []DataType
	// Params are the types that the parameters are used as, 0 if unknown.
	Params []DataType
}

// Describe checks the statement against the schema and returns its shape without
// running it.
func (st *Stmt) Describe() (*Description, error) {
	b := &binder{describing: true}
	desc := &Description{}
	s := st.session
	err := s.view(b, func() error {
		var err error
		switch stmt := st.stmt.(type) {
		case *Select:
			var plan *selectPlan
			if plan, _, err = b.planSelect(stmt, nil); err == nil {
				desc.Columns, desc.Types = plan.columns, plan.types
			}
		case *Insert:
			_, err = b.planInsert(stmt)
		case *Update:
			_, err = b.planUpdate(stmt)
		case *Delete:
			_, _, err = b.planRows(stmt.Table, stmt.Where)
		case *Explain:
			desc.Columns, desc.Types = []string{"plan"}, []DataType{TextType}
			_, err = b.execExplain(stmt)
		case *ShowTables, *ShowIndexes, *Describe:
			var res *Result
			if res, err = b.execStatement(stmt); err == nil {
				desc.Columns, desc.Types = res.Columns, res.Types
			}
		case *Pragma:
			desc.Columns, desc.Types = []string{stmt.Name}, []DataType{pragmaType(stmt)}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	desc.Params = make([]DataType, st.params)
	copy(desc.Params, b.types)
	return desc, nil
}

// view runs fn in the active transaction, or else in a read-only one.
func (s *Session) view(b *binder, fn func() error) error {
	s.mu.Lock()
	b.efSearch, b.interrupt = s.efSearch, &s.interrupt
	if s.closed {
		s.mu.Unlock()
		return db.ErrClosed
	}
	if s.tx != nil {
		defer s.mu.Unlock()
		b.tx = s.tx
		return fn()
	}
	s.mu.Unlock()
	return s.engine.db.View(func(tx *db.Tx) error {
		b.tx = tx
		return fn()
	})
}

func (s *Session) execute(stmt Statement, b *binder) (res *Result, err error) {
	if s.interrupt.Load() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed {
			return nil, db.ErrClosed
		}
		return nil, ErrInterrupted
	}
	switch stmt := stmt.(type) {
	case *Begin:
		return s.begin(stmt.Mode)
	case *Commit:
		return s.end("COMMIT", (*db.Tx).Commit)
	case *Rollback:
		return s.end("ROLLBACK", func(tx *db.Tx) error { tx.Rollback(); return nil })
	case *Savepoint:
		return s.savepoint(stmt.Name)
	case *RollbackTo:
		return s.rollbackTo(stmt.Name)
	case *Release:
		return s.release(stmt.Name)
	case *Vacuum:
		return s.vacuum()
	case *Pragma:
		return s.pragma(stmt)
	}

	run := func() error {
		before := b.tx.PagesRead()
		if res, err = b.execStatement(stmt); err != nil {
			return err
		}
		res.PagesRead = b.tx.PagesRead() - before
		return nil
	}
	if !changesData(stmt) {
		if err := s.view(b, run); err != nil {
			return nil, err
		}
		return res, nil
	}

	s.mu.Lock()
	b.efSearch, b.interrupt = s.efSearch, &s.interrupt
	if s.closed {
		s.mu.Unlock()
		return nil, db.ErrClosed
	}
	if s.tx != nil {
		defer s.mu.Unlock()
		// A statement that fails halfway must not leave half of its changes in
		// the transaction.
		b.tx = s.tx
		sp := s.tx.Savepoint()
		if err := run(); err != nil {
			s.tx.RollbackTo(sp)
			return nil, err
		}
		s.tx.Release(sp)
		return res, nil
	}
	s.mu.Unlock()
	err = s.engine.db.Update(func(tx *db.Tx) error {
		b.tx = tx
		return run()
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Session) begin(mode BeginMode) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, db.ErrClosed
	}
	if s.tx != nil {
		return nil, ErrTxActive
	}
	var err error
	if mode == BeginConcurrent || (mode == BeginDefault && s.concurrent) {
		s.tx, err = s.engine.db.BeginConcurrent(db.Serializable)
	} else {
		s.tx, err = s.engine.db.Begin(true)
	}
	if err != nil {
		s.tx = nil
		return nil, err
	}
	s.savepoints = nil
	return &Result{Message: "BEGIN"}, nil
}

func (s *Session) end(message string, finish func(*db.Tx) error) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tx == nil {
		return nil, ErrNoTransaction
	}
	tx := s.tx
	s.tx = nil
	s.savepoints = nil
	if err := finish(tx); err != nil {
		return nil, err
	}
	return &Result{Message: message}, nil
}

// findSavepoint returns the index of the newest savepoint with name, or -1.
// s.mu must be held.
func (s *Session) findSavepoint(name string) int {
	for i := len(s.savepoints) - 1; i >= 0; i-- {
		if strings.EqualFold(s.savepoints[i].name, name) {
			return i
		}
	}
	return -1
}

// savepoint starts a savepoint in the active transaction.
func (s *Session) savepoint(name string) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, db.ErrClosed
	}
	if s.tx == nil {
		return nil, ErrNoTransaction
	}
	s.savepoints = append(s.savepoints, namedSavepoint{name: name, sp: s.tx.Savepoint()})
	return &Result{Message: "SAVEPOINT"}, nil
}

// rollbackTo undoes the writes made since the newest savepoint with name and
// ends the savepoints nested in it. The named savepoint stays active, so it can
// be rolled back to again.
func (s *Session) rollbackTo(name string) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, db.ErrClosed
	}
	if s.tx == nil {
		return nil, ErrNoTransaction
	}
	i := s.findSavepoint(name)
	if i < 0 {
		return nil, fmt.Errorf("%w: %q", ErrSavepointNotFound, name)
	}
	// The transaction ends savepoints newest first, and RollbackTo ends the one
	// it returns to. End those above the named one, return to it, then start it
	// again at the same point.
	for j := len(s.savepoints) - 1; j > i; j-- {
		s.tx.RollbackTo(s.savepoints[j].sp)
	}
	s.tx.RollbackTo(s.savepoints[i].sp)
	s.savepoints[i].sp = s.tx.Savepoint()
	s.savepoints = s.savepoints[:i+1]
	return &Result{Message: "ROLLBACK"}, nil
}

// release ends the newest savepoint with name and the savepoints nested in it,
// keeping their writes.
func (s *Session) release(name string) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, db.ErrClosed
	}
	if s.tx == nil {
		return nil, ErrNoTransaction
	}
	i := s.findSavepoint(name)
	if i < 0 {
		return nil, fmt.Errorf("%w: %q", ErrSavepointNotFound, name)
	}
	// The transaction ends savepoints newest first.
	for j := len(s.savepoints) - 1; j >= i; j-- {
		s.tx.Release(s.savepoints[j].sp)
	}
	s.savepoints = s.savepoints[:i]
	return &Result{Message: "RELEASE"}, nil
}

// outside returns an error if the session has a transaction. Statements that
// work on the whole file would wait for it forever.
func (s *Session) outside(what string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return db.ErrClosed
	}
	if s.tx != nil {
		return fmt.Errorf("%w: %s cannot run inside it", ErrTxActive, what)
	}
	return nil
}

func (s *Session) vacuum() (*Result, error) {
	if err := s.outside("VACUUM"); err != nil {
		return nil, err
	}
	result, err := s.engine.db.Vacuum()
	if err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("%d bytes reclaimed, %d pages in use", result.Reclaimed(), result.PagesAfter)}, nil
}

func pragmaType(stmt *Pragma) DataType {
	if strings.EqualFold(stmt.Name, "hnsw_ef_search") {
		return IntegerType
	}
	return TextType
}

func (s *Session) pragma(stmt *Pragma) (*Result, error) {
	name := strings.ToLower(stmt.Name)
	result := func(values ...Value) *Result {
		res := &Result{Columns: []string{name}, Types: []DataType{pragmaType(stmt)}}
		for _, v := range values {
			res.Rows = append(res.Rows, []Value{v})
		}
		return res
	}
	if name == "hnsw_ef_search" {
		s.mu.Lock()
		defer s.mu.Unlock()
		if stmt.Value != nil {
			if *stmt.Value < 1 || *stmt.Value > 100000 {
				return nil, fmt.Errorf("sql: hnsw_ef_search must be between 1 and 100000")
			}
			s.efSearch = *stmt.Value
		}
		return result(IntValue(int64(s.efSearch))), nil
	}
	if stmt.Value != nil {
		return nil, fmt.Errorf("sql: PRAGMA %s takes no value", name)
	}
	switch name {
	case "integrity_check":
		if err := s.outside("PRAGMA integrity_check"); err != nil {
			return nil, err
		}
		problems, err := s.engine.Check()
		if err != nil {
			return nil, err
		}
		if len(problems) == 0 {
			return result(TextValue("ok")), nil
		}
		values := make([]Value, len(problems))
		for i, p := range problems {
			values[i] = TextValue(p)
		}
		return result(values...), nil
	case "wal_checkpoint":
		if err := s.outside("PRAGMA wal_checkpoint"); err != nil {
			return nil, err
		}
		if err := s.engine.db.Checkpoint(); err != nil {
			return nil, err
		}
		return result(TextValue("ok")), nil
	}
	return nil, fmt.Errorf("sql: unknown pragma %q, expected integrity_check, wal_checkpoint or hnsw_ef_search", stmt.Name)
}

// Check verifies the database file and that every index matches its table. It
// returns a description of every problem, up to a limit.
func (e *Engine) Check() ([]string, error) {
	problems, err := e.db.Check()
	if err != nil || len(problems) > 0 {
		return problems, err // the tables cannot be read reliably
	}
	err = e.db.View(func(tx *db.Tx) error {
		problems, err = checkTables(tx)
		return err
	})
	return problems, err
}
