# tablediff

`tablediff` checks whether a table in one Postgres database holds the same rows as the same table in another, and prints the primary keys of the rows that differ. It compares chunk checksums computed inside each database and bisects only the chunks that disagree, so identical data never crosses the network.

Status: v0. Postgres to Postgres (14+), tables keyed by integer, UUID or composite primary keys.

```
$ tablediff -table public.tx postgres://source/db postgres://target/db
- 1000
+ 300000
~ 77777
3 rows differ: 1 missing, 1 extra, 1 changed, 0 unstable
```

`-` is only in the source, `+` only in the target, `~` in both but different, and `?` is a row that kept changing while it was re-read.

Exit status follows `diff(1)`: 0 when the tables match, 1 when they differ, 2 on error.

## What counts as equal

Rows are compared by value, not by how they render, so no session setting (`TimeZone`, `DateStyle`, `extra_float_digits`) can change an answer.

- `numeric` scale is ignored: `1.0` equals `1.00`. A `--strict-scale` option that treats them as different is planned, not built.
- `-0` equals `0` and `NaN` equals `NaN`, as in Postgres. One float ulp is a difference.
- `timestamptz` compares as an instant, to the microsecond.
- `NULL` and `''` are different.
- Text compares as exact bytes. The same word spelled with `é` as one code point (NFC) or as `e` plus a combining accent (NFD) is a **difference**, and stays one. Normalising would hide real drift from a source that rewrites text.
- `char(n)` / `bpchar` ignores trailing spaces, as Postgres does.

## What is refused

tablediff exits 2 with a reason instead of guessing:

- Primary keys that are not `int2`, `int4`, `int8` or `uuid` (composites of those are fine). Text keys sort differently under different collations, which breaks range bisection. Not in v1.
- Tables without a primary key, and tables with legacy inheritance children (`INHERITS`), where the primary key is not unique across the family. Declarative partitioning is fine.
- Columns using a nondeterministic collation, such as a case-insensitive ICU one. Under it `'a'` equals `'A'`, but tablediff compares bytes, so it would report equal values as changed.
- Columns whose declared types differ between the two sides, for example `numeric(18,2)` against `numeric`. A conversion between them can round or truncate, so a match would not prove the data is the same. Alter one side so they match.
- A missing or extra column, differing server encodings, servers older than Postgres 14, and column types it has no encoding for.

## How sure is a match?

Each row is hashed to 64 bits (`hashtextextended` over a canonical encoding), and a range's checksum is the count plus the XOR of its row hashes. If the hash behaves uniformly, a range that really differs is missed with probability about 2^-64 (5.4e-20), and a row-level comparison of one changed row is missed with the same probability. Across a run that makes N range comparisons, the chance of any miss is at most N * 2^-64: a billion comparisons come to roughly 5e-11. That is fine for catching drift and bugs. It is not a defence against someone crafting colliding rows, because the hash is not cryptographic.

## Live data and replicas

The two databases are read without a shared snapshot. Every row that looks different is re-read from both sides until two reads in a row agree, up to `-rechecks` times. Rows that never settle are reported as `?` (unstable).

`-recheck-delay` defaults to 0. When the target is a replica, use about `1s` (`-recheck-delay 1s`) so replication lag can close between reads.

## Go version

Any Go 1.27.x builds it. `go.mod` says `go 1.27` and CI runs the latest 1.27.x.

## Tests

Tests that need Postgres read two server URLs from the environment and skip when they are unset (CI fails instead of skipping):

```
export TABLEDIFF_PG_A=postgres://postgres@127.0.0.1:5432/postgres
export TABLEDIFF_PG_B=postgres://postgres@127.0.0.1:5433/postgres
go test -race ./...
```

`internal/harness` builds table pairs with planted differences and checks them against a `FULL OUTER JOIN` answer key. Each pair is reproducible from its key kind, seed and row count. `TestGate` in `internal/diff` scores the differ against it; run more seeds with `go test ./internal/diff -run TestGate -v -args -gate.seeds=300`.

## Known limits

Memory grows with the number of differing rows. A few million is fine; an empty or truncated target of around 10 million rows can take multiple gigabytes. The tool is aimed at drift, not at comparing a full reload.

## License

Apache License 2.0. See [LICENSE](LICENSE).
