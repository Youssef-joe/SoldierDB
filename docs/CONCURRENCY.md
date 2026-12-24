# Transactions and concurrency

A transaction in SoldierDB reads one version of the database: the one that was
current when it started. It keeps seeing that version, plus its own writes, until
it ends.

This costs little here, because the B+tree is copy-on-write. A commit never changes
a page that an older version uses, so an old version is nothing more than an old
root page. What needs care is reuse: a page that a commit has replaced goes back to
the free list only when no open transaction can still reach it.

## The kinds of transactions

| Go | SQL | Waits for | Can fail at COMMIT |
| --- | --- | --- | --- |
| `View` | `SELECT` outside a transaction | nothing | no |
| `Update`, `Begin(true)` | `BEGIN`, `BEGIN EXCLUSIVE` | the other writers | no |
| `BeginConcurrent` | `BEGIN CONCURRENT` | nothing until COMMIT | yes, with `ErrConflict` |

- **Readers** take no lock that a writer holds. A long query does not delay
  commits and a commit does not delay queries.
- **Exclusive** writers run one at a time. That is the default in the shell and in
  the library: simple, and nothing has to be repeated.
- **Concurrent** writers work side by side on their snapshots. At COMMIT the
  database compares what the transaction read and wrote with what others have
  committed since it started. If something overlaps, COMMIT fails, nothing is
  written, and the program runs the transaction again. This is optimistic
  concurrency control: good when conflicts are rare. `soldierdb serve` uses it for a
  plain `BEGIN`, so that one slow client cannot block all others.

`DB.UpdateConcurrent` repeats the transaction by itself.

A statement outside a transaction is a transaction of its own. A statement that
fails inside a transaction is undone completely, and the transaction goes on.

## What can go wrong, and what prevents it

| Anomaly | Example | Exclusive | Concurrent, `Serializable` | Concurrent, `SnapshotIsolation` |
| --- | --- | --- | --- | --- |
| Dirty read | seeing data that is later rolled back | prevented | prevented | prevented |
| Non-repeatable read | the same row changes between two reads | prevented | prevented | prevented |
| Phantom | a new row appears in a range that was read | prevented | prevented | prevented |
| Lost update | two transactions add 1 to the same counter, one is lost | prevented | prevented | prevented |
| Write skew | see below | prevented | prevented | **possible** |

Write skew: two doctors are on call and at least one has to stay. Both start a
transaction, both see two doctors on call, and each signs off. They changed
different rows, so comparing writes finds nothing, yet the rule is now broken.
`Serializable` also compares reads: it remembers the keys and key ranges that a
transaction looked at, and one of the two fails. SQL always uses `Serializable`.
`SnapshotIsolation` exists in the Go API to show the difference; see the test for
write skew in `engine/db`.

## What conflicts in SQL

Conflicts are found by key and key range, so the access path matters. `EXPLAIN`
shows it.

- `UPDATE t SET ... WHERE id = 5` conflicts with writes to that row only.
- `UPDATE t SET ... WHERE name = 'x'` without an index on `name` reads the whole
  table and conflicts with every write to it.
- Tables without a primary key take their rowids from one counter, so two
  concurrent INSERTs into the same table conflict. Give the table a primary key.
- Two transactions that both change rows under the same HNSW index conflict,
  because they change the same graph.

## Commit order and durability

Without a log, a commit writes its pages, syncs, writes the meta page and syncs
again. With `Options.WAL` it appends one record to the log and syncs once, and
transactions that commit at the same moment share that sync (group commit). See
[BENCHMARKS.md](BENCHMARKS.md).

In both modes a transaction becomes visible to others only once it is durable, so
nobody can act on data that a power cut would take back.

## Sessions

`sql.Engine` is safe for use by many goroutines. A `BEGIN` belongs to a session.
The methods of `Engine` share one session; goroutines that use transactions take
their own with `Engine.NewSession`. The C ABI has `soldierdb_session_open`, and
every connection to the server is a session.

## Further reading

- Berenson et al., *A Critique of ANSI SQL Isolation Levels* (1995)
- Kung and Robinson, *On Optimistic Methods for Concurrency Control* (1981)
- *Database Internals*, chapter 5
