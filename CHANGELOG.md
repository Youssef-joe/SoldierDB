# Changelog

Versions follow [semantic versioning](https://semver.org). Before 1.0, minor releases
may change the Go API. What to expect of files and of the C ABI is described in
[docs/COMPATIBILITY.md](docs/COMPATIBILITY.md).

## Unreleased

- `~/` at the start of a database path now means the home directory on Windows too (#73).
- `EXPLAIN ANALYZE SELECT ...` runs the query and shows the rows, time and pages of
  every step of the plan (#57).
- `COUNT`, `SUM`, `AVG`, `MIN` and `MAX` accept `DISTINCT`, as in `COUNT(DISTINCT city)`
  (#58).
- `SAVEPOINT`, `ROLLBACK TO` and `RELEASE`, with names matched without regard to
  case (#65).

## 0.2.0

The numbers refer to [issues](https://github.com/Youssef-joe/SoldierDB/issues).

### Before you upgrade

- **The file format changes from 1 to 2.** Files from 0.1 are upgraded when they are
  opened, and 0.1 cannot open them afterwards. Make a copy first if you may want to go
  back. The upgrade needs free disk space for a second copy of the data (#34).
- A statement that fails inside `BEGIN ... COMMIT` is now undone completely. Before,
  the rows it had written up to the error stayed (#3).
- Integer overflow is an error. Before, the result was a wrong number (#4).
- Tables without a primary key continue to work, but two `BEGIN CONCURRENT`
  transactions that insert into the same one conflict.

### Storage

- Every page has a checksum, so that damage is reported and not returned as data
  (#12).
- Values can have up to 64 MiB. Before, about 3 KB (#14).
- Deleting shrinks all levels of the B+tree, and `VACUUM` returns free space to the
  file system (#13, #15).
- Pages that are allocated and freed in the same transaction are reused at once (#41).
- Optional write-ahead log with group commit. It halves the time of a durable commit,
  and with 16 writers commits are about nine times as fast (#16).
- `PRAGMA integrity_check` and `soldierdb -check` verify pages, tree, free list and
  indexes (#17).

### Transactions

- Readers work on a snapshot. They do not wait for a writer, nor a writer for them
  (#23, #24).
- `BEGIN CONCURRENT` lets writers work side by side. Conflicts are found at COMMIT,
  for serializable isolation (#25).
- Reads scale with the number of processors: with 16 readers, a lookup takes less than
  a quarter of the time it did (#40).
- `sql.Engine` can be used by many goroutines, and `NewSession` gives each its own
  transaction (#7).

### SQL

- `CREATE INDEX`, `CREATE UNIQUE INDEX`, `DROP INDEX`, `SHOW INDEXES`. `UNIQUE` columns
  are checked through an index (#18).
- Conditions on the primary key and on indexed columns read only the rows they need
  (#19). `EXPLAIN` shows how (#20).
- `JOIN`, `LEFT JOIN`, `CROSS JOIN`, and subqueries, also correlated ones (#21).
- `ALTER TABLE ... ADD COLUMN` (#22).
- Parameters `?` and `$1`, and prepared statements (#31).
- `CAST(x AS type)` and `x::type`.

### Vector search

- HNSW index: `CREATE INDEX ... USING hnsw (column cosine)` (#26).
- Searches with a `WHERE` clause use the vector index, an index on the filter column or
  a scan, and return as many rows as were asked for if they exist (#27).
- `cmd/vecbench` measures recall and latency (#28).

### Server

- `soldierdb serve` speaks the PostgreSQL protocol: `psql` and common drivers work
  (#29).
- SCRAM-SHA-256 passwords, TLS, limits and timeouts, orderly shutdown (#30).

### C, C++ and Rust

- Prepared statements, sessions, text with zero bytes, `soldierdb_version` and
  `soldierdb_abi_version`. Existing functions are unchanged.

### Project

- Property tests, six fuzz targets, and crash tests for the log, `VACUUM` and the
  upgrade (#9).
- Benchmarks, and how to compare them (#33).
- Releases are built by a workflow and include the C library (#35).

## 0.1.0

The [first release](https://github.com/Youssef-joe/SoldierDB/releases/tag/v0.1.0).
