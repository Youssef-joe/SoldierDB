# SoldierDB C ABI

`capi` builds a native shared library around the Go SQL engine.

```sh
make shared
# macOS: build/libsoldierdb.dylib + build/libsoldierdb.h
# Linux: build/libsoldierdb.so   + build/libsoldierdb.h
```

The generated header is produced by cgo. The smoke test in `capi/test/smoke.c`
is built and run by `make ctest`.

## Handles

`soldierdb_open` returns a `uint64_t` database handle, or `0` on failure. Results
are also referenced by `uint64_t` handles. The ABI never passes Go pointers to
C, so handles stay valid across the boundary and do not depend on Go's garbage
collector.

```c
char *err = NULL;
uint64_t db = soldierdb_open("app.db", &err);
if (db == 0) {
    fprintf(stderr, "%s\n", err);
    soldierdb_free_string(err);
}
```

`soldierdb_exec` executes one or more statements:

```c
uint64_t res = 0;
if (!soldierdb_exec(db, "SELECT id, name FROM users;", &res, &err)) {
    /* err is a malloc'd message */
}
```

## Prepared statements

Never build SQL from user input. Prepare the statement once and bind the values:
they are passed as data and never parsed, and the statement is not parsed again
for every call.

```c
uint64_t stmt = soldierdb_prepare(db, "INSERT INTO users VALUES (?, ?)", &err);
for (int i = 0; i < n; i++) {
    soldierdb_bind_int(stmt, 1, ids[i], &err);        /* parameters count from 1 */
    soldierdb_bind_text(stmt, 2, names[i], -1, &err); /* -1: up to the first zero byte */
    if (soldierdb_stmt_exec(stmt, &res, &err)) soldierdb_result_free(res);
}
soldierdb_stmt_free(stmt);
```

There are also `soldierdb_bind_null`, `_real`, `_bool` and `_vector`. All of them
copy the value. They return 1, or 0 with a message. A value stays bound until it is
replaced.

## Results

```c
int columns = soldierdb_result_column_count(res);
int rows = soldierdb_result_row_count(res);
int affected = soldierdb_result_rows_affected(res);
char *message = soldierdb_result_message(res);
```

Values are available as formatted strings or typed accessors:

```c
soldierdb_value_type(res, row, col);   /* 0 NULL, 1 INTEGER, 2 REAL, 3 TEXT, 4 BOOLEAN, 5 VECTOR */
soldierdb_value_int(res, row, col);
soldierdb_value_real(res, row, col);
soldierdb_value_text(res, row, col);
soldierdb_value_bool(res, row, col);
soldierdb_value_string(res, row, col);
soldierdb_value_vector_dimension(res, row, col);
soldierdb_value_vector_element(res, row, col, index);
soldierdb_value_vector_copy(res, row, col, floats, capacity); /* all at once */
soldierdb_value_text_length(res, row, col); /* for text that contains zero bytes */
```

## Ownership

Every `char *` returned by the API is allocated with `malloc`. Release it with
`soldierdb_free_string`. Result handles must be released with
`soldierdb_result_free`. Database handles are released with `soldierdb_close`, which
rolls back any open transaction.

## Threads

All functions may be called from any thread. A database handle has one transaction
state, so threads that share it also share its `BEGIN`. Give each thread that uses
transactions its own with `soldierdb_session_open(db, &err)`; close it with
`soldierdb_close`. A session handle works wherever a database handle does.

Do not open the file twice: opening locks it, and a second `soldierdb_open` fails
with "database is locked by another handle".

## Versions

`soldierdb_version()` returns the release, such as `"0.2.0"`.
`soldierdb_abi_version()` returns a number that changes only when programs compiled
against an older header stop working. What is promised for the ABI and for the file
format is in [docs/COMPATIBILITY.md](../docs/COMPATIBILITY.md).
