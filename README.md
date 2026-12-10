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

tablediff targets live replicas: either side can change while it runs. The two databases are read without a shared snapshot, and each range is read once in the first pass.

After the first pass, the second pass runs the checksum and bisection again on only the ranges that mismatched in the first (touching ranges are merged, and it never reads outside them). A row is reported when two reads in a row see the same difference. A row that differed in the first pass but no longer does is dropped. A row that only the second pass sees, because it changed inside a mismatched range after that range was read, is re-read by key and reported if it holds. With no key re-read left (`-rechecks 1`), it is reported as `?`. `-rechecks` bounds all of this: the second pass is the first re-read and later ones are by key, so a row still moving after `-rechecks` re-reads is reported as `?` (unstable). The ranges themselves are read twice at most; a range that keeps changing is not re-bisected again, its rows just go through the key re-reads.

**The limit: ranges whose checksum matched in the first pass are not rechecked.** A row that changes inside one of them after it was read is not caught. The second pass is on by default. `-no-range-recheck` skips it: every `-rechecks` re-read is then by key, for the rows the first pass already flagged, which is how tablediff worked before range rechecks. `-rechecks` still counts re-reads in both modes (default: 1 range pass + 2 key rounds; with the flag: 3 key rounds). With the flag, a row that changed inside a mismatched range after it was read is not caught, just like a row in a range that matched. On the 10M-row bench the default cost nothing measurable on no diff (1.007x) or gap (0.996x) against main with the #12 fix (earlier clean run, medians of 3 timed runs per tool), and 1.85x on dense against `-no-range-recheck` (medians of 5 interleaved runs, same session). Against reladiff 0.6.0 on dense, the default (range rechecks on) varies by session: in the earlier clean run it was 80.08 s against reladiff's 80.05 s (about 1.00x), and in the 2026-12-10 run it was 85.7 s against 105.4 s (0.81x); those two earlier figures come from different sessions, so that ratio compares sessions. The default does not reliably meet the 0.95 target. With `-no-range-recheck`, dense was 46.4 s against reladiff's 105.4 s in the same session (0.44x), and that is the mode that meets the target; the flag gives up the second pass's check of mismatched ranges. See `bench/RESULTS.md`.

`-recheck-delay` defaults to 0 and is the pause before each re-read, including the second pass. When the target is a replica, use about `1s` (`-recheck-delay 1s`) so replication lag can close between reads. With a delay shorter than the lag, a row the replica has not caught up on reads as the same difference twice and is reported: the recheck confirms that two reads agree, not that the difference is permanent.

## Bisection shape

`-factor` (default 16) is how many pieces a mismatched range is split into; `-leaf` (default 1024) is the row count at or below which a range is compared row by row. The defaults stay 16 and 1024.

For runs inside one datacenter where you expect many differences, `-factor 32 -leaf 16384` is much faster on dense diffs. One session on 2026-12-08, 05:31–06:08 IST, tablediff built from main at `5a96625` (after the cheaper row encoding in #9), 10M rows on loopback, shapes interleaved, warm-up plus 5 timed runs each, bytes counted both ways through a proxy in front of each server:

| scenario | defaults, time | 32/16384, time | defaults, bytes | 32/16384, bytes |
|---|---|---|---|---|
| dense, 100,000 changed | 104.2 s (93.9–658.3) | 26.8 s (25.9–27.0) | 650.5 MB | 606.7 MB |
| gap, 1,000 changed | 38.1 s (37.6–39.4) | 23.4 s (22.7–23.7) | 18.3 MB | 643.2 MB |
| no diff | 4.9 s (4.6–5.5) | 4.9 s (4.9–5.1) | 7.7 KB | 7.7 KB |

Times are medians (min–max) of the timed runs. The dense default range reaches 658.3 s because of one run (dense, defaults, run 3) where wall time and monotonic time disagree by 100 s, a pause of the box; on the monotonic clock that run took 558.2 s. The median doesn't depend on it.

The bigger shape trades bytes for time on sparse diffs: on gap it moves 35× the bytes (18.3 MB to 643.2 MB), because each mismatched leaf it fetches holds up to 16,384 rows instead of 1,024. Over a slow link that can cost more than the time it saves. On loopback the bytes are free.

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
