// Package main builds the SoldierDB C shared library.
//
// The ABI uses integer handles instead of Go pointers so that C callers never
// hold memory owned by the Go runtime. Every string returned by the API is
// allocated with malloc and must be released with soldierdb_free_string.
package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef uint64_t soldierdb_handle;
typedef uint64_t soldierdb_result;
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"

	"github.com/Youssef-joe/SoldierDB/engine/sql"
	"github.com/Youssef-joe/SoldierDB/internal/version"
)

// abiVersion goes up when a change breaks programs compiled against an older
// header. New functions do not count. See docs/COMPATIBILITY.md.
const abiVersion = 1

func main() {}

// All kinds of handles are numbers from the same sequence, so a handle of the
// wrong kind is recognised as invalid.
var (
	mu         sync.Mutex
	nextHandle uint64 = 1
	databases         = make(map[uint64]*database)
	results           = make(map[uint64]*sql.Result)
	statements        = make(map[uint64]*statement)
)

// database is what a database handle stands for: a session, and the engine if
// the handle came from soldierdb_open.
type database struct {
	session *sql.Session
	engine  *sql.Engine
}

type statement struct {
	mu   sync.Mutex
	stmt *sql.Stmt
	args []any
}

func registerDatabase(d *database) C.uint64_t {
	mu.Lock()
	defer mu.Unlock()
	h := nextHandle
	nextHandle++
	databases[h] = d
	return C.uint64_t(h)
}

func lookupDatabase(h C.uint64_t) *database {
	mu.Lock()
	defer mu.Unlock()
	return databases[uint64(h)]
}

func registerStatement(st *statement) C.uint64_t {
	mu.Lock()
	defer mu.Unlock()
	h := nextHandle
	nextHandle++
	statements[h] = st
	return C.uint64_t(h)
}

func lookupStatement(h C.uint64_t) *statement {
	mu.Lock()
	defer mu.Unlock()
	return statements[uint64(h)]
}

func registerResult(r *sql.Result) C.uint64_t {
	mu.Lock()
	defer mu.Unlock()
	h := nextHandle
	nextHandle++
	results[h] = r
	return C.uint64_t(h)
}

func lookupResult(h C.uint64_t) *sql.Result {
	mu.Lock()
	defer mu.Unlock()
	return results[uint64(h)]
}

func setError(out **C.char, msg string) {
	if out != nil {
		*out = C.CString(msg)
	}
}

func cString(s string) *C.char {
	return C.CString(s)
}

// soldierdb_open opens or creates a database file. It returns 0 on failure and
// stores a malloc'd error message in err if err is not NULL.
//
//export soldierdb_open
func soldierdb_open(path *C.char, errOut **C.char) C.uint64_t {
	if path == nil {
		setError(errOut, "soldierdb_open: path is NULL")
		return 0
	}
	var engine *sql.Engine
	err := guard(func() (err error) {
		engine, err = sql.Open(C.GoString(path))
		return err
	})
	if err != nil {
		setError(errOut, err.Error())
		return 0
	}
	return registerDatabase(&database{session: engine.Session, engine: engine})
}

// soldierdb_session_open returns a handle for the same database with a transaction
// state of its own. Threads that use BEGIN need one each. The handle works
// wherever a database handle does and is closed with soldierdb_close.
//
//export soldierdb_session_open
func soldierdb_session_open(h C.uint64_t, errOut **C.char) C.uint64_t {
	db := lookupDatabase(h)
	if db == nil || db.engine == nil {
		setError(errOut, "soldierdb_session_open: invalid database handle")
		return 0
	}
	return registerDatabase(&database{session: db.engine.NewSession()})
}

// soldierdb_close rolls back an open transaction and closes a handle. Closing the
// handle from soldierdb_open closes the database, and its sessions with it.
//
//export soldierdb_close
func soldierdb_close(h C.uint64_t) {
	mu.Lock()
	db := databases[uint64(h)]
	delete(databases, uint64(h))
	mu.Unlock()
	switch {
	case db == nil:
	case db.engine != nil:
		_ = guard(db.engine.Close)
	default:
		_ = guard(db.session.Close)
	}
}

// soldierdb_version returns the version of the library as a malloc'd string, for
// example "0.2.0".
//
//export soldierdb_version
func soldierdb_version() *C.char { return cString(version.Version) }

// soldierdb_abi_version returns a number that changes only when programs compiled
// against an older header stop working.
//
//export soldierdb_abi_version
func soldierdb_abi_version() C.int { return abiVersion }

// soldierdb_exec executes one or more statements. On success it stores a result
// handle in out and returns 1. On failure it returns 0 and stores a malloc'd
// error message in err. The result handle must be freed with
// soldierdb_result_free.
//
//export soldierdb_exec
func soldierdb_exec(h C.uint64_t, query *C.char, out *C.uint64_t, errOut **C.char) C.int {
	if query == nil {
		setError(errOut, "soldierdb_exec: query is NULL")
		return 0
	}
	if out == nil {
		setError(errOut, "soldierdb_exec: result out-parameter is NULL")
		return 0
	}
	db := lookupDatabase(h)
	if db == nil {
		setError(errOut, "soldierdb_exec: invalid database handle")
		return 0
	}
	var res *sql.Result
	err := guard(func() (err error) {
		res, err = db.session.Exec(C.GoString(query))
		return err
	})
	if err != nil {
		setError(errOut, err.Error())
		return 0
	}
	*out = registerResult(res)
	return 1
}

// soldierdb_prepare parses one statement and returns a handle for it, or 0 and an
// error message. Parameters are written as ? or as $1, $2 and so on. They are NULL
// until a soldierdb_bind function sets them. Free the handle with
// soldierdb_stmt_free.
//
//export soldierdb_prepare
func soldierdb_prepare(h C.uint64_t, query *C.char, errOut **C.char) C.uint64_t {
	if query == nil {
		setError(errOut, "soldierdb_prepare: query is NULL")
		return 0
	}
	db := lookupDatabase(h)
	if db == nil {
		setError(errOut, "soldierdb_prepare: invalid database handle")
		return 0
	}
	var stmt *sql.Stmt
	err := guard(func() (err error) {
		stmt, err = db.session.Prepare(C.GoString(query))
		return err
	})
	if err != nil {
		setError(errOut, err.Error())
		return 0
	}
	return registerStatement(&statement{stmt: stmt, args: make([]any, stmt.NumParams())})
}

// soldierdb_stmt_param_count returns the number of parameters, or -1 for an
// invalid handle.
//
//export soldierdb_stmt_param_count
func soldierdb_stmt_param_count(h C.uint64_t) C.int {
	st := lookupStatement(h)
	if st == nil {
		return -1
	}
	return C.int(st.stmt.NumParams())
}

// bind sets a parameter. Like in SQL, the first one is number 1.
func bind(h C.uint64_t, index C.int, errOut **C.char, value any) C.int {
	st := lookupStatement(h)
	if st == nil {
		setError(errOut, "soldierdb_bind: invalid statement handle")
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if index < 1 || int(index) > len(st.args) {
		setError(errOut, fmt.Sprintf("soldierdb_bind: there is no parameter %d, the statement has %d", index, len(st.args)))
		return 0
	}
	st.args[index-1] = value
	return 1
}

// soldierdb_bind_null sets parameter index, counted from 1, to NULL. Like all bind
// functions it returns 1, or 0 and an error message. A value stays bound until it
// is replaced, also after the statement has run.
//
//export soldierdb_bind_null
func soldierdb_bind_null(h C.uint64_t, index C.int, errOut **C.char) C.int {
	return bind(h, index, errOut, nil)
}

// soldierdb_bind_int sets a parameter to an INTEGER.
//
//export soldierdb_bind_int
func soldierdb_bind_int(h C.uint64_t, index C.int, value C.int64_t, errOut **C.char) C.int {
	return bind(h, index, errOut, int64(value))
}

// soldierdb_bind_real sets a parameter to a REAL.
//
//export soldierdb_bind_real
func soldierdb_bind_real(h C.uint64_t, index C.int, value C.double, errOut **C.char) C.int {
	return bind(h, index, errOut, float64(value))
}

// soldierdb_bind_bool sets a parameter to a BOOLEAN.
//
//export soldierdb_bind_bool
func soldierdb_bind_bool(h C.uint64_t, index C.int, value C.int, errOut **C.char) C.int {
	return bind(h, index, errOut, value != 0)
}

// soldierdb_bind_text sets a parameter to a copy of a TEXT of length bytes, which
// may contain zero bytes. With a negative length the text ends at the first zero
// byte. A NULL pointer sets the parameter to NULL.
//
//export soldierdb_bind_text
func soldierdb_bind_text(h C.uint64_t, index C.int, value *C.char, length C.int64_t, errOut **C.char) C.int {
	switch {
	case value == nil:
		return bind(h, index, errOut, nil)
	case length < 0:
		return bind(h, index, errOut, C.GoString(value))
	default:
		return bind(h, index, errOut, string(unsafe.Slice((*byte)(unsafe.Pointer(value)), int(length))))
	}
}

// soldierdb_bind_vector sets a parameter to a copy of a VECTOR.
//
//export soldierdb_bind_vector
func soldierdb_bind_vector(h C.uint64_t, index C.int, values *C.float, dimension C.int, errOut **C.char) C.int {
	if values == nil || dimension < 1 {
		setError(errOut, "soldierdb_bind_vector: a vector needs at least one component")
		return 0
	}
	value, err := sql.ValueOf(unsafe.Slice((*float32)(unsafe.Pointer(values)), int(dimension)))
	if err != nil {
		setError(errOut, err.Error())
		return 0
	}
	return bind(h, index, errOut, value)
}

// soldierdb_stmt_exec runs a prepared statement with the bound values. It returns
// its result like soldierdb_exec.
//
//export soldierdb_stmt_exec
func soldierdb_stmt_exec(h C.uint64_t, out *C.uint64_t, errOut **C.char) C.int {
	if out == nil {
		setError(errOut, "soldierdb_stmt_exec: result out-parameter is NULL")
		return 0
	}
	st := lookupStatement(h)
	if st == nil {
		setError(errOut, "soldierdb_stmt_exec: invalid statement handle")
		return 0
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	var res *sql.Result
	err := guard(func() (err error) {
		res, err = st.stmt.Exec(st.args...)
		return err
	})
	if err != nil {
		setError(errOut, err.Error())
		return 0
	}
	*out = registerResult(res)
	return 1
}

// soldierdb_stmt_free releases a statement handle.
//
//export soldierdb_stmt_free
func soldierdb_stmt_free(h C.uint64_t) {
	mu.Lock()
	defer mu.Unlock()
	delete(statements, uint64(h))
}

// soldierdb_result_free releases a result handle.
//
//export soldierdb_result_free
func soldierdb_result_free(h C.uint64_t) {
	mu.Lock()
	defer mu.Unlock()
	delete(results, uint64(h))
}

// soldierdb_result_column_count returns the number of columns, or 0.
//
//export soldierdb_result_column_count
func soldierdb_result_column_count(h C.uint64_t) C.int {
	res := lookupResult(h)
	if res == nil {
		return 0
	}
	return C.int(len(res.Columns))
}

// soldierdb_result_column_name returns a malloc'd column name.
//
//export soldierdb_result_column_name
func soldierdb_result_column_name(h C.uint64_t, index C.int) *C.char {
	res := lookupResult(h)
	if res == nil || index < 0 || int(index) >= len(res.Columns) {
		return nil
	}
	return cString(res.Columns[index])
}

// soldierdb_result_row_count returns the number of rows.
//
//export soldierdb_result_row_count
func soldierdb_result_row_count(h C.uint64_t) C.int {
	res := lookupResult(h)
	if res == nil {
		return 0
	}
	return C.int(len(res.Rows))
}

// soldierdb_result_rows_affected returns the number of modified rows.
//
//export soldierdb_result_rows_affected
func soldierdb_result_rows_affected(h C.uint64_t) C.int {
	res := lookupResult(h)
	if res == nil {
		return 0
	}
	return C.int(res.RowsAffected)
}

// soldierdb_result_message returns a malloc'd status message.
//
//export soldierdb_result_message
func soldierdb_result_message(h C.uint64_t) *C.char {
	res := lookupResult(h)
	if res == nil {
		return nil
	}
	return cString(res.Message)
}

// soldierdb_value_type returns 0 for NULL, 1 INTEGER, 2 REAL, 3 TEXT, 4 BOOLEAN,
// 5 VECTOR,
// or -1 for an invalid handle or position.
//
//export soldierdb_value_type
func soldierdb_value_type(h C.uint64_t, row C.int, col C.int) C.int {
	v, ok := valueAt(h, row, col)
	if !ok {
		return -1
	}
	if v.Null {
		return 0
	}
	switch v.Type {
	case sql.IntegerType:
		return 1
	case sql.RealType:
		return 2
	case sql.TextType:
		return 3
	case sql.BooleanType:
		return 4
	case sql.VectorType:
		return 5
	default:
		return -1
	}
}

// soldierdb_value_string returns a malloc'd display string for a value.
//
//export soldierdb_value_string
func soldierdb_value_string(h C.uint64_t, row C.int, col C.int) *C.char {
	v, ok := valueAt(h, row, col)
	if !ok {
		return nil
	}
	return cString(v.String())
}

// soldierdb_value_int returns an INTEGER value, or 0 for NULL/other types.
//
//export soldierdb_value_int
func soldierdb_value_int(h C.uint64_t, row C.int, col C.int) C.int64_t {
	v, ok := valueAt(h, row, col)
	if !ok || v.Null || v.Type != sql.IntegerType {
		return 0
	}
	return C.int64_t(v.Int)
}

// soldierdb_value_real returns a REAL value, or 0 for NULL/other types.
//
//export soldierdb_value_real
func soldierdb_value_real(h C.uint64_t, row C.int, col C.int) C.double {
	v, ok := valueAt(h, row, col)
	if !ok || v.Null || v.Type != sql.RealType {
		return 0
	}
	return C.double(v.Real)
}

// soldierdb_value_bool returns a BOOLEAN value, or 0 for NULL/other types.
//
//export soldierdb_value_bool
func soldierdb_value_bool(h C.uint64_t, row C.int, col C.int) C.int {
	v, ok := valueAt(h, row, col)
	if !ok || v.Null || v.Type != sql.BooleanType {
		return 0
	}
	if v.Bool {
		return 1
	}
	return 0
}

// soldierdb_value_text returns a malloc'd TEXT value, or an empty string for
// NULL/other types. See soldierdb_value_text_length for text with zero bytes.
//
//export soldierdb_value_text
func soldierdb_value_text(h C.uint64_t, row C.int, col C.int) *C.char {
	v, ok := valueAt(h, row, col)
	if !ok || v.Null || v.Type != sql.TextType {
		return cString("")
	}
	return cString(v.Str)
}

// soldierdb_value_text_length returns the length of a TEXT value in bytes, or 0 for
// NULL/other types. The text may contain zero bytes, which strlen stops at.
//
//export soldierdb_value_text_length
func soldierdb_value_text_length(h C.uint64_t, row C.int, col C.int) C.int64_t {
	v, ok := valueAt(h, row, col)
	if !ok || v.Null || v.Type != sql.TextType {
		return 0
	}
	return C.int64_t(len(v.Str))
}

// soldierdb_value_vector_copy copies up to capacity components of a vector to out
// and returns how many the vector has, or -1 for other types.
//
//export soldierdb_value_vector_copy
func soldierdb_value_vector_copy(h C.uint64_t, row C.int, col C.int, out *C.float, capacity C.int) C.int {
	v, ok := valueAt(h, row, col)
	if !ok || v.Null || v.Type != sql.VectorType {
		return -1
	}
	if out != nil && capacity > 0 {
		copy(unsafe.Slice((*float32)(unsafe.Pointer(out)), int(capacity)), v.Vector)
	}
	return C.int(len(v.Vector))
}

// soldierdb_value_vector_dimension returns the number of components, or -1 for
// an invalid handle, position, or non-vector value.
//
//export soldierdb_value_vector_dimension
func soldierdb_value_vector_dimension(h C.uint64_t, row C.int, col C.int) C.int {
	v, ok := valueAt(h, row, col)
	if !ok || v.Null || v.Type != sql.VectorType {
		return -1
	}
	return C.int(len(v.Vector))
}

// soldierdb_value_vector_element returns a vector component, or 0 for an invalid
// handle, position, or component.
//
//export soldierdb_value_vector_element
func soldierdb_value_vector_element(h C.uint64_t, row C.int, col C.int, index C.int) C.float {
	v, ok := valueAt(h, row, col)
	if !ok || v.Null || v.Type != sql.VectorType || index < 0 || int(index) >= len(v.Vector) {
		return 0
	}
	return C.float(v.Vector[index])
}

// soldierdb_free_string releases a string returned by this API.
//
//export soldierdb_free_string
func soldierdb_free_string(s *C.char) {
	if s != nil {
		C.free(unsafe.Pointer(s))
	}
}

func valueAt(h C.uint64_t, row, col C.int) (sql.Value, bool) {
	res := lookupResult(h)
	if res == nil || row < 0 || int(row) >= len(res.Rows) {
		return sql.Value{}, false
	}
	values := res.Rows[row]
	if col < 0 || int(col) >= len(values) {
		return sql.Value{}, false
	}
	return values[col], true
}
