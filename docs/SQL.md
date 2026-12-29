# SQL reference

## Types

| Type | Also written | |
| --- | --- | --- |
| `INTEGER` | `INT`, `BIGINT`, `SMALLINT`, `INT8`, ... | 64 bits. Overflow is an error, not a wrong number. |
| `REAL` | `DOUBLE PRECISION`, `FLOAT` | 64-bit floating point. NaN equals itself and sorts last. |
| `TEXT` | `VARCHAR(n)`, `CHAR(n)`, `STRING` | UTF-8. The length is not enforced. |
| `BOOLEAN` | `BOOL` | |
| `VECTOR(n)` | | `n` numbers of 32 bits, see [VECTOR.md](VECTOR.md) |

A row can have up to 64 MiB. `CAST(x AS type)` and `x::type` convert.

## Tables and indexes

```sql
CREATE TABLE [IF NOT EXISTS] t (
  id INTEGER PRIMARY KEY,
  email TEXT UNIQUE NOT NULL,
  score REAL DEFAULT 0
);
ALTER TABLE t ADD [COLUMN] city TEXT DEFAULT 'Cairo';
DROP TABLE [IF EXISTS] t;

CREATE [UNIQUE] INDEX [IF NOT EXISTS] i ON t (city, score);
CREATE INDEX v ON docs USING hnsw (embedding cosine) WITH (m = 16, ef_construction = 100);
DROP INDEX [IF EXISTS] i;

SHOW TABLES;  SHOW INDEXES [FROM t];  DESCRIBE t;
```

- The primary key is one `INTEGER` or `TEXT` column. A table without one gets a
  hidden `rowid`.
- `ADD COLUMN` does not touch the rows, whatever their number. A new column cannot
  be `UNIQUE`, and needs a `DEFAULT` to be `NOT NULL` in a table with rows.
- A `UNIQUE` column has an index `<table>_<column>_key`. Several rows may have
  `NULL` in it.

## Data

```sql
INSERT INTO t (id, email) VALUES (1, 'a@example.org'), (2, 'b@example.org');
UPDATE t SET score = score + 1 WHERE id = 1;
DELETE FROM t WHERE score < 0;
```

A statement either happens completely or not at all, also inside a transaction.

## Queries

```sql
SELECT [DISTINCT] c.name, COUNT(*) AS n
FROM customers AS c
LEFT JOIN orders AS o ON o.customer = c.id
WHERE c.city = 'Oslo' AND EXISTS (SELECT 1 FROM payments p WHERE p.customer = c.id)
GROUP BY c.name
HAVING COUNT(*) > 1
ORDER BY n DESC, c.name
LIMIT 10 OFFSET 20;
```

- Joins: `[INNER] JOIN ... ON`, `LEFT [OUTER] JOIN ... ON`, `CROSS JOIN`, and a
  list of tables with commas.
- Subqueries: as a single value, in `IN (SELECT ...)` and in `EXISTS (...)`. They
  can use columns of the outer query.
- Operators: `+ - * / %`, `||`, `= != <> < <= > >=`, `AND OR NOT`, `IS [NOT] NULL`,
  `[NOT] IN`, `[NOT] BETWEEN`, `[NOT] LIKE`.
- Functions: `COUNT SUM AVG MIN MAX`, `UPPER LOWER LENGTH TRIM ABS ROUND COALESCE
  IFNULL NULLIF`, and the vector functions.
- `COUNT`, `SUM`, `AVG`, `MIN` and `MAX` accept `DISTINCT` before a single
  expression. For example, `COUNT(DISTINCT city)` counts each non-null city
  once per group. Other aggregates in the query still see every row unless
  they also specify `DISTINCT`. Use `COUNT(*)` to count all rows.
- `NULL` sorts first.

## Parameters

`?`, or `$1`, `$2` and so on, stand for values that are passed separately. Always
use them for input from outside.

```go
stmt, err := engine.Prepare("SELECT name FROM users WHERE id = ?")
result, err := stmt.Exec(42)
```

## Transactions

`BEGIN [EXCLUSIVE | CONCURRENT]`, `COMMIT`, `ROLLBACK`, and savepoints:
`SAVEPOINT name`, `ROLLBACK TO [SAVEPOINT] name`, `RELEASE [SAVEPOINT] name`.
See [CONCURRENCY.md](CONCURRENCY.md).

- A savepoint belongs to the transaction that made it. Outside a transaction
  the three savepoint statements are errors.
- `ROLLBACK TO name` undoes everything since the newest savepoint with that
  name, ends the savepoints nested in it, and keeps the named savepoint so it
  can be rolled back to again.
- `RELEASE name` ends the newest savepoint with that name and the savepoints
  nested in it, keeping their writes.
- The same name can be used more than once; the newest one is the one found.
- A name is matched without regard to case, as table and column names are.

## Looking inside

```sql
EXPLAIN SELECT * FROM t WHERE email = 'a@example.org';
-- SEARCH t USING INDEX t_email_key (email = 'a@example.org') FILTER ...
```

`EXPLAIN ANALYZE SELECT ...` runs the query and shows what each step of the plan did.
The rows of the query are not returned.

```sql
EXPLAIN ANALYZE SELECT a.id, b.id FROM a JOIN b ON b.a_id = a.id;
-- JOIN ON b.a_id = a.id (3 rows, 0.013 ms, 8 pages)
--   SCAN a (4 rows, 0.003 ms, 1 page)
--   SEARCH b USING INDEX b_a (a_id = a.id) (3 rows in 4 runs, 0.005 ms, 7 pages)
```

- The time and the pages of a step include the steps below it. In the example, the join
  itself took 0.013 - 0.003 - 0.005 = 0.005 ms.
- A step can run more than once: the right side of a join that is looked up for every
  row on the left, or a subquery that is evaluated for every row. The numbers are the
  sum of all its runs.
- A subquery counts in the step that evaluates it. If a join uses its value to look up
  rows, that is the step of the right table, although the plan lists it below the join.
- A step that was not needed is marked `(not run)`.
- Measuring takes time too, so the query is faster without it.

The planner uses fixed rules. For each table it takes the first that applies:

1. the primary key is given
2. all columns of a unique index are given
3. the first columns of an index are given, the more the better
4. there is a range for the primary key
5. there is a range for the first column of an index
6. read the whole table

Tables are joined in the order in which the query names them. If the join condition
gives a key of the right table, its rows are looked up, otherwise they are compared
one by one.

| | |
| --- | --- |
| `VACUUM` | makes the file as small as its contents allow |
| `PRAGMA integrity_check` | verifies all pages, the tree, the free list and the indexes |
| `PRAGMA wal_checkpoint` | moves the write-ahead log into the database file |
| `PRAGMA hnsw_ef_search = n` | search width of vector indexes, for this session |
