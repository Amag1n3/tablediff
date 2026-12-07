# tablediff vs postgres_fdw + EXCEPT, 10M rows

Run on 2026-12-07 (IST). Raw numbers: [`results/fdw.tsv`](results/fdw.tsv). Script: [`fdw.sh`](fdw.sh), byte counter: [`countproxy`](countproxy/main.go), table: [`summarize-fdw.sh`](summarize-fdw.sh). Same data, servers and box as the reladiff benchmark in #7; the data is built by [`setup.sh`](setup.sh).

The baseline is what you would write by hand without a diff tool. Server A reads B's table through postgres_fdw and runs `EXCEPT` both ways:

```sql
WITH b AS MATERIALIZED (SELECT * FROM fdw_b.bench_X)
SELECT DISTINCT id FROM ((TABLE bench_X EXCEPT TABLE b) UNION ALL (TABLE b EXCEPT TABLE bench_X)) d
```

## Result

| scenario | fdw + EXCEPT: median (min–max) | tablediff: median (min–max) | time td/fdw | fdw bytes | tablediff bytes | bytes td/fdw |
|---|---|---|---|---|---|---|
| no diff | 49.9 s (48.9–50.6) | 9.5 s (9.4–10.1) | 0.19 | 1,108,251,999 | 8,437 | 0.0000076 |
| big ID gap, 1,000 changed | 58.6 s (58.3–58.6) | 64.7 s (62.6–67.0) | 1.10 | 1,138,269,875 | 18,335,437 | 0.016 |
| dense, 100,000 changed (1%) | 55.9 s (54.4–63.8) | 139.9 s (136.0–520.5) | 2.50 | 1,110,040,888 | 650,528,899 | 0.59 |

3 timed runs per tool and scenario after one discarded warm-up each, interleaved, then one more run of each through the byte counter. Both found the same number of differing keys in every run (0, 1,000, 100,000). `fdw.sh` checks every run's set of differing keys, for both tools, against the rows `setup.sh` planted, and stops on any mismatch, so the two tools also agree key for key. B's tables are about 1.0 GB each on disk.

Read plainly:
- **No diff:** tablediff is 5× faster and moves about 8 KB against 1.1 GB.
- **Gap:** fdw is faster on this box, by 10%. tablediff still moves 1.6% of the bytes.
- **Dense:** fdw is 2.5× faster. tablediff moves 59% of fdw's bytes, so the byte advantage mostly goes away too. With 1% of rows changed and spread evenly, every 1,024-row leaf has about 10 changed rows, so every leaf mismatches. tablediff then fetches a (key, hash) pair for every row on both sides, plus the checksum and split-key passes above them.

The fdw times are for this baseline on loopback, where moving 1.1 GB is nearly free; they are not a floor for the fdw approach. Over a real network those bytes cost time; at 1 Gbit/s, 1.1 GB is about 9 s more, and at 100 Mbit/s about 90 s (arithmetic, not measured). tablediff's bytes barely change that on no-diff and gap, and add a comparable amount on dense.

The one 520 s tablediff dense run is kept in the spread. Its other runs took 136–140 s; I didn't find the cause. The median is used.

## How bytes were measured

The same way for both: [`countproxy`](countproxy/main.go) sits in front of each server and counts every byte in both directions on every TCP connection, at the socket. That includes protocol framing, auth and query text. For a bytes run, both servers are reached only through the proxies:

- fdw: psql → proxy → A, and A's postgres_fdw → proxy → B (a second foreign server, `bench_bp`, points at the proxy).
- tablediff: tablediff → proxy → A and tablediff → proxy → B.

The figure is the sum over both proxies. Timed runs use direct connections, so the proxy's copy cost isn't in the times.

## Baseline settings, and why

- `fetch_size 10000` on the foreign server, instead of the default 100, so the baseline doesn't pay for 100,000 round trips per table.
- The foreign tables are `ANALYZE`d. Without statistics the planner assumes B has 640 rows and hashes all 10M of them in memory. In a first attempt that made one no-diff run take 48 s and the next 568 s. Those runs are not in the results; the log is not in this PR.
- `MATERIALIZED`, so B's table is fetched once and not once per `EXCEPT`. Since PG 12 a CTE used twice is materialized anyway; the keyword just makes it explicit.
- `work_mem`: the `fdw` rows use the default 4 MB, and their sorts spill to temp files on A. The `fdw-wm` rows are the same query after `SET work_mem = '2GB'`. Both plans, with `EXPLAIN (ANALYZE, BUFFERS)`, are in [`results/plans/`](results/plans/).
- The `ANALYZE` of the foreign tables runs once in `fdw.sh` setup. It is a precondition for the plan, and it isn't in the timed or byte-counted runs.
- The fdw approach needs postgres_fdw installed on A (superuser), a network path from A to B, and temp disk on A. tablediff needs only a read connection to each side.

## What this does not check

- One run per tool for bytes. The counts depend only on the data and the algorithm, so they should repeat; the two nodiff fdw bytes runs I have both gave 1,108,251,999.

## Setup

- tablediff at `02bd273` (main after #5), defaults (`-workers 8 -factor 16 -leaf 1024 -rechecks 3`), Go 1.27.3.
- PostgreSQL 16.9 on both servers, created by [`servers.sh`](servers.sh) (A: locale `C`, UTC; B: ICU `en`, Asia/Kolkata; `fsync` off; everything else default, including `shared_buffers` 128 MB, `work_mem` 4 MB and `max_parallel_workers_per_gather` 2). postgres_fdw 1.1. psql 17.12.
- Box: KVM guest, 8 vCPU, 16 GB RAM, shared, both servers and the client on one box over loopback. Data fits in the OS page cache, and there are no cache drops between runs.

## Reproduce

Needs PostgreSQL 16.9 binaries with postgres_fdw (any build; these runs used the zonky embedded-postgres-binaries 16.9 for linux-amd64), `psql`, and Go 1.27. Ports 5480/5481 for the servers and 5490/5491 for the byte counter must be free. Everything is on 127.0.0.1 as user `postgres` with trust auth, which `servers.sh` sets up; `fdw.sh` needs that user to be superuser on A to create the extension.

```
PGBIN=/path/to/pg16.9/bin DIR=/tmp/tablediff-bench bench/servers.sh   # A on 5480, B on 5481
export A_URL=postgres://postgres@127.0.0.1:5480/postgres B_URL=postgres://postgres@127.0.0.1:5481/postgres
bench/setup.sh                                   # ~2 min, ~7.5 GB across both servers
go build -o /tmp/tablediff . && go build -o /tmp/countproxy ./bench/countproxy
A_PORT=5480 B_PORT=5481 TABLEDIFF=/tmp/tablediff PROXY=/tmp/countproxy RUNS=3 bench/fdw.sh
bench/summarize-fdw.sh
```

`fdw.sh` writes each server's non-default settings to `results/settings-A.tsv` and `settings-B.tsv`.
