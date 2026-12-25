# Server

`soldierdb serve` makes a database available over the network. It speaks the
PostgreSQL protocol, so `psql` and the PostgreSQL drivers of most languages work.

```sh
soldierdb serve -db app.db                 # on 127.0.0.1:5433, for this machine only
psql -h 127.0.0.1 -p 5433 -d app
```

The protocol was chosen over one of our own because it is documented well, and
because every language already has a client for it.

## Letting other machines connect

Other machines need an account and TLS. The server refuses to start on a public
address without both, unless you pass `-insecure`.

```sh
soldierdb passwd ann >> users.txt          # asks for the password
chmod 600 users.txt
soldierdb serve -db app.db -listen 0.0.0.0:5433 \
    -users users.txt -tls-cert cert.pem -tls-key key.pem
psql "host=db.example.org port=5433 user=ann dbname=app sslmode=verify-full"
```

- Passwords are checked with SCRAM-SHA-256 (RFC 7677). They are never sent, and the
  user file has only salted verifiers, in the format of PostgreSQL's `pg_authid`.
- With a certificate, TLS (1.2 or later) is mandatory for every connection.
- All accounts have full access. There are no permissions yet.

| Option | Default | |
| --- | --- | --- |
| `-max-connections` | 100 | more are refused with error 53300 |
| `-idle-timeout` | 30m | closes silent connections |
| `-tx-idle-timeout` | 5m | the same inside a transaction |
| `-grace` | 10s | how long transactions may take to finish on shutdown |
| `-wal` | true | write-ahead log, so that commits share a sync |

On SIGINT or SIGTERM the server stops accepting connections, closes the idle ones,
and lets open transactions finish until `-grace` is over. The rest is rolled back.

## Transactions

Every connection has its own session. A plain `BEGIN` starts a concurrent
transaction, whose COMMIT can fail with SQLSTATE `40001`. That is the code
PostgreSQL uses for serialization failures: run the transaction again, as many
drivers and frameworks can do by themselves. `BEGIN EXCLUSIVE` waits for its turn
instead and does not fail. See [CONCURRENCY.md](CONCURRENCY.md).

As in PostgreSQL, a transaction in which a statement has failed accepts only
`ROLLBACK`, `ROLLBACK TO`, and `COMMIT` rolls it back. `ROLLBACK TO` a savepoint
ends the failed state and keeps the transaction open.

## Differences from PostgreSQL

- The SQL is SoldierDB's, see [SQL.md](SQL.md). There is no `pg_catalog`, so `\d`
  and tools that inspect the schema do not work. Use `SHOW TABLES`, `DESCRIBE t` and
  `SHOW INDEXES`.
- Several statements in one query are not one transaction, unless they are between
  `BEGIN` and `COMMIT`.
- `SET`, `RESET`, `DISCARD` and `DEALLOCATE` are accepted and ignored.
- Vectors are sent as text, `[1,2,3]`, and accepted in the same form.
- `COPY`, `LISTEN`, SCRAM channel binding and Unix sockets are not supported.

Results are built in memory before they are sent.
