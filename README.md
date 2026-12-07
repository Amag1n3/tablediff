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

`-` is only in the source, `+` only in the target, `~` in both but different, and `?` is a row that kept changing while it was re-read. Rows are compared by value, not by how they render: `1.0` equals `1.00`, `-0` equals `0`, and timestamps compare as instants whatever each session's `TimeZone`.

Exit status follows `diff(1)`: 0 when the tables match, 1 when they differ, 2 on error.

## Tests

Tests that need Postgres read two server URLs from the environment and skip when they are unset (CI fails instead of skipping):

```
export TABLEDIFF_PG_A=postgres://postgres@127.0.0.1:5432/postgres
export TABLEDIFF_PG_B=postgres://postgres@127.0.0.1:5433/postgres
go test -race ./...
```

`internal/harness` builds table pairs with planted differences and checks them against a `FULL OUTER JOIN` answer key. Each pair is reproducible from its key kind, seed and row count. `TestGate` in `internal/diff` scores the differ against it; run more seeds with `go test ./internal/diff -run TestGate -v -args -gate.seeds=300`.

## License

Apache License 2.0. See [LICENSE](LICENSE).
