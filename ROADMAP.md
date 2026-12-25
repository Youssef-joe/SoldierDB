# SoldierDB Roadmap

Where the project stands and what comes next. What each release brought is in the
[changelog](CHANGELOG.md).

> **Educational project.** SoldierDB exists to learn how a database works by
> building every layer by hand. It is not meant for production data. Each
> issue states its goal, the code involved, tasks, what you'll learn, and
> background reading. Correctness and readable code come before speed and
> feature count.

## How to use this roadmap

- Every open item links to a GitHub issue. Issues carry a `phase-N` label
  matching the sections below, plus an area label (`storage`, `sql`,
  `concurrency`, `vector`, `networking`, `testing`, `ci`).
- The phases are areas now, not an order: each can be worked on by itself. Bugs
  come first in all of them.
- Looking for a starting point? Filter by
  [`good first issue`](https://github.com/Youssef-joe/SoldierDB/labels/good%20first%20issue).
- Items marked `research` should start with a short design note in `docs/`
  before any code.

## Where we are

Version 0.2 finished the first roadmap, except for access from several processes,
which is now in phase 4. Before it, 0.1 had finished the milestones M0 to M9 of the
[engine plan](docs/ENGINE_PLAN.md#milestones).

Known limits today:

- One process per file. Others can connect through `soldierdb serve`.
- Pages that have been read stay in memory, and results are built in memory.
- The planner follows fixed rules and has no statistics.
- SQL has no views, `WITH`, `UNION`, `CASE`, window functions, or subqueries in `FROM`.
- Accounts of the server have no permissions.

## Phase 1: Correctness

- [ ] Run a multi-statement query as one transaction in server mode (#49)

Done: Statement-level rollback (#3), checked integers (#4), decode errors (#6),
goroutine-safe engine (#7), byte-based splits (#2), torn files (#5), file lock (#1),
property and fuzz tests (#9), crash injection (#10), directory sync (#11).

## Phase 2: Storage

- [ ] Limit the size of the page cache (#50)
- [ ] Online backup: copy a database while it is in use (#51)
- [ ] Read replica that follows the write-ahead log (#52) `research`

Done: Page checksums (#12), rebalancing (#13), overflow pages (#14), `VACUUM` (#15),
write-ahead log (#16), integrity check (#17), reuse of pages within a transaction (#41).

## Phase 3: SQL and query planning

- [ ] Use indexes for IN lists and LIKE prefixes (#53) `good first issue`
- [ ] Read rows in index order instead of sorting (#54)
- [ ] Hash join for equality conditions without an index (#55)
- [ ] ANALYZE: statistics and a cost model for the planner (#56) `research`
- [ ] EXPLAIN ANALYZE: rows and time per operator (#57) `good first issue`
- [x] COUNT(DISTINCT x) and other DISTINCT aggregates (#58) `good first issue`
- [ ] INSERT ... SELECT, ON CONFLICT and RETURNING (#59)
- [ ] ALTER TABLE: DROP COLUMN, RENAME COLUMN, RENAME TO (#60)
- [ ] Primary keys with several columns (#61)
- [ ] CHECK and FOREIGN KEY constraints (#62)
- [ ] DATE and TIMESTAMP types (#63)
- [ ] Return rows as they are found, and sort on disk (#64)

Done: Secondary indexes (#18), seeks and ranges (#19), planner and `EXPLAIN` (#20),
joins and subqueries (#21), `ADD COLUMN` (#22).

## Phase 4: Concurrency

- [ ] SAVEPOINT, ROLLBACK TO and RELEASE in SQL (#65) `good first issue`
- [ ] Concurrent INSERTs into a table without a primary key conflict (#66)
- [ ] Use one database from several processes (#67) `research`

Done: Snapshot readers (#23), read-only statements without the write lock (#24),
concurrent writers with conflict detection (#25), reads that scale (#40).

## Phase 5: Vector search

- [ ] Quantized vectors for the HNSW index (#68) `research`
- [ ] Deletes in an HNSW index without a full rebuild (#69)

Done: HNSW index (#26), filtered search (#27), recall and latency benchmarks (#28).

## Phase 6: Server

- [ ] Enough of pg_catalog for \d in psql (#70)
- [ ] COPY: fast import and export of CSV (#71)
- [ ] Read-only accounts for the server (#72)

Done: PostgreSQL protocol (#29), passwords, TLS and limits (#30), prepared statements
(#31).

## Phase 7: Tooling

- [ ] Run the tests on Windows (#73) `good first issue`

Done: Rename (#8), CI (#32), benchmarks (#33), versioned format and ABI (#34), binary
releases (#35).
