package sql

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Youssef-joe/SoldierDB/engine/db"
)

// An index is a second set of keys, sorted by the indexed columns instead of the
// primary key. All tables and indexes share one ordered key space, so an index
// is kept apart by its prefix and not in a tree of its own. That way index
// entries commit, roll back and recover together with the rows.
//
//	!idx/<table>/<index id><column 1><column 2>...[primary key] -> primary key
//
// The columns are encoded so that comparing the bytes gives the same order as
// comparing the values. A unique index leaves the primary key out of its keys,
// so two rows with the same values collide. The exception is a row with a NULL
// in an indexed column: NULLs are never equal, so its key does get one.

var (
	// ErrIndexExists is returned when CREATE INDEX finds an existing index.
	ErrIndexExists = errors.New("sql: index already exists")
	// ErrIndexNotFound is returned when an index does not exist.
	ErrIndexNotFound = errors.New("sql: index not found")
)

const (
	methodBTree = "btree"
	methodHNSW  = "hnsw"

	maxIndexColumns = 8
)

// Index describes an index of a table.
type Index struct {
	ID      uint32
	Name    string
	Columns []int
	Unique  bool
	// Auto marks the index behind a UNIQUE column. It cannot be dropped.
	Auto  bool   `json:",omitempty"`
	Using string // methodBTree or methodHNSW

	// For HNSW.
	Metric         string `json:",omitempty"`
	M              int    `json:",omitempty"`
	EfConstruction int    `json:",omitempty"`
}

var (
	indexPrefix     = []byte("!idx/")
	indexNamePrefix = []byte("!index/")
)

// indexNameKey maps the name of an index to its table.
func indexNameKey(name string) []byte {
	return append(bytes.Clone(indexNamePrefix), hex.EncodeToString([]byte(strings.ToLower(name)))...)
}

func indexKeyPrefix(table string, id uint32) []byte {
	key := append(bytes.Clone(indexPrefix), hex.EncodeToString([]byte(strings.ToLower(table)))...)
	key = append(key, '/')
	return binary.BigEndian.AppendUint32(key, id)
}

const (
	keyNull    = 0x00
	keyPresent = 0x01

	// Inside encoded text a zero byte is written as 00 FF. The end is 00 01,
	// which sorts before any continuation, so "ab" comes before "abc".
	textEscape    = 0xFF
	textEnd       = 0x01
	textTruncated = 0x02

	// Keys have a size limit, so long text is cut after textCut bytes and
	// completed with a hash. Equal texts still have equal keys. The order of
	// two texts that share the first part is lost, so range scans treat the cut
	// as the finest resolution, and the WHERE clause is checked again anyway.
	textCut     = 168
	textMaxFull = textCut + sha256.Size

	// A longer primary key is replaced with its hash at the end of a key. The
	// entry's value holds the real one.
	maxKeyPK = 64
)

func escapeText(s string) []byte {
	buf := make([]byte, 0, len(s)+2)
	for i := 0; i < len(s); i++ {
		buf = append(buf, s[i])
		if s[i] == 0 {
			buf = append(buf, textEscape)
		}
	}
	return buf
}

// cutText returns the leading part of escaped text that long keys keep.
func cutText(escaped []byte) []byte {
	cut := escaped[:textCut]
	if cut[textCut-1] == 0 {
		cut = cut[:textCut-1] // do not split an escaped zero byte
	}
	return cut
}

// appendKey appends the encoding of one column value.
func appendKey(key []byte, v Value) ([]byte, error) {
	if v.Null {
		return append(key, keyNull), nil
	}
	key = append(key, keyPresent)
	switch v.Type {
	case IntegerType:
		// Flip the sign bit so negative numbers sort before positive ones.
		return binary.BigEndian.AppendUint64(key, uint64(v.Int)^(1<<63)), nil
	case RealType:
		return binary.BigEndian.AppendUint64(key, realBits(v.Real)), nil
	case BooleanType:
		if v.Bool {
			return append(key, 1), nil
		}
		return append(key, 0), nil
	case TextType:
		escaped := escapeText(v.Str)
		if len(escaped) <= textMaxFull {
			return append(append(key, escaped...), 0, textEnd), nil
		}
		sum := sha256.Sum256([]byte(v.Str))
		key = append(append(key, cutText(escaped)...), 0, textTruncated)
		return append(key, sum[:]...), nil
	default:
		return nil, fmt.Errorf("sql: cannot index a value of type %s", v.Type)
	}
}

// realBits maps floats to integers with the same order. In IEEE 754 positive
// numbers are already ordered like their bits; negative ones are the other way
// round. NaN counts as the largest value, as in CompareValues.
func realBits(f float64) uint64 {
	switch {
	case f == 0:
		f = 0 // -0 equals 0
		return 1 << 63
	case math.IsNaN(f):
		return math.MaxUint64
	}
	bits := math.Float64bits(f)
	if bits>>63 != 0 {
		return ^bits
	}
	return bits | 1<<63
}

// rangeKey returns the encoding of v for use as the end of a range. exact is
// false when keys of other values may start with the same bytes.
func rangeKey(key []byte, v Value) (encoded []byte, exact bool, err error) {
	if v.Type == TextType && !v.Null {
		if escaped := escapeText(v.Str); len(escaped) >= textCut {
			return append(append(key, keyPresent), cutText(escaped)...), false, nil
		}
	}
	encoded, err = appendKey(key, v)
	return encoded, true, err
}

func shortPK(pk []byte) []byte {
	if len(pk) <= maxKeyPK {
		return pk
	}
	sum := sha256.Sum256(pk)
	return sum[:]
}

// entryKey returns the key of a row in a B+tree index. unique is false when the
// key contains the primary key and so cannot collide.
func (idx *Index) entryKey(table *Table, row []Value, pk []byte) (key []byte, unique bool, err error) {
	key = indexKeyPrefix(table.Name, idx.ID)
	unique = idx.Unique
	for _, col := range idx.Columns {
		if row[col].Null {
			unique = false
		}
		if key, err = appendKey(key, row[col]); err != nil {
			return nil, false, err
		}
	}
	if !unique {
		key = append(key, shortPK(pk)...)
	}
	return key, unique, nil
}

// tableWriter changes the rows of a table and keeps its indexes in step.
type tableWriter struct {
	tx     *db.Tx
	table  *Table
	prefix []byte
	graphs map[uint32]*graph
}

func newTableWriter(tx *db.Tx, table *Table) *tableWriter {
	return &tableWriter{tx: tx, table: table, prefix: tableRowPrefix(table.Name), graphs: make(map[uint32]*graph)}
}

func (w *tableWriter) rowKey(pk []byte) []byte { return slices.Concat(w.prefix, pk) }

func (w *tableWriter) graph(idx *Index) (*graph, error) {
	if g, ok := w.graphs[idx.ID]; ok {
		return g, nil
	}
	g, err := openGraph(w.tx, w.table, idx)
	if err == nil {
		w.graphs[idx.ID] = g
	}
	return g, err
}

// finish writes what the indexes have buffered. It must be called after the last
// change.
func (w *tableWriter) finish() error {
	for _, g := range w.graphs {
		if err := g.flush(); err != nil {
			return err
		}
	}
	return nil
}

func (w *tableWriter) insert(row []Value) error { return w.replace(nil, row) }

// replace stores newRow in place of oldRow. Either may be nil, for an insert or
// a delete.
func (w *tableWriter) replace(oldRow, newRow []Value) error {
	var oldPK, newPK []byte
	var err error
	if oldRow != nil {
		if oldPK, err = encodePK(oldRow[w.table.PK]); err != nil {
			return err
		}
	}
	if newRow != nil {
		if newPK, err = encodePK(newRow[w.table.PK]); err != nil {
			return err
		}
	}
	moved := oldRow == nil || newRow == nil || !bytes.Equal(oldPK, newPK)
	if newRow != nil && moved {
		if _, err := w.tx.Get(w.rowKey(newPK)); err == nil {
			return fmt.Errorf("%w: duplicate primary key in %s", ErrConstraint, w.table.Name)
		} else if !errors.Is(err, db.ErrNotFound) {
			return err
		}
	}
	if newRow != nil {
		if err := w.checkUnindexed(oldPK, newRow); err != nil {
			return err
		}
	}
	for i := range w.table.Indexes {
		if err := w.replaceEntry(&w.table.Indexes[i], oldRow, newRow, oldPK, newPK, moved); err != nil {
			return err
		}
	}
	if oldRow != nil && moved {
		w.tx.Delete(w.rowKey(oldPK))
	}
	if newRow == nil {
		return nil
	}
	value, err := encodeRow(newRow)
	if err != nil {
		return err
	}
	return w.tx.Set(w.rowKey(newPK), value)
}

// checkUnindexed checks UNIQUE columns that have no index by reading all rows,
// see Engine.upgrade. except is the primary key of the row being replaced.
func (w *tableWriter) checkUnindexed(except []byte, row []Value) error {
	missing := w.table.missingUnique()
	if len(missing) == 0 {
		return nil
	}
	return scanRows(w.tx, w.table, func(other []Value) error {
		pk, err := encodePK(other[w.table.PK])
		if err != nil || (except != nil && bytes.Equal(pk, except)) {
			return err
		}
		for _, col := range missing {
			if row[col].Null || other[col].Null {
				continue
			}
			if cmp, err := CompareValues(row[col], other[col]); err != nil {
				return err
			} else if cmp == 0 {
				return fmt.Errorf("%w: UNIQUE constraint failed on %s.%s", ErrConstraint, w.table.Name, w.table.Columns[col].Name)
			}
		}
		return nil
	})
}

func (w *tableWriter) replaceEntry(idx *Index, oldRow, newRow []Value, oldPK, newPK []byte, moved bool) error {
	if idx.Using == methodHNSW {
		col := idx.Columns[0]
		if !moved && slices.Equal(oldRow[col].Vector, newRow[col].Vector) && oldRow[col].Null == newRow[col].Null {
			return nil
		}
		g, err := w.graph(idx)
		if err != nil {
			return err
		}
		if oldRow != nil {
			if err := g.remove(oldPK, oldRow[col]); err != nil {
				return err
			}
		}
		if newRow != nil {
			return g.insert(newPK, newRow[col])
		}
		return nil
	}

	var oldKey, newKey []byte
	var unique bool
	var err error
	if oldRow != nil {
		if oldKey, _, err = idx.entryKey(w.table, oldRow, oldPK); err != nil {
			return err
		}
	}
	if newRow != nil {
		if newKey, unique, err = idx.entryKey(w.table, newRow, newPK); err != nil {
			return err
		}
	}
	if !moved && bytes.Equal(oldKey, newKey) {
		return nil
	}
	if oldKey != nil {
		w.tx.Delete(oldKey)
	}
	if newKey == nil {
		return nil
	}
	if unique {
		if _, err := w.tx.Get(newKey); err == nil {
			return fmt.Errorf("%w: UNIQUE constraint failed on %s", ErrConstraint, idx.describe(w.table))
		} else if !errors.Is(err, db.ErrNotFound) {
			return err
		}
	}
	if err := w.tx.Set(newKey, newPK); err != nil {
		return fmt.Errorf("sql: index %s: %w", idx.Name, err)
	}
	return nil
}

// describe returns table.column, or table(column, column).
func (idx *Index) describe(table *Table) string {
	names := idx.columnNames(table)
	if len(names) == 1 {
		return table.Name + "." + names[0]
	}
	return table.Name + "(" + strings.Join(names, ", ") + ")"
}

func (idx *Index) columnNames(table *Table) []string {
	names := make([]string, len(idx.Columns))
	for i, col := range idx.Columns {
		names[i] = table.Columns[col].Name
	}
	return names
}

// addIndex gives idx an id, stores its name and fills it from the rows. The
// caller saves the table.
func addIndex(tx *db.Tx, table *Table, idx Index) error {
	if err := checkIndexName(tx, idx.Name); err != nil {
		return err
	}
	table.NextIndexID++
	idx.ID = table.NextIndexID

	// A writer for a table with nothing but the new index.
	only := *table
	only.Indexes = []Index{idx}
	w := newTableWriter(tx, &only)
	err := scanRows(tx, table, func(row []Value) error {
		pk, err := encodePK(row[table.PK])
		if err != nil {
			return err
		}
		return w.replaceEntry(&only.Indexes[0], nil, row, nil, pk, true)
	})
	if err != nil {
		return err
	}
	if err := w.finish(); err != nil {
		return err
	}
	table.Indexes = append(table.Indexes, idx)
	return tx.Set(indexNameKey(idx.Name), []byte(table.Name))
}

func checkIndexName(tx *db.Tx, name string) error {
	switch _, err := tx.Get(indexNameKey(name)); {
	case err == nil:
		return fmt.Errorf("%w: %s", ErrIndexExists, name)
	case errors.Is(err, db.ErrNotFound):
		return nil
	default:
		return err
	}
}

// deletePrefix removes all keys that start with prefix.
func deletePrefix(tx *db.Tx, prefix []byte) error {
	var keys [][]byte
	if err := tx.Scan(prefix, prefixEnd(prefix), func(key, _ []byte) bool {
		keys = append(keys, bytes.Clone(key))
		return true
	}); err != nil {
		return err
	}
	for _, key := range keys {
		tx.Delete(key)
	}
	return nil
}

func dropIndexData(tx *db.Tx, table *Table, idx *Index) error {
	tx.Delete(indexNameKey(idx.Name))
	return deletePrefix(tx, indexKeyPrefix(table.Name, idx.ID))
}

// missingUnique returns the UNIQUE columns that have no index yet. That is the
// case for tables written before indexes existed.
func (t *Table) missingUnique() []int {
	var missing []int
	for i, col := range t.Columns {
		if !col.Unique || i == t.PK {
			continue
		}
		if !slices.ContainsFunc(t.Indexes, func(idx Index) bool { return idx.Auto && idx.Columns[0] == i }) {
			missing = append(missing, i)
		}
	}
	return missing
}

// addUniqueIndexes creates the indexes behind the UNIQUE columns of a table.
func addUniqueIndexes(tx *db.Tx, table *Table) error {
	for _, col := range table.missingUnique() {
		base := strings.ToLower(table.Name + "_" + table.Columns[col].Name + "_key")
		name := base
		for n := 2; ; n++ {
			err := checkIndexName(tx, name)
			if err == nil {
				break
			}
			if !errors.Is(err, ErrIndexExists) {
				return err
			}
			name = fmt.Sprintf("%s%d", base, n)
		}
		idx := Index{Name: name, Columns: []int{col}, Unique: true, Auto: true, Using: methodBTree}
		if err := addIndex(tx, table, idx); err != nil {
			return err
		}
	}
	return nil
}

func execCreateIndex(tx *db.Tx, stmt *CreateIndex) (*Result, error) {
	table, err := LoadTable(tx, stmt.Table)
	if err != nil {
		return nil, err
	}
	if err := checkIndexName(tx, stmt.Name); err != nil {
		if stmt.IfNotExists && errors.Is(err, ErrIndexExists) {
			return &Result{Message: fmt.Sprintf("index %s already exists", stmt.Name)}, nil
		}
		return nil, err
	}
	idx := Index{Name: stmt.Name, Unique: stmt.Unique, Using: stmt.Using, Metric: stmt.Metric}
	if len(stmt.Columns) > maxIndexColumns {
		return nil, fmt.Errorf("sql: an index can have at most %d columns", maxIndexColumns)
	}
	for _, name := range stmt.Columns {
		col, ok := table.ColumnIndex(name)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrColumnNotFound, name)
		}
		if slices.Contains(idx.Columns, col) {
			return nil, fmt.Errorf("sql: column %q appears twice in the index", name)
		}
		vector := table.Columns[col].Type == VectorType
		if vector && idx.Using != methodHNSW {
			return nil, fmt.Errorf("sql: a VECTOR column needs an index with USING hnsw")
		}
		if !vector && idx.Using == methodHNSW {
			return nil, fmt.Errorf("sql: USING hnsw needs a VECTOR column")
		}
		idx.Columns = append(idx.Columns, col)
	}
	if idx.Using == methodHNSW {
		if err := idx.setHNSWOptions(stmt.Options); err != nil {
			return nil, err
		}
	}
	if err := addIndex(tx, table, idx); err != nil {
		return nil, err
	}
	if err := SaveTable(tx, table); err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("index %s created", stmt.Name)}, nil
}

func execDropIndex(tx *db.Tx, stmt *DropIndex) (*Result, error) {
	name, err := tx.Get(indexNameKey(stmt.Name))
	if errors.Is(err, db.ErrNotFound) {
		if stmt.IfExists {
			return &Result{Message: fmt.Sprintf("index %s does not exist", stmt.Name)}, nil
		}
		return nil, fmt.Errorf("%w: %s", ErrIndexNotFound, stmt.Name)
	}
	if err != nil {
		return nil, err
	}
	table, err := LoadTable(tx, string(name))
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(table.Indexes, func(idx Index) bool { return strings.EqualFold(idx.Name, stmt.Name) })
	if i < 0 {
		return nil, fmt.Errorf("%w: %s", ErrIndexNotFound, stmt.Name)
	}
	if table.Indexes[i].Auto {
		return nil, fmt.Errorf("sql: index %s enforces the UNIQUE column %s and cannot be dropped", stmt.Name, table.Indexes[i].describe(table))
	}
	if err := dropIndexData(tx, table, &table.Indexes[i]); err != nil {
		return nil, err
	}
	table.Indexes = slices.Delete(table.Indexes, i, i+1)
	if err := SaveTable(tx, table); err != nil {
		return nil, err
	}
	return &Result{Message: fmt.Sprintf("index %s dropped", stmt.Name)}, nil
}

func execShowIndexes(tx *db.Tx, stmt *ShowIndexes) (*Result, error) {
	tables, err := ListTables(tx)
	if err != nil {
		return nil, err
	}
	if stmt.Table != "" {
		table, err := LoadTable(tx, stmt.Table)
		if err != nil {
			return nil, err
		}
		tables = []*Table{table}
	}
	result := &Result{
		Columns: []string{"index", "table", "columns", "unique", "method"},
		Types:   []DataType{TextType, TextType, TextType, BooleanType, TextType},
	}
	for _, table := range tables {
		for _, idx := range table.Indexes {
			method := idx.Using
			if idx.Using == methodHNSW {
				method = fmt.Sprintf("hnsw (%s, m=%d, ef_construction=%d)", idx.Metric, idx.M, idx.EfConstruction)
			}
			result.Rows = append(result.Rows, []Value{
				TextValue(idx.Name),
				TextValue(table.Name),
				TextValue(strings.Join(idx.columnNames(table), ", ")),
				BoolValue(idx.Unique),
				TextValue(method),
			})
		}
	}
	return result, nil
}

// checkTables compares every index with its table and returns the differences.
// The structure of the file itself is checked by db.Check.
func checkTables(tx *db.Tx) ([]string, error) {
	tables, err := ListTables(tx)
	if err != nil {
		return nil, err
	}
	var problems []string
	reportf := func(format string, args ...any) {
		if len(problems) < 100 {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
	}
	for _, table := range tables {
		want := make([]int, len(table.Indexes)) // entries each index should have
		prefix := tableRowPrefix(table.Name)
		err := tx.Scan(prefix, prefixEnd(prefix), func(key, value []byte) bool {
			row, err := decodeRow(value, table)
			if err != nil {
				reportf("table %s: %v", table.Name, err)
				return true
			}
			pk, err := encodePK(row[table.PK])
			if err != nil || !bytes.Equal(key[len(prefix):], pk) {
				reportf("table %s: row %s is stored under the wrong key", table.Name, row[table.PK])
				return true
			}
			for i := range table.Indexes {
				idx := &table.Indexes[i]
				if idx.Using == methodHNSW {
					if !row[idx.Columns[0]].Null {
						want[i]++
					}
					if err := checkGraphRow(tx, table, idx, pk, row[idx.Columns[0]]); err != nil {
						reportf("index %s: row %s: %v", idx.Name, row[table.PK], err)
					}
					continue
				}
				want[i]++
				entry, _, err := idx.entryKey(table, row, pk)
				if err == nil {
					var stored []byte
					if stored, err = tx.Get(entry); err == nil && !bytes.Equal(stored, pk) {
						err = errors.New("the entry points to another row")
					}
				}
				if err != nil {
					reportf("index %s: row %s: %v", idx.Name, row[table.PK], err)
				}
			}
			return true
		})
		if err != nil {
			return nil, err
		}
		for i := range table.Indexes {
			idx := &table.Indexes[i]
			got, err := countEntries(tx, table, idx)
			if err != nil {
				return nil, err
			}
			if got != want[i] {
				reportf("index %s has %d entries, %d expected", idx.Name, got, want[i])
			}
			if idx.Using == methodHNSW {
				if err := checkGraph(tx, table, idx); err != nil {
					reportf("%v", err)
				}
			}
		}
	}
	return problems, nil
}

func countEntries(tx *db.Tx, table *Table, idx *Index) (int, error) {
	if idx.Using == methodHNSW {
		g, err := openGraph(tx, table, idx)
		if err != nil {
			return 0, err
		}
		return int(g.meta.live), nil
	}
	n := 0
	prefix := indexKeyPrefix(table.Name, idx.ID)
	err := tx.Scan(prefix, prefixEnd(prefix), func(_, _ []byte) bool { n++; return true })
	return n, err
}
