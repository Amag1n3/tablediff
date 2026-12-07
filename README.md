# tablediff

`tablediff` checks whether a table in one Postgres database holds the same rows as the same table in another, and prints the primary keys of the rows that differ. It compares chunk checksums computed inside each database and bisects only the chunks that disagree, so identical data never crosses the network.

Status: early. The CLI parses arguments but does not diff yet.

```
tablediff -table public.tx postgres://source/db postgres://target/db
```

Exit status follows `diff(1)`: 0 when the tables match, 1 when they differ, 2 on error.

Planned scope for v1: Postgres to Postgres, tables keyed by integer, UUID or composite primary keys.

## License

Apache License 2.0. See [LICENSE](LICENSE).
