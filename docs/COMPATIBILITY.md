# Compatibility

SoldierDB is before 1.0. This page says what you can rely on anyway.

## Database files

Every file carries the version of its format in the meta page.

| Format | Written by | Changes |
| --- | --- | --- |
| 1 | 0.1 | |
| 2 | 0.2 | checksum in every page, overflow pages for large values |

- **Older formats are upgraded** when the file is opened. The upgrade rewrites all
  pages in a single transaction: after a crash in the middle the file is still in
  the old format, and the next open starts again. It needs free disk space for a
  second copy of the data, which `VACUUM` gives back.
- **Newer formats are refused** with `pager.ErrNewerFormat`. An old release cannot
  open a file again once a newer one has upgraded it. Keep a copy if you may want to
  go back.
- Files that start with the magic `YOUS`, from before the project was renamed, still
  open.
- A release that changes the format says so in the [changelog](../CHANGELOG.md), and
  a file of the previous format is added to the tests (`engine/db/testdata`).

With a write-ahead log the database consists of two files, `app.db` and
`app.db-wal`. Copy or move them together, or after closing the database, which
empties the log.

What is stored in tables is covered as well. Tables from 0.1 get their UNIQUE
indexes when 0.2 opens them.

## C ABI

`soldierdb_version()` returns the release. `soldierdb_abi_version()` returns a
number, now 1.

- Within one ABI version, functions are only added. Existing ones keep their
  signature and meaning, so a program works with every later library of the same ABI
  version without being compiled again.
- A change that breaks this increases the number and is listed in the changelog.
- The values of `soldierdb_value_type` are fixed. New types get new numbers, so treat
  numbers you do not know as such.

A program that loads the library at run time should compare `soldierdb_abi_version()`
with the version it was written for.

## SQL and Go

SQL that works keeps working unless its result was wrong. Until 1.0 the Go packages
under `engine/` can change between minor releases; the changelog lists it.
