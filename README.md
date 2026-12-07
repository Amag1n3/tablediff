# tablediff

`tablediff` checks whether a table in one Postgres database holds the same rows as the same table in another, and prints the primary keys of the rows that differ. It compares chunk checksums computed inside each database and bisects only the chunks that disagree, so identical data never crosses the network.

Status: early. The CLI parses arguments but does not diff yet.

```
tablediff -table public.tx postgres://source/db postgres://target/db
```

Exit status follows `diff(1)`: 0 when the tables match, 1 when they differ, 2 on error.

Planned scope for v1: Postgres to Postgres, tables keyed by integer, UUID or composite primary keys.

## Tests

Tests that need Postgres read two server URLs from the environment and skip when they are unset (CI fails instead of skipping):

```
export TABLEDIFF_PG_A=postgres://postgres@127.0.0.1:5432/postgres
export TABLEDIFF_PG_B=postgres://postgres@127.0.0.1:5433/postgres
go test -race ./...
```

`internal/harness` builds table pairs with planted differences and checks them against a `FULL OUTER JOIN` answer key. Each pair is reproducible from its key kind, seed and row count.

## License

Apache License 2.0. See [LICENSE](LICENSE).
