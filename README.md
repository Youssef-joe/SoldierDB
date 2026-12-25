<p align="center">
  <img src="site/logo.svg" width="120" alt="SoldierDB badge" />
</p>

<h1 align="center">SoldierDB</h1>

<p align="center"><b>Holds the line on your data.</b><br/>
<a href="https://youssef-joe.github.io/SoldierDB/">Website</a> · <a href="ROADMAP.md">Roadmap</a> · <a href="https://github.com/Youssef-joe/SoldierDB/issues">Issues</a></p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue.svg" alt="MIT license" /></a>
  <a href="https://github.com/Youssef-joe/SoldierDB/labels/good%20first%20issue"><img src="https://img.shields.io/github/issues/Youssef-joe/SoldierDB/good%20first%20issue?label=good%20first%20issues&color=7057ff" alt="Good first issues" /></a>
  <a href="CONTRIBUTING.md"><img src="https://img.shields.io/badge/PRs-welcome-brightgreen.svg" alt="PRs welcome" /></a>
</p>

A relational database built from scratch in Go, without dependencies: a crash-safe
page store, a copy-on-write B+tree, transactions with snapshots, SQL with indexes
and joins, and vector search. Use it as a library from Go, C, C++ and Rust, from its
shell, or over the network with any PostgreSQL client.

SoldierDB follows [Build Your Own Database From Scratch in Go](https://build-your-own.org/database/)
for the storage engine, then extends it with a real SQL front end.

## Status

Version 0.2. SoldierDB is a project for learning how databases work, by building
every layer by hand. It is tested hard, with simulated crashes at every write, fuzzing
and a stress harness, but it is young: do not trust it with data you cannot lose.

What it can do:

- **Storage:** checksums in every page, large values, `VACUUM`, an integrity check,
  and an optional write-ahead log with group commit
- **Transactions:** readers never wait, writers run one at a time or concurrently
  with conflict detection ([docs/CONCURRENCY.md](docs/CONCURRENCY.md))
- **SQL:** indexes, joins, subqueries, grouping, `DISTINCT` aggregates,
  parameters and `EXPLAIN`
  ([docs/SQL.md](docs/SQL.md))
- **Vectors:** an HNSW index that works together with filters
  ([docs/VECTOR.md](docs/VECTOR.md))
- **Server:** the PostgreSQL protocol with passwords and TLS
  ([docs/SERVER.md](docs/SERVER.md))

The [roadmap](ROADMAP.md) lists what is missing, and the [changelog](CHANGELOG.md)
what is new.

## Install

Download a binary from the [releases](https://github.com/Youssef-joe/SoldierDB/releases),
or build it with Go:

```sh
go install github.com/Youssef-joe/SoldierDB/cmd/soldierdb@latest
```

## Requirements for development

- Go 1.24 or newer
- Rust 1.70+ and Cargo (for the Rust client)
- A C++20 compiler and CMake 3.20+ (for the C++ client)
- `make` is optional, but convenient

## Quick Start

```sh
make test          # run the Go test suite
make run           # build and start the SQL shell
```

The shell accepts SQL terminated by `;`:

```sql
CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL, age INTEGER);
INSERT INTO users VALUES (1, 'Ada', 36), (2, 'Grace', 45);
SELECT name, age FROM users WHERE age > 40 ORDER BY name;
```

As a library:

```go
engine, err := sql.Open("app.db")
if err != nil {
	return err
}
defer engine.Close()
result, err := engine.Exec("SELECT name FROM users WHERE id = ?", 1)
```

Over the network, with `psql` or the PostgreSQL driver of your language:

```sh
soldierdb serve -db app.db
psql -h 127.0.0.1 -p 5433 -d app
```

## Project Layout

```text
cmd/soldierdb/        SQL shell and server command
cmd/soldierdb-stress/ stress harness
cmd/vecbench/         recall and latency of vector search
engine/pager/         page file, checksums, meta pages, page cache, crash recovery
engine/btree/         copy-on-write B+tree
engine/wal/           write-ahead log
engine/db/            durable KV store: transactions, snapshots, VACUUM
engine/kv/            Store interface and in-memory oracle
engine/sql/           lexer, parser, binder, planner, operators, indexes
engine/server/        PostgreSQL protocol
capi/                 C ABI shared library
clients/rust/         Rust client crate and CLI
clients/cpp/          C++ client and CMake project
docs/                 reference and design notes
site/                 landing page
```

## Build Targets

```sh
make fmt           # gofmt the Go sources
make test          # Go tests
make build         # build the SQL CLI
make shared        # build libsoldierdb shared library and header
make rust          # build the Rust client
make cpp           # build the C++ client
make check         # fmt check + Go tests + C, Rust and C++ client tests
make stress        # ~5 min stress test; writes build/stress/report.html (see docs/STRESS.md)
```

## Landing page

The static landing page lives in [`site/`](site/). Preview it with:

```sh
python3 -m http.server 8080 -d site
```

Then open <http://localhost:8080>.

## Documentation

| | |
| --- | --- |
| [SQL.md](docs/SQL.md) | types, statements, functions, how queries are planned |
| [CONCURRENCY.md](docs/CONCURRENCY.md) | kinds of transactions, which anomalies are possible |
| [VECTOR.md](docs/VECTOR.md) | vector columns, the HNSW index, filters, measurements |
| [SERVER.md](docs/SERVER.md) | running the server, differences from PostgreSQL |
| [BENCHMARKS.md](docs/BENCHMARKS.md) | how to measure, log against shadow paging |
| [COMPATIBILITY.md](docs/COMPATIBILITY.md) | file format, C ABI |
| [STRESS.md](docs/STRESS.md) | the stress harness |
| [capi/README.md](capi/README.md) | using the library from C |

## Design Notes

- Pages are 4096 bytes and carry a CRC32C checksum that is verified when they are
  read. Pages 0 and 1 are alternating meta pages.
- Commits write the inactive meta page last and `fsync` it, giving atomic
  visibility of a new tree root.
- A database file that is initialized on open syncs its parent directory after
  the first meta pages are written, and `kv.SaveData2` does the same after its
  temp-file rename, so the directory entry is durable too and the file cannot
  come back nameless after a power cut.
- If a sync fails, the handle refuses further writes until the file is
  reopened, because the disk may or may not hold that commit.
- Opening a file locks it. A second handle fails with `ErrLocked` instead of
  overwriting commits it never saw.
- `engine/db/crash_injection_test.go` crashes a workload at every write and sync
  on a simulated disk that loses, reorders and tears writes, and checks that
  each result reopens to the last acknowledged commit or the one in flight.
- The tree never overwrites a page reachable from a committed root
  (copy-on-write), and freed pages are recycled through a persistent free list.
- Transactions buffer writes and publish them in a single atomic commit.
- A page that a commit replaces is reused only when no open transaction can still
  reach it, so a snapshot is just an old root.
- With a write-ahead log, a commit is one appended record and one sync, which
  commits at the same moment share. The B+tree is written in checkpoints.
- Indexes, including the vector index, are ordinary keys in the same tree. They need
  no recovery of their own.

## Contributing

SoldierDB is an educational project, and it's built in the open. Working on
it is one of the most direct ways to learn how a database works, from fsync
ordering to query planning. Every
[roadmap](ROADMAP.md) item is a GitHub issue with a goal, the code involved,
what you'll learn, and what to read.

- New here? Start with a [good first issue](https://github.com/Youssef-joe/SoldierDB/labels/good%20first%20issue).
- Want more of a challenge? The [roadmap](ROADMAP.md) has everything from a new join algorithm to replication.
- Read [CONTRIBUTING.md](CONTRIBUTING.md) for setup, a map of the code, and how PRs are reviewed.

## License

[MIT](LICENSE)
