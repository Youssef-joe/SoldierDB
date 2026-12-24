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
`engine/sql/hnsw.go`). Each node keeps a link to and from an older one, its parent, so
that no part of the graph can become unreachable; `PRAGMA integrity_check` verifies it. A search reads only the nodes that it visits. Nothing has to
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

The small SIFT set from the [TEXMEX collection](http://corpus-texmex.irisa.fr/): 10,000
descriptors of images with 128 dimensions, and 100 queries. `m = 16`,
`ef_construction = 100`, built in 5.6 s. Measured by the workflow *Vector benchmark* on
a GitHub runner, one query at a time, with all pages in memory.

| Search | recall@10 | p50 | p99 | pages read |
| --- | ---: | ---: | ---: | ---: |
| exact | 1.000 | 21.00 ms | 24.79 ms | 2539 |
| hnsw, ef_search = 10 | 0.949 | 0.51 ms | 0.81 ms | 1092 |
| hnsw, ef_search = 20 | 0.986 | 0.67 ms | 1.17 ms | 1459 |
| hnsw, ef_search = 40 | 0.998 | 1.04 ms | 1.75 ms | 2110 |
| hnsw, ef_search = 64 | 1.000 | 1.26 ms | 2.05 ms | 2776 |
| hnsw, ef_search = 100 | 1.000 | 1.74 ms | 2.37 ms | 3634 |
| hnsw, ef_search = 200 | 1.000 | 2.74 ms | 3.81 ms | 5624 |
| hnsw, ef_search = 400 | 1.000 | 4.37 ms | 5.61 ms | 8814 |

With filters (`exact` calculates the distance of every matching row):

| Filter, ef_search = 64 | recall@10 | p50 | p99 | pages read |
| --- | ---: | ---: | ---: | ---: |
| 1% of the rows, indexed, exact | 1.000 | 0.25 ms | 0.55 ms | 290 |
| 1% of the rows, indexed | 1.000 | 0.24 ms | 0.44 ms | 293 |
| 1% of the rows, no index, exact | 1.000 | 8.30 ms | 11.33 ms | 2539 |
| 1% of the rows, no index | 1.000 | 9.83 ms | 18.59 ms | 11444 |
| 10% of the rows, indexed, exact | 1.000 | 2.63 ms | 3.53 ms | 3040 |
| 10% of the rows, indexed | 0.999 | 3.85 ms | 6.56 ms | 8190 |
| 10% of the rows, no index, exact | 1.000 | 9.70 ms | 11.54 ms | 2539 |
| 10% of the rows, no index | 0.999 | 2.59 ms | 4.87 ms | 5159 |
| 50% of the rows, indexed, exact | 1.000 | 13.33 ms | 14.46 ms | 15173 |
| 50% of the rows, indexed | 0.999 | 2.49 ms | 3.52 ms | 5807 |

What to take from it:

- The default width finds the same ten rows as the exact search in about a
  seventeenth of the time. The time of the exact search grows with the table, that of
  the index hardly.
- Filtering first wins for small results, filtering afterwards for large ones. In
  the middle, at 10 % with an index, the exact search is on par.
- A selective filter without an index is the worst case: the graph search finds out
  only by trying that a scan would have been as fast. Index the filter column.

Ten thousand vectors are few, and recall depends on the data. Measure with your own:

```sh
go run ./cmd/vecbench                    # clustered random vectors, no download
go run ./cmd/vecbench -base sift_base.fvecs -query sift_query.fvecs -n 100000
```

The random vectors are easier in one way that matters. They come in random order,
while the descriptors of one image follow each other. An earlier version of the index
had perfect recall on the random vectors, but 2 of the 100 SIFT queries found no
true neighbour, at any `ef_search`: the walk through the upper layers ended in the
wrong region. Now it takes 16 nodes along instead of the one in the paper
(`descentWidth` in `engine/sql/hnsw.go`).

## Further reading

- Malkov and Yashunin, *Efficient and robust approximate nearest neighbor search using
  Hierarchical Navigable Small World graphs* (2016)
- <https://ann-benchmarks.com> for how such measurements are made and compared
