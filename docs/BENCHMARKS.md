# Benchmarks

```sh
go test ./engine/db ./engine/sql -run '^$' -bench . -benchmem
go test ./engine/sql -run '^$' -bench SelectParallel -cpu 1,4,16
```

## Comparing two versions

One run says little: other programs, the temperature of the processor and the state
of the disk all change the numbers. Run each version ten times and let
[`benchstat`](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat) tell whether a
difference is real.

```sh
go install golang.org/x/perf/cmd/benchstat@latest
git switch main       && go test ./engine/db -run '^$' -bench . -count 10 > old.txt
git switch my-change  && go test ./engine/db -run '^$' -bench . -count 10 > new.txt
benchstat old.txt new.txt
```

`~` in the last column means that no difference could be shown. Do not quote a
percentage from such a line.

Things that make a benchmark lie:

- **No sync.** The benchmarks named `nosync` leave out `fsync`. They measure the
  code, not a commit that survives a power cut. On macOS Go's `Sync` asks the drive
  to empty its cache (`F_FULLFSYNC`), which takes several times as long as `fsync` on
  Linux. Compare within one machine only.
- **Everything in memory.** All data sets here fit into the page cache.
- **Sequential keys.** They always hit the last leaf. That is why there is a random
  variant.

## Write-ahead log or shadow paging

Measured on an Intel Core i9-9980HK with an Apple SSD, macOS, Go 1.27, one key per
transaction. Single runs, so read them as orders of magnitude.

| Time per commit | shadow paging | write-ahead log |
| --- | ---: | ---: |
| 1 writer, sync | 38 ms | 19 ms |
| 4 writers, sync | 47 ms | 9.3 ms |
| 16 writers, sync | 37 ms | 4.0 ms |
| 64 writers, sync | 38 ms | 4.4 ms |
| 1 writer, no sync | 30 µs | 22 µs |

- Shadow paging syncs twice per commit: once for the pages and once for the meta
  page, which must not reach the disk before them. The log syncs once. With one
  writer that is the whole difference.
- With several writers the log wins by more. While one sync runs, the others append
  their records and then share the next sync. Shadow paging has nothing to share:
  every commit has a meta page of its own.
- Without sync the two are close. The log saves writing the path from the leaf to the
  root in every commit, but has to do it later in a checkpoint, for many commits at
  once.

So why is the log not the default? A database without one is a single file that can be
copied while it is closed without thinking about it, and a program with one writer and
few commits does not notice. `soldierdb serve` turns it on.

## Readers

| `BenchmarkGetParallel`, time per lookup | 0.1 | 0.2 |
| --- | ---: | ---: |
| 1 reader | 802 ns | 742 ns |
| 4 readers | 584 ns | 239 ns |
| 16 readers | 861 ns | 197 ns |

In 0.1 every reader took a lock that all of them shared. Even a read lock has to
write to memory, and the processors passed that cache line around. A snapshot now
increments one of 16 counters.

## SQL

10,000 rows, no sync. "Before" is the last commit before 0.2.

| | before | 0.2 | |
| --- | ---: | ---: | --- |
| Row by primary key | 3.46 ms | 0.010 ms | seek instead of scan |
| the same, prepared | | 0.007 ms | no parsing |
| 100 rows by key range | 3.16 ms | 0.055 ms | |
| 100 rows by index | 3.26 ms | 0.087 ms | each row is looked up in the table |
| Full scan with a filter | 3.26 ms | 3.28 ms | |
| `GROUP BY` | 5.63 ms | 5.41 ms | |
| Full scans on 16 processors, time per scan | 3.71 ms | 1.26 ms | `SELECT` no longer takes the write lock |
| `INSERT`, one row per transaction | 0.038 ms | 0.042 ms | savepoints and checksums |

Vector search is measured in [VECTOR.md](VECTOR.md), and long mixed workloads by the
[stress harness](STRESS.md).
