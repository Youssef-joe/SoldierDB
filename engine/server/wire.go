package server

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/Youssef-joe/SoldierDB/engine/sql"
)

// Messages of the PostgreSQL protocol, version 3: a type byte, a length that
// includes itself, and the contents. Integers are big-endian, strings end with a
// zero byte. See https://www.postgresql.org/docs/current/protocol.html.

// Object ids of PostgreSQL's data types.
const (
	oidBool        = 16
	oidInt8        = 20
	oidInt2        = 21
	oidInt4        = 23
	oidText        = 25
	oidFloat4      = 700
	oidFloat8      = 701
	oidUnspecified = 0
)

// typeOID returns the type that a client sees. Vectors are sent as text, because
// clients do not know the type.
func typeOID(t sql.DataType) uint32 {
	switch t {
	case sql.IntegerType:
		return oidInt8
	case sql.RealType:
		return oidFloat8
	case sql.BooleanType:
		return oidBool
	default:
		return oidText
	}
}

func typeSize(oid uint32) int16 {
	switch oid {
	case oidInt8, oidFloat8:
		return 8
	case oidBool:
		return 1
	default:
		return -1
	}
}

// writer builds messages. Errors are kept by the bufio.Writer until Flush.
type writer struct {
	*bufio.Writer
	buf []byte
}

func (w *writer) begin(kind byte) { w.buf = append(w.buf[:0], kind, 0, 0, 0, 0) }

func (w *writer) byte(b byte)    { w.buf = append(w.buf, b) }
func (w *writer) int16(n int)    { w.buf = binary.BigEndian.AppendUint16(w.buf, uint16(n)) }
func (w *writer) int32(n uint32) { w.buf = binary.BigEndian.AppendUint32(w.buf, n) }
func (w *writer) string(s string) {
	w.buf = append(append(w.buf, strings.ReplaceAll(s, "\x00", "")...), 0)
}
func (w *writer) bytes(b []byte)  { w.buf = append(w.buf, b...) }
func (w *writer) sized(b []byte)  { w.int32(uint32(len(b))); w.bytes(b) }
func (w *writer) end()            { binary.BigEndian.PutUint32(w.buf[1:], uint32(len(w.buf)-1)); w.Write(w.buf) }
func (w *writer) empty(kind byte) { w.begin(kind); w.end() }
func (w *writer) param(k, v string) {
	w.begin('S')
	w.string(k)
	w.string(v)
	w.end()
}

// reader takes a message apart. After the first mistake all methods return zero
// values and err is set.
type reader struct {
	buf []byte
	err error
}

var errMessage = errors.New("malformed message")

func (r *reader) bytes(n int) []byte {
	if r.err != nil || n < 0 || n > len(r.buf) {
		r.err = errMessage
		return nil
	}
	b := r.buf[:n:n]
	r.buf = r.buf[n:]
	return b
}

func (r *reader) byte() byte {
	if b := r.bytes(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) int16() int {
	if b := r.bytes(2); b != nil {
		return int(binary.BigEndian.Uint16(b))
	}
	return 0
}

func (r *reader) int32() int32 {
	if b := r.bytes(4); b != nil {
		return int32(binary.BigEndian.Uint32(b))
	}
	return 0
}

func (r *reader) string() string {
	for i, b := range r.buf {
		if b == 0 {
			s := string(r.buf[:i])
			r.buf = r.buf[i+1:]
			return s
		}
	}
	r.err = errMessage
	return ""
}

// readBody reads the length of a message and its contents. The buffer grows with
// the data that arrives, so a false length alone cannot use up the memory.
func readBody(r io.Reader, limit int) ([]byte, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	n := int64(int32(binary.BigEndian.Uint32(size[:]))) - 4
	if n < 0 || n > int64(limit) {
		return nil, fmt.Errorf("%w: length %d", errMessage, n+4)
	}
	if n <= 64<<10 {
		body := make([]byte, n)
		_, err := io.ReadFull(r, body)
		return body, err
	}
	body, err := io.ReadAll(io.LimitReader(r, n))
	if err == nil && int64(len(body)) < n {
		err = io.ErrUnexpectedEOF
	}
	return body, err
}

func formatReal(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// encodeText returns the text format of a value that is not NULL.
func encodeText(v sql.Value) []byte {
	switch v.Type {
	case sql.BooleanType:
		if v.Bool {
			return []byte("t")
		}
		return []byte("f")
	case sql.RealType:
		return []byte(formatReal(v.Real))
	case sql.VectorType:
		return []byte(strings.ReplaceAll(v.String(), " ", ""))
	default:
		return []byte(v.String())
	}
}

// encodeBinary returns the binary format of a value that is not NULL, for a
// column that was announced with the type oid.
func encodeBinary(v sql.Value, oid uint32) ([]byte, error) {
	switch oid {
	case oidInt8:
		n, err := sql.Coerce(v, sql.IntegerType)
		return binary.BigEndian.AppendUint64(nil, uint64(n.Int)), err
	case oidFloat8:
		f, err := sql.Coerce(v, sql.RealType)
		return binary.BigEndian.AppendUint64(nil, math.Float64bits(f.Real)), err
	case oidBool:
		b, err := sql.Coerce(v, sql.BooleanType)
		if b.Bool {
			return []byte{1}, err
		}
		return []byte{0}, err
	default:
		return encodeText(v), nil
	}
}

// decodeParam converts a parameter from a client. Text without a known type is
// passed on as such and gets its type from the statement.
func decodeParam(data []byte, format int, oid uint32) (sql.Argument, error) {
	if data == nil {
		return sql.Argument{Value: sql.NullValue()}, nil
	}
	typ := sql.TextType
	switch oid {
	case oidInt2, oidInt4, oidInt8:
		typ = sql.IntegerType
	case oidFloat4, oidFloat8:
		typ = sql.RealType
	case oidBool:
		typ = sql.BooleanType
	}
	if format == 0 || typ == sql.TextType {
		v := sql.TextValue(string(data))
		if typ == sql.TextType {
			return sql.Argument{Value: v, Untyped: true}, nil
		}
		v, err := sql.Coerce(v, typ)
		return sql.Argument{Value: v}, err
	}
	sizes := map[uint32]int{oidInt2: 2, oidInt4: 4, oidInt8: 8, oidFloat4: 4, oidFloat8: 8, oidBool: 1}
	if len(data) != sizes[oid] {
		return sql.Argument{}, fmt.Errorf("binary parameter has %d bytes, expected %d", len(data), sizes[oid])
	}
	var v sql.Value
	switch oid {
	case oidInt2:
		v = sql.IntValue(int64(int16(binary.BigEndian.Uint16(data))))
	case oidInt4:
		v = sql.IntValue(int64(int32(binary.BigEndian.Uint32(data))))
	case oidInt8:
		v = sql.IntValue(int64(binary.BigEndian.Uint64(data)))
	case oidFloat4:
		v = sql.RealValue(float64(math.Float32frombits(binary.BigEndian.Uint32(data))))
	case oidFloat8:
		v = sql.RealValue(math.Float64frombits(binary.BigEndian.Uint64(data)))
	case oidBool:
		v = sql.BoolValue(data[0] != 0)
	}
	return sql.Argument{Value: v}, nil
}
