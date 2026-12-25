package server

import (
	"bufio"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Youssef-joe/SoldierDB/engine/btree"
	"github.com/Youssef-joe/SoldierDB/engine/db"
	"github.com/Youssef-joe/SoldierDB/engine/sql"
	"github.com/Youssef-joe/SoldierDB/internal/version"
)

const (
	protocolVersion = 3 << 16
	codeCancel      = 80877102
	codeTLS         = 80877103
	codeGSS         = 80877104

	// maxLoginMessage limits what a client can send before it has logged in.
	maxLoginMessage = 10 << 10
	// maxMessage has room for the largest value twice, as escaped text.
	maxMessage = 2*btree.MaxValueSize + 1<<20

	// ioTimeout is how long a client may take to send the rest of a message or to
	// accept more data.
	ioTimeout = time.Minute
)

// pgError is an error with a PostgreSQL error code.
type pgError struct {
	code    string
	message string
}

func (e *pgError) Error() string { return e.message }

// conn is one client connection.
type conn struct {
	server *Server
	net    net.Conn
	id     uint32
	secret uint32
	refuse bool // the server is full

	in      *bufio.Reader
	out     *writer
	session *sql.Session

	statements map[string]*prepared
	portals    map[string]*portal
	// failed is set after an error inside a transaction. As in PostgreSQL, only
	// ROLLBACK is accepted then: a client that sent several statements at once
	// must not have the ones after the error committed.
	failed bool
	// skip is set after an error in the extended protocol. Messages are ignored
	// until the next Sync.
	skip bool

	mu      sync.Mutex
	ready   bool // waiting for a request outside of a transaction
	running bool // executing a statement
	killed  bool
}

type prepared struct {
	stmt *sql.Stmt // nil for an empty statement
	set  string    // the tag of a statement that is accepted and ignored
	oids []uint32
}

type portal struct {
	prepared *prepared
	args     []any
	formats  []int
	columns  []uint32
	result   *sql.Result
	sent     int
}

// drain closes the connection if it is idle, or else makes it end after the
// current transaction.
func (c *conn) drain() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ready || c.session == nil { // idle, or not logged in yet
		_ = c.net.SetReadDeadline(time.Unix(1, 0))
	}
}

func (c *conn) kill() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.killed = true
	if c.session != nil {
		c.session.Interrupt()
	}
	c.net.Close()
}

func (c *conn) cancel() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running {
		c.session.Interrupt()
	}
}

// Write implements io.Writer. The deadline moves with every write, so a large
// result may take as long as it needs while the client keeps reading.
func (c *conn) Write(p []byte) (int, error) {
	_ = c.net.SetWriteDeadline(time.Now().Add(ioTimeout))
	return c.net.Write(p)
}

func (c *conn) serve() {
	defer func() {
		if r := recover(); r != nil {
			c.server.logf("connection %d: internal error: %v\n%s", c.id, r, debug.Stack())
		}
		if c.session != nil {
			c.session.Close()
		}
		c.net.Close()
	}()
	c.out = &writer{Writer: bufio.NewWriterSize(c, 16<<10)}
	_ = c.net.SetReadDeadline(time.Now().Add(c.server.opts.LoginTimeout))
	ok, err := c.login()
	if err == nil && ok {
		err = c.loop()
	}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return
	}
	var pg *pgError
	switch {
	case errors.As(err, &pg):
	case errors.Is(err, os.ErrDeadlineExceeded) && c.server.isDraining():
		err = &pgError{"57P01", "the server is shutting down"}
	case errors.Is(err, os.ErrDeadlineExceeded):
		err = &pgError{"57P05", "closing the connection because of a timeout"}
	case errors.Is(err, errMessage):
		err = &pgError{"08P01", err.Error()}
	}
	c.server.logf("connection %d from %s: %v", c.id, c.net.RemoteAddr(), err)
	c.sendError("FATAL", err, "")
	_ = c.out.Flush()
}

// login handles everything up to the first request. It returns false if there is
// nothing more to do.
func (c *conn) login() (bool, error) {
	var user string
	for user == "" {
		// Without a buffer, so that nothing sent before the TLS handshake can be
		// taken for something sent after it.
		body, err := readBody(c.net, maxLoginMessage)
		if err != nil {
			return false, err
		}
		r := &reader{buf: body}
		code := r.int32()
		_, encrypted := c.net.(*tls.Conn)
		switch {
		case r.err != nil:
			return false, r.err
		case code == codeCancel:
			id, secret := r.int32(), r.int32()
			if r.err == nil {
				c.server.cancel(uint32(id), uint32(secret))
			}
			return false, nil
		case code == codeTLS && c.server.opts.TLS != nil && !encrypted:
			if _, err := c.Write([]byte{'S'}); err != nil {
				return false, err
			}
			tc := tls.Server(c.net, c.server.opts.TLS)
			c.mu.Lock()
			c.net = tc
			c.mu.Unlock()
			if err := tc.Handshake(); err != nil {
				return false, err
			}
		case code == codeTLS || code == codeGSS:
			if _, err := c.Write([]byte{'N'}); err != nil {
				return false, err
			}
		case code>>16 == protocolVersion>>16:
			if c.server.opts.TLS != nil && !encrypted {
				return false, &pgError{"28000", "this server requires TLS, connect with sslmode=require"}
			}
			var unknown []string
			for {
				key := r.string()
				if key == "" {
					break
				}
				value := r.string()
				if key == "user" {
					user = value
				}
				if strings.HasPrefix(key, "_pq_.") {
					unknown = append(unknown, key)
				}
			}
			if r.err != nil || user == "" {
				return false, &pgError{"28000", "the startup message has no user name"}
			}
			if code != protocolVersion || len(unknown) > 0 {
				c.out.begin('v') // offer the version that we have
				c.out.int32(protocolVersion)
				c.out.int32(uint32(len(unknown)))
				for _, name := range unknown {
					c.out.string(name)
				}
				c.out.end()
			}
		default:
			return false, &pgError{"0A000", fmt.Sprintf("unsupported protocol version %d.%d", code>>16, code&0xffff)}
		}
	}
	if c.refuse {
		return false, &pgError{"53300", "too many connections"}
	}
	c.in = bufio.NewReader(c.net)
	if len(c.server.opts.Users) > 0 {
		if err := c.authenticate(user); err != nil {
			return false, err
		}
	}
	c.out.begin('R')
	c.out.int32(0) // authentication is complete
	c.out.end()
	for _, p := range [][2]string{
		// Clients parse this as a PostgreSQL version and adapt to it.
		{"server_version", "14.0 (SoldierDB " + version.Version + ")"},
		{"server_encoding", "UTF8"}, {"client_encoding", "UTF8"},
		{"DateStyle", "ISO, MDY"}, {"TimeZone", "UTC"},
		{"integer_datetimes", "on"}, {"standard_conforming_strings", "on"},
	} {
		c.out.param(p[0], p[1])
	}
	c.out.begin('K')
	c.out.int32(c.id)
	c.out.int32(c.secret)
	c.out.end()

	session := c.server.engine.NewSession()
	session.SetConcurrent(true)
	c.mu.Lock()
	c.session = session
	killed := c.killed
	c.mu.Unlock()
	if killed {
		return false, net.ErrClosed
	}
	c.statements, c.portals = make(map[string]*prepared), make(map[string]*portal)
	return true, c.readyForQuery()
}

func (c *conn) authenticate(user string) error {
	v, known := c.server.opts.Users[user]
	if !known {
		h := hmac.New(sha256.New, c.server.mock)
		h.Write([]byte(user))
		v = &verifier{iterations: scramIterations, salt: h.Sum(nil)[:16], storedKey: make([]byte, sha256.Size)}
	}
	exchange := &scram{verifier: v, known: known}
	send := func(code uint32, data string) error {
		c.out.begin('R')
		c.out.int32(code)
		c.out.bytes([]byte(data))
		c.out.end()
		return c.out.Flush()
	}
	receive := func() (*reader, error) {
		kind, body, err := c.read(maxLoginMessage)
		if err == nil && kind != 'p' {
			err = errMessage
		}
		return &reader{buf: body}, err
	}

	if err := send(10, scramName+"\x00\x00"); err != nil {
		return err
	}
	r, err := receive()
	if err != nil {
		return err
	}
	if mechanism := r.string(); mechanism != scramName {
		return &pgError{"28000", "unsupported authentication mechanism"}
	}
	first := r.bytes(int(r.int32()))
	if r.err != nil {
		return r.err
	}
	nonce := make([]byte, 18)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	answer, err := exchange.first(string(first), b64.EncodeToString(nonce))
	if err != nil {
		return fmt.Errorf("%w: %w", errMessage, err)
	}
	if err := send(11, answer); err != nil {
		return err
	}
	if r, err = receive(); err != nil {
		return err
	}
	answer, ok, err := exchange.final(string(r.buf))
	if err != nil {
		return fmt.Errorf("%w: %w", errMessage, err)
	}
	if !ok {
		return &pgError{"28P01", fmt.Sprintf("password authentication failed for user %q", user)}
	}
	return send(12, answer)
}

func (c *conn) read(limit int) (kind byte, body []byte, err error) {
	if kind, err = c.in.ReadByte(); err != nil {
		return 0, nil, err
	}
	body, err = readBody(c.in, limit)
	return kind, body, err
}

// await reads the next request. How long it waits depends on the state.
func (c *conn) await() (kind byte, body []byte, err error) {
	timeout := c.server.opts.IdleTimeout
	if c.session.InTransaction() {
		timeout = c.server.opts.TxIdleTimeout
	}
	deadline := time.Time{}
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	c.mu.Lock()
	if c.ready && c.server.isDraining() {
		deadline = time.Unix(1, 0)
	}
	_ = c.net.SetReadDeadline(deadline)
	c.mu.Unlock()

	if _, err := c.in.Peek(1); err != nil {
		return 0, nil, err
	}
	c.mu.Lock()
	c.ready = false
	_ = c.net.SetReadDeadline(time.Now().Add(ioTimeout))
	c.mu.Unlock()
	return c.read(maxMessage)
}

func (c *conn) readyForQuery() error {
	status := byte('I')
	if c.session.InTransaction() {
		if status = 'T'; c.failed {
			status = 'E'
		}
	}
	c.out.begin('Z')
	c.out.byte(status)
	c.out.end()
	if err := c.out.Flush(); err != nil {
		return err
	}
	c.mu.Lock()
	c.ready = status == 'I'
	c.mu.Unlock()
	return nil
}

func (c *conn) loop() error {
	for {
		kind, body, err := c.await()
		if err != nil {
			return err
		}
		if kind == 'X' {
			return nil
		}
		r := &reader{buf: body}
		if kind == 'Q' {
			c.skip = false
			c.simpleQuery(r.string())
			if r.err != nil {
				return r.err
			}
			if err := c.readyForQuery(); err != nil {
				return err
			}
			continue
		}
		if kind == 'S' {
			c.skip = false
			if !c.session.InTransaction() {
				clear(c.portals)
			}
			if err := c.readyForQuery(); err != nil {
				return err
			}
			continue
		}
		if c.skip {
			continue
		}
		var query string
		switch kind {
		case 'P':
			query, err = c.parse(r)
		case 'B':
			err = c.bind(r)
		case 'D':
			err = c.describe(r)
		case 'E':
			err = c.executePortal(r)
		case 'C':
			what, name := r.byte(), r.string()
			if what == 'S' {
				delete(c.statements, name)
			} else {
				delete(c.portals, name)
			}
			c.out.empty('3')
		case 'H':
			if err := c.out.Flush(); err != nil {
				return err
			}
		default:
			return &pgError{"08P01", fmt.Sprintf("unexpected message %q", kind)}
		}
		if r.err != nil {
			return r.err
		}
		if err != nil {
			c.skip = true
			c.fail(err, query)
		}
	}
}

// fail reports the error of a request.
func (c *conn) fail(err error, query string) {
	c.failed = c.session.InTransaction()
	c.sendError("ERROR", err, query)
}

func (c *conn) sendError(severity string, err error, query string) {
	c.out.begin('E')
	field := func(kind byte, value string) {
		c.out.byte(kind)
		c.out.string(value)
	}
	field('S', severity)
	field('V', severity)
	field('C', errorCode(err))
	field('M', strings.TrimPrefix(err.Error(), "sql: "))
	var syntax *sql.SyntaxError
	if errors.As(err, &syntax) && syntax.Pos <= len(query) {
		field('P', fmt.Sprint(utf8.RuneCountInString(query[:syntax.Pos])+1))
	}
	c.out.byte(0)
	c.out.end()
}

// errorCode returns the SQLSTATE for an error. Drivers use it to tell apart what
// can be tried again.
func errorCode(err error) string {
	var pg *pgError
	var syntax *sql.SyntaxError
	switch text := err.Error(); {
	case errors.As(err, &pg):
		return pg.code
	case errors.As(err, &syntax):
		return "42601"
	case errors.Is(err, db.ErrConflict):
		return "40001"
	case errors.Is(err, sql.ErrConstraint) && strings.Contains(text, "cannot be NULL"):
		return "23502"
	case errors.Is(err, sql.ErrConstraint):
		return "23505"
	case errors.Is(err, sql.ErrTableNotFound):
		return "42P01"
	case errors.Is(err, sql.ErrTableExists), errors.Is(err, sql.ErrIndexExists):
		return "42P07"
	case errors.Is(err, sql.ErrColumnNotFound):
		return "42703"
	case errors.Is(err, sql.ErrIndexNotFound):
		return "42704"
	case errors.Is(err, sql.ErrOverflow):
		return "22003"
	case errors.Is(err, sql.ErrInterrupted):
		return "57014"
	case errors.Is(err, sql.ErrTxActive):
		return "25001"
	case errors.Is(err, sql.ErrNoTransaction):
		return "25P01"
	case errors.Is(err, sql.ErrSavepointNotFound):
		return "3B001"
	case errors.Is(err, db.ErrClosed):
		return "57P01"
	case strings.Contains(text, "division by zero"):
		return "22012"
	case strings.HasPrefix(text, "sql: "):
		return "42000"
	default:
		return "XX000"
	}
}

// ignored matches settings that drivers send when they connect. They have no
// meaning here, but refusing them would keep the drivers out.
var ignored = regexp.MustCompile(`(?is)^\s*(SET|RESET|DISCARD|DEALLOCATE)\s[^;]*;?\s*$`)

func (c *conn) prepare(query string) ([]*prepared, error) {
	if m := ignored.FindStringSubmatch(query); m != nil {
		return []*prepared{{set: strings.ToUpper(m[1])}}, nil
	}
	stmts, err := c.session.ParseAll(query)
	if err != nil {
		return nil, err
	}
	list := make([]*prepared, len(stmts))
	for i, stmt := range stmts {
		list[i] = &prepared{stmt: stmt}
	}
	return list, nil
}

// simpleQuery runs all statements of a query and stops at the first error. Every
// statement outside a transaction is committed on its own.
func (c *conn) simpleQuery(query string) {
	list, err := c.prepare(query)
	if err != nil {
		c.fail(err, query)
		return
	}
	if len(list) == 0 {
		c.out.empty('I')
		return
	}
	for _, p := range list {
		res, err := c.run(p, nil)
		if err != nil {
			c.fail(err, query)
			return
		}
		if res.Columns != nil {
			columns := oids(res.Types)
			c.rowDescription(res.Columns, columns, nil)
			for _, row := range res.Rows {
				if err := c.dataRow(row, columns, nil); err != nil {
					c.fail(err, query)
					return
				}
			}
		}
		c.complete(p, res, len(res.Rows))
	}
}

// run executes a statement. While it runs, the client can cancel it.
func (c *conn) run(p *prepared, args []any) (*sql.Result, error) {
	if p.stmt == nil {
		return &sql.Result{}, nil
	}
	if c.failed && c.session.InTransaction() {
		switch p.stmt.Statement().(type) {
		case *sql.Commit, *sql.Rollback:
			c.failed = false
			_, err := c.session.Exec("ROLLBACK")
			return &sql.Result{Message: "ROLLBACK"}, err
		case *sql.RollbackTo:
			// ROLLBACK TO a savepoint ends the failed state and keeps the
			// transaction open.
			res, err := p.stmt.Exec(args...)
			if err == nil {
				c.failed = false
			}
			return res, err
		}
		return nil, &pgError{"25P02", "the transaction has failed, statements are ignored until ROLLBACK"}
	}
	c.failed = false

	c.mu.Lock()
	c.running = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = false
		if !c.killed {
			c.session.Resume()
		}
		c.mu.Unlock()
	}()
	return p.stmt.Exec(args...)
}

func oids(types []sql.DataType) []uint32 {
	list := make([]uint32, len(types))
	for i, t := range types {
		list[i] = typeOID(t)
	}
	return list
}

// format returns the format code for column i: none means text for all, one code
// counts for all columns.
func format(formats []int, i int) int {
	switch {
	case len(formats) == 1:
		return formats[0]
	case i < len(formats):
		return formats[i]
	}
	return 0
}

func (c *conn) rowDescription(names []string, columns []uint32, formats []int) {
	c.out.begin('T')
	c.out.int16(len(names))
	for i, name := range names {
		c.out.string(name)
		c.out.int32(0) // not a column of a known table
		c.out.int16(0)
		c.out.int32(columns[i])
		c.out.int16(int(typeSize(columns[i])))
		c.out.int32(0xffffffff) // no type modifier
		c.out.int16(format(formats, i))
	}
	c.out.end()
}

func (c *conn) dataRow(row []sql.Value, columns []uint32, formats []int) error {
	c.out.begin('D')
	c.out.int16(len(row))
	for i, v := range row {
		switch {
		case v.Null:
			c.out.int32(0xffffffff)
		case format(formats, i) == 0:
			c.out.sized(encodeText(v))
		default:
			data, err := encodeBinary(v, columns[i])
			if err != nil {
				return err
			}
			c.out.sized(data)
		}
	}
	c.out.end()
	return nil
}

// complete sends the tag that says what a statement has done.
func (c *conn) complete(p *prepared, res *sql.Result, rows int) {
	tag := p.set
	if p.stmt != nil {
		switch p.stmt.Statement().(type) {
		case *sql.Select:
			tag = fmt.Sprintf("SELECT %d", rows)
		case *sql.Insert:
			tag = fmt.Sprintf("INSERT 0 %d", res.RowsAffected)
		case *sql.Update:
			tag = fmt.Sprintf("UPDATE %d", res.RowsAffected)
		case *sql.Delete:
			tag = fmt.Sprintf("DELETE %d", res.RowsAffected)
		case *sql.CreateTable:
			tag = "CREATE TABLE"
		case *sql.CreateIndex:
			tag = "CREATE INDEX"
		case *sql.DropTable:
			tag = "DROP TABLE"
		case *sql.DropIndex:
			tag = "DROP INDEX"
		case *sql.AddColumn:
			tag = "ALTER TABLE"
		case *sql.Explain:
			tag = "EXPLAIN"
		case *sql.Vacuum:
			tag = "VACUUM"
		case *sql.Begin, *sql.Commit, *sql.Rollback, *sql.Savepoint, *sql.RollbackTo, *sql.Release:
			tag = res.Message
		default:
			tag = "SHOW"
		}
	}
	c.out.begin('C')
	c.out.string(tag)
	c.out.end()
}

// The extended protocol splits a query into steps: Parse makes a prepared
// statement, Bind adds values and makes a portal, Execute runs it.

func (c *conn) parse(r *reader) (query string, err error) {
	name := r.string()
	query = r.string()
	declared := make([]uint32, r.int16())
	for i := range declared {
		declared[i] = uint32(r.int32())
	}
	if r.err != nil {
		return "", nil
	}
	if _, exists := c.statements[name]; exists && name != "" {
		return query, &pgError{"42P05", fmt.Sprintf("prepared statement %q already exists", name)}
	}
	list, err := c.prepare(query)
	if err != nil {
		return query, err
	}
	if len(list) > 1 {
		return query, &pgError{"42601", "cannot insert multiple commands into a prepared statement"}
	}
	p := &prepared{}
	if len(list) == 1 {
		p = list[0]
	}
	if p.stmt != nil {
		p.oids = make([]uint32, p.stmt.NumParams())
		copy(p.oids, declared)
	}
	c.statements[name] = p
	c.out.empty('1')
	return query, nil
}

func (c *conn) statement(name string) (*prepared, error) {
	if p := c.statements[name]; p != nil {
		return p, nil
	}
	return nil, &pgError{"26000", fmt.Sprintf("prepared statement %q does not exist", name)}
}

func (r *reader) formats() []int {
	list := make([]int, r.int16())
	for i := range list {
		list[i] = r.int16()
	}
	return list
}

func (c *conn) bind(r *reader) error {
	name, source := r.string(), r.string()
	formats := r.formats()
	values := make([][]byte, r.int16())
	for i := range values {
		if n := r.int32(); n >= 0 {
			values[i] = append([]byte{}, r.bytes(int(n))...)
		}
	}
	results := r.formats()
	if r.err != nil {
		return nil
	}
	p, err := c.statement(source)
	if err != nil {
		return err
	}
	if len(values) != len(p.oids) {
		return &pgError{"08P01", fmt.Sprintf("the statement needs %d parameters, got %d", len(p.oids), len(values))}
	}
	po := &portal{prepared: p, formats: results, args: make([]any, len(values))}
	var used []uint32
	for i, data := range values {
		oid := p.oids[i]
		if oid == oidUnspecified && format(formats, i) == 1 {
			// The client goes by the type it was told in Describe.
			if used == nil {
				if used, err = c.paramOIDs(p); err != nil {
					return err
				}
			}
			oid = used[i]
		}
		arg, err := decodeParam(data, format(formats, i), oid)
		if err != nil {
			return &pgError{"22P02", fmt.Sprintf("parameter $%d: %v", i+1, err)}
		}
		po.args[i] = arg
	}
	c.portals[name] = po
	c.out.empty('2')
	return nil
}

// paramOIDs returns the declared types of the parameters, and for the rest the
// types that they are used as.
func (c *conn) paramOIDs(p *prepared) ([]uint32, error) {
	if p.stmt == nil || len(p.oids) == 0 {
		return nil, nil
	}
	desc, err := p.stmt.Describe()
	if err != nil {
		return nil, err
	}
	list := oids(desc.Params)
	for i, oid := range p.oids {
		if oid != oidUnspecified {
			list[i] = oid
		}
	}
	return list, nil
}

func (c *conn) describe(r *reader) error {
	what, name := r.byte(), r.string()
	if r.err != nil {
		return nil
	}
	var p *prepared
	var po *portal
	if what == 'S' {
		var err error
		if p, err = c.statement(name); err != nil {
			return err
		}
		params, err := c.paramOIDs(p)
		if err != nil {
			return err
		}
		c.out.begin('t')
		c.out.int16(len(params))
		for _, oid := range params {
			c.out.int32(oid)
		}
		c.out.end()
	} else {
		if po = c.portals[name]; po == nil {
			return &pgError{"34000", fmt.Sprintf("portal %q does not exist", name)}
		}
		p = po.prepared
	}
	if p.stmt != nil {
		desc, err := p.stmt.Describe()
		if err != nil {
			return err
		}
		if desc.Columns != nil {
			var formats []int
			columns := oids(desc.Types)
			if po != nil {
				formats, po.columns = po.formats, columns
			}
			c.rowDescription(desc.Columns, columns, formats)
			return nil
		}
	}
	c.out.empty('n')
	return nil
}

func (c *conn) executePortal(r *reader) error {
	name, limit := r.string(), int(r.int32())
	if r.err != nil {
		return nil
	}
	po := c.portals[name]
	if po == nil {
		return &pgError{"34000", fmt.Sprintf("portal %q does not exist", name)}
	}
	if po.prepared.stmt == nil && po.prepared.set == "" {
		c.out.empty('I')
		return nil
	}
	if po.result == nil {
		res, err := c.run(po.prepared, po.args)
		if err != nil {
			return err
		}
		po.result = res
		if po.columns == nil {
			po.columns = oids(res.Types)
		}
	}
	start := po.sent
	for po.sent < len(po.result.Rows) {
		if limit > 0 && po.sent-start == limit {
			c.out.empty('s') // the client asks for the rest with another Execute
			return nil
		}
		if err := c.dataRow(po.result.Rows[po.sent], po.columns, po.formats); err != nil {
			return err
		}
		po.sent++
	}
	c.complete(po.prepared, po.result, po.sent-start)
	return nil
}
