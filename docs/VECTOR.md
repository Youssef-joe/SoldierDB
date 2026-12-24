# Vector search

A `VECTOR(n)` column stores `n` numbers of 32 bits, such as the embedding of a text
or an image. The usual query asks for the rows closest to a given vector:

```sql
CREATE TABLE documents (
  id INTEGER PRIMARY KEY,
  content TEXT NOT NULL,
  lang TEXT,
  embedding VECTOR(3) NOT NULL
);
INSERT INTO documents VALUES
  (1, 'database recovery', 'en', VECTOR(1, 0, 0)),
  (2, 'query planning', 'en', VECTOR(0.9, 0.1, 0)),
  (3, 'frontend design', 'de', VECTOR(0, 1, 0));

SELECT id, content FROM documents
ORDER BY COSINE_DISTANCE(embedding, VECTOR(1, 0, 0))
LIMIT 2;
```

| Function | | Closest first |
| --- | --- | --- |
| `EUCLIDEAN_DISTANCE(a, b)` | length of the difference | `ORDER BY ... ` |
| `COSINE_DISTANCE(a, b)` | 1 - cosine of the angle; not defined for a zero vector | `ORDER BY ...` |
| `INNER_PRODUCT(a, b)` | the larger, the closer | `ORDER BY ... DESC` |

From a program, pass the vector as a parameter. Text in the form `'[1, 0, 0]'` is
accepted too.

## The HNSW index

Without an index the query calculates the distance to every row. An index finds
almost the same rows by looking at a small part of them:

```sql
CREATE INDEX documents_embedding ON documents USING hnsw (embedding cosine)
  WITH (m = 16, ef_construction = 100);
```

The metric is `euclidean` (the default), `cosine` or `inner_product` and has to
match the function in the query. The index is used for `ORDER BY distance LIMIT k`
on one table; `EXPLAIN` then shows `NEAREST k IN ...`.

| Setting | Default | Higher means |
| --- | ---: | --- |
| `m` | 16 | more links per node: better recall, larger index, slower inserts |
| `ef_construction` | 100 | a better graph, slower inserts |
| `PRAGMA hnsw_ef_search = n` | 64 | better recall, slower queries |

### Why HNSW and not IVF

IVF-Flat sorts the vectors into clusters and searches the nearest clusters. It is
simpler and builds faster, but the clusters are calculated from the data that exists
when the index is created. They get worse as the table changes, and an index on an
empty table is useless. HNSW is a graph that grows with every insert, which fits a
database that is written to all the time. The price is slower inserts.

### How it is stored

Every node and every list of links is a key in the same B+tree as the tables (see
`engine/sql/hnsw.go`). A search reads only the nodes that it visits. Nothing has to
be loaded or rebuilt on open, and the index takes part in transactions, snapshots
and crash recovery like any row.

Deleted rows stay in the graph as stepping stones and are skipped in results. When
they outnumber the live ones, the graph is built anew, which makes that one `DELETE`
slow.

## Combined with a filter

```sql
SELECT id FROM documents WHERE lang = 'en'
ORDER BY COSINE_DISTANCE(embedding, ?) LIMIT 10;
```

An index that ignores the filter may return ten neighbours of which none is in
English. There are two ways out, and the database picks one while the query runs:

- **Filter first.** If an index on the filter column (here `lang`) leaves at most
  1000 rows, or 10 times the `LIMIT` if that is more, their distances are calculated
  directly. The result is exact.
- **Filter afterwards.** Otherwise the graph is searched and rows that do not match
  are dropped. If fewer than `k` are left, the search is repeated with a width that
  the share of matching rows suggests.

If the width would exceed an eighth of the table, all rows are read. So a query with
a filter always returns `k` rows if there are that many, and never silently fewer.

## Measurements

Clustered random vectors: 10000 vectors, 128 dimensions, 100 queries, m = 16, ef_construction = 100, built in 5.1 s.
Intel Core i9-9980HK, one query at a time, everything in the page cache.

| Search | recall@10 | p50 | p99 | pages read |
| --- | ---: | ---: | ---: | ---: |
| exact | 1.000 | 14.16 ms | 19.81 ms | 2539 |
| hnsw, ef_search = 10 | 0.863 | 0.29 ms | 0.72 ms | 778 |
| hnsw, ef_search = 20 | 0.947 | 0.45 ms | 1.09 ms | 1020 |
| hnsw, ef_search = 40 | 0.986 | 0.57 ms | 1.18 ms | 1344 |
| hnsw, ef_search = 64 | 0.996 | 0.69 ms | 1.99 ms | 1634 |
| hnsw, ef_search = 100 | 1.000 | 0.90 ms | 2.50 ms | 1990 |
| hnsw, ef_search = 200 | 1.000 | 1.54 ms | 3.05 ms | 3373 |
| hnsw, ef_search = 400 | 1.000 | 3.10 ms | 4.29 ms | 6018 |

With filters (`exact` calculates the distance of every matching row):

| Filter, ef_search = 64 | recall@10 | p50 | p99 | pages read |
| --- | ---: | ---: | ---: | ---: |
| 1% of the rows, indexed, exact | 1.000 | 0.19 ms | 0.39 ms | 290 |
| 1% of the rows, indexed | 1.000 | 0.15 ms | 0.44 ms | 293 |
| 1% of the rows, no index, exact | 1.000 | 6.65 ms | 8.22 ms | 2539 |
| 1% of the rows, no index | 0.996 | 8.16 ms | 17.23 ms | 10382 |
| 10% of the rows, indexed, exact | 1.000 | 1.79 ms | 3.14 ms | 3040 |
| 10% of the rows, indexed | 0.998 | 2.48 ms | 4.59 ms | 6245 |
| 10% of the rows, no index, exact | 1.000 | 8.06 ms | 9.68 ms | 2539 |
| 10% of the rows, no index | 0.998 | 1.54 ms | 3.98 ms | 3214 |
| 50% of the rows, indexed, exact | 1.000 | 9.81 ms | 15.35 ms | 15173 |
| 50% of the rows, indexed | 0.995 | 1.49 ms | 3.26 ms | 4665 |

What to take from it:

- The default width finds 99.6 % of the true neighbours in about a twentieth of the
  time. The time of the exact search grows with the table, that of the index hardly.
- Filtering first wins for small results, filtering afterwards for large ones. In
  the middle, at 10 % with an index, the exact search is on par.
- A selective filter without an index is the worst case: the graph search finds out
  only by trying that a scan would have been as fast. Index the filter column.

Random clusters are easier than real embeddings, so measure with your own data:

```sh
go run ./cmd/vecbench                    # the tables above
go run ./cmd/vecbench -base sift_base.fvecs -query sift_query.fvecs -n 100000
```

The second form reads the files of the [TEXMEX collection](http://corpus-texmex.irisa.fr/)
(SIFT and GIST). The workflow *Vector benchmark* runs it on the small SIFT set.


## Further reading

- Malkov and Yashunin, *Efficient and robust approximate nearest neighbor search using
  Hierarchical Navigable Small World graphs* (2016)
- <https://ann-benchmarks.com> for how such measurements are made and compared
