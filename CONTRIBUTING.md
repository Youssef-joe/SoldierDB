# Contributing to SoldierDB

Thanks for your interest. SoldierDB is an **educational database**: we build
every layer by hand (pages, a B+tree, transactions, SQL, vector search) so
we can understand how real databases work. You don't need database
experience to contribute. If you can write Go and like reading papers, you
will fit right in, and you'll come out knowing how a database works.

## Why contribute

- **Learn database internals by shipping code.** Each roadmap issue lists
  what you'll learn and what to read before you start.
- **Small, readable codebase.** The whole engine is plain Go under `engine/`,
  without dependencies and with no frameworks to learn.
- **Real reviews.** Every PR gets a careful review focused on correctness,
  which is the most useful feedback for learning systems programming.
- **Every layer is open.** Storage, query planning, concurrency, networking,
  vector indexes, and Rust/C++ clients.

## Find something to work on

1. **[Good first issues](https://github.com/Youssef-joe/SoldierDB/labels/good%20first%20issue)**:
   small, well-scoped tasks.
2. **[Bugs](https://github.com/Youssef-joe/SoldierDB/labels/bug)**: fixing one
   teaches you a layer faster than anything else.
3. **[ROADMAP.md](ROADMAP.md)**: the full plan, phase by phase, with every
   item linked to an issue.

Before you start, **comment on the issue** so we can assign it to you and no
two people do the same work. If an issue has gone quiet for two weeks after
someone claimed it, ask in a comment and you can take it over.

For anything large (a new storage feature, MVCC, a planner, a wire
protocol), open a short design discussion in the issue first. Issues labeled
`research` need a design note in `docs/` before any code.

## Set up

Requirements: Go 1.24+. For the clients you also need Rust 1.70+ and a C++20
compiler with CMake 3.20+.

```sh
git clone https://github.com/<you>/SoldierDB.git
cd SoldierDB
make test     # Go tests
make run      # start the SQL shell
make check    # everything: gofmt, Go tests, C ABI smoke test, Rust and C++ clients
```

## Map of the code

Read it bottom-up. Each layer only depends on the ones below it.

| Layer | Path | Read first |
|---|---|---|
| Pager: pages, checksums, meta pages, free list, cache | `engine/pager/` | `pager.go` header comment |
| Copy-on-write B+tree | `engine/btree/` | `node.go`, then `tree.go` |
| Write-ahead log | `engine/wal/` | `wal.go` |
| Transactions, snapshots, VACUUM | `engine/db/` | `db.go`, `tx.go`, then `concurrent.go` |
| In-memory oracle used by tests | `engine/kv/` | `memory.go` |
| Simulated disk for crash tests | `internal/faultfile/` | `engine/db/crash_injection_test.go` |
| SQL text to syntax tree | `engine/sql/` | `lexer.go`, `parser.go`, `ast.go` |
| Names, planning, execution | `engine/sql/` | `bind.go`, `plan.go`, `operators.go` |
| Tables, rows and indexes as keys | `engine/sql/` | `catalog.go`, `encode.go`, `index.go`, `hnsw.go` |
| Sessions and prepared statements | `engine/sql/` | `session.go` |
| PostgreSQL protocol | `engine/server/` | `conn.go`, then `wire.go` and `scram.go` |
| C ABI | `capi/` | `capi/README.md`, `capi/test/smoke.c` |
| Clients | `clients/rust/`, `clients/cpp/` | `clients/rust/src/`, `clients/cpp/CMakeLists.txt` |

To see all of it at work, follow one `SELECT ... WHERE id = 1` from `Session.Exec`
down to `Pager.load`.

Background: SoldierDB follows
[Build Your Own Database From Scratch in Go](https://build-your-own.org/database/)
for the storage engine. [`docs/ENGINE_PLAN.md`](docs/ENGINE_PLAN.md) has the
milestone design of the first version. The [README](README.md#documentation) lists the
other documents.

## Making a change

1. Fork, then branch from `main` (`fix/torn-trailing-page`, `feat/create-index`).
2. Keep each PR to **one logical change**. Smaller PRs get reviewed faster.
3. **Tests are required.**
   - Bug fix: add a test that fails before your fix and passes after.
   - Storage changes: check results against `kv.MemoryStore` and keep the
     tree invariant checks (`engine/btree/invariants_test.go`) passing.
   - Concurrency changes: run `go test -race ./...`.
   - SQL changes: a new access path must give the same rows as a full scan.
     `engine/sql/query_test.go` and `index_test.go` have examples.
   - Performance changes: before and after, compared with `benchstat`, see
     [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md).
4. Run `make fmt` and `make check` before pushing.
5. Open a PR using the template, and link the issue (`Closes #123`).

### Rules that protect your data (and your PR)

- **Never panic on valid input or on bytes read from disk.** Return an
  error. A panic in the engine crashes every program that embeds it.
- **On-disk format changes must be called out** in the PR. Old files must
  either still open or fail with a clear error, see
  [`docs/COMPATIBILITY.md`](docs/COMPATIBILITY.md).
- **C ABI changes must be called out** too, since Rust and C++ clients
  depend on it. Adding functions is fine, changing one needs a new ABI version.
- **No dependencies.** The module uses the standard library only.
- **Keep the write order of commits intact:** data pages, then fsync, then
  the meta page. With a log: record, then fsync. If you touch the pager, explain why your change is
  crash-safe.

### Style

- Standard `gofmt`; no extra linters required.
- Prefer clear code over clever code. This repo is read by people learning.
- Comment *why*, not *what*. A link to the paper or doc section you followed
  is a great comment.
- Commit messages: short imperative summary line (`pager: tolerate torn
  trailing page`), then a body explaining why if it isn't obvious.

## Releases

1. Move the entries under *Unreleased* in `CHANGELOG.md` to the new version.
2. Set the version in `internal/version/version.go` and `clients/rust/Cargo.toml`.
3. Merge, then push a tag `vX.Y.Z`. The *Release* workflow tests it, builds the
   programs and libraries, and creates a draft release. Check it and publish it.

## Reporting bugs

Use the **Bug report** template. The best reports include a minimal SQL
script or Go test that reproduces the problem. Data loss and crash bugs are
the highest priority.

## Asking questions

Open an issue with your question. No question about databases or the code is
too basic. If something in the code confused you, that's a sign the code or
docs should improve, and saying so is itself a contribution.

## Code of conduct

Be kind and patient. See [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).

## License

SoldierDB is MIT-licensed. By contributing, you agree your contributions are
licensed under the [MIT License](LICENSE).
