# Stress testing

`cmd/soldierdb-stress` runs concurrent workloads against the engine, checks
every answer against a reference or an invariant, measures throughput and
latency, and writes `results.json` plus a self-contained `report.html` (inline
CSS and SVG, no JavaScript, prints to PDF).

## Running it

```sh
make stress-quick   # smoke run, about 40 seconds
make stress         # standard profile, about 5 minutes
```

Both write to `build/stress/`. The binary can also be run directly:

```sh
go run ./cmd/soldierdb-stress -profile quick|standard|soak -seed N -scenarios a,b -duration 10m -out build/stress
```

- `-seed` defaults to the current time and is always printed and recorded.
  Every worker gets its own random stream from it, so a seed replays the same
  decisions per worker; the interleaving between workers still varies.
- `-scenarios` takes scenario names or the group `kv-mixed`.
- `-profile soak` runs each scenario for `-duration` (default 10m).
- `-keep` keeps the database files (in `build/stress/run-*`).
- `-render-only build/stress/results.json` rebuilds `report.html` from an
  earlier run without running anything.

- `-strict` fails the run on known issues too (see below).

Exit code: 0 if no scenario failed, 1 if any failed, 2 on a usage or
harness error.

## Known issues

A finding that matches an open upstream issue is labelled with it, such as
the split overflow panic (#2). A scenario whose findings are all known gets the
status `KNOWN` instead of `FAIL`. It does not fail the run, so the exit code
can gate CI while those issues are open, and the report still lists the
findings in full. Any finding that matches no known issue fails the run as
before.

The list is `knownIssues` in `internal/stress/known.go`: one entry per issue,
with the finding kind and the panic or error text it matches. When an issue is
fixed, remove its entry, so that the problem fails the run if it returns. Until
then, `-strict` gives the same result: with it, `KNOWN` scenarios fail the run.

## Scenarios

| Scenario | What it checks |
|---|---|
| `kv-mixed-durable`, `kv-mixed-nosync` | Writers with disjoint key ranges and exact private models (set, delete, multi-key `Update`, deliberately aborted `Update`) run alongside readers doing `Get` and `Scan`. Values carry their key, a version and a CRC, so readers detect torn or mixed-up values and versions going backwards; scans must be ordered and in range. Final content equals the writers' models, before and after reopening. |
| `bank-transfer` | Transfers between accounts in one transaction (`Update` and `Begin`/`Commit`); some are rejected after a buffered write. Readers sum all accounts in one `View` or one `Begin(false)`; the total must never change and no balance may go negative. Final balances equal the committed transfers. |
| `size-churn` | One writer inserts, overwrites and deletes keys of 1..`MaxKeySize` bytes with values of 0..`MaxValueSize` bytes (biased to the extremes), checked against `kv.MemoryStore`, while readers scan. Samples file pages and free pages over time. A panic is recorded with the operation's sizes, the handle is reopened and the file is checked against the last committed state. |
| `crash-recovery` | A child process commits numbered transactions with fsync and prints each number after `Update` returns. The parent SIGKILLs it at a random moment, reopens the file and checks: every key carries the same number (no torn transaction), the number is the last acknowledged one or one more, the scan is ordered and complete. The cycles stop at the first failed check, because the file is damaged from then on. |
| `sql-mixed` | INSERT (including duplicate keys), UPDATE, DELETE, point SELECT, COUNT/SUM and BEGIN…COMMIT / BEGIN…ROLLBACK blocks from several clients at once. Each has a session and a table of its own, checked against an in-memory copy. Ends with an integrity check of the file and its indexes. |
| `reader-scaling` | Point-read throughput and p99 with 1, 2, 4, 8 and 16 readers, without and with one durable writer. Performance only. |
| `commit-cost` | Commits per second and latency for batches of 1, 10 and 100 keys, with fsync and with NoSync. Performance only. |

## Reading the report

The report starts with the verdict, what held up well and a summary table, then
key numbers, then findings (each with the failing operation, a reproduce
command with the seed, the likely code location, a trimmed stack and the
roadmap issue when the problem is already tracked), then per-scenario detail:
configuration, an operations table with p50/p90/p99/p99.9/max latency,
throughput over time and latency charts. `results.json` holds the same data in
machine-readable form.

Latency is timed around the database call only. Each worker records into its
own log-linear histogram (64 buckets per power of two, about 0.8% precision,
range up to 60 s), merged after the run.

## What it does not prove

- One process on one machine. Other operating systems, file systems and disks
  can behave differently around fsync.
- SIGKILL is a process crash. The OS page cache survives it, so power loss,
  kernel crashes and disks that drop or reorder writes are not covered here.
  `engine/db/crash_injection_test.go` covers them on a simulated disk: it
  crashes at every write and sync, and checks lost, reordered and torn writes. `crash-recovery`
  therefore says nothing about fsync or the write order of a commit (data,
  fsync, meta, fsync): it passes with fsync switched off too. It checks the
  copy-on-write discipline and the meta-page switch, and fails when a commit
  reuses freed pages too early.
- SQL is exercised one statement at a time.
- Passing means no problem appeared in this many operations with this seed.
  Rare interleavings need longer runs (`-profile soak`) and other seeds.
- Data sets are small (tens of thousands of keys).
