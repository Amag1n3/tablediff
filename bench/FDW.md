# tablediff vs postgres_fdw + EXCEPT, 10M rows

Run on 2026-12-07, 21:39–22:32 IST, as one `fdw.sh` run. Raw numbers: [`results/fdw.tsv`](results/fdw.tsv). Script: [`fdw.sh`](fdw.sh), byte counter: [`countproxy`](countproxy/main.go), table: [`summarize-fdw.sh`](summarize-fdw.sh). Same data, servers and box as the reladiff benchmark in #7; the data is built by [`setup.sh`](setup.sh).

The baseline is what you would write by hand without a diff tool. Server A reads B's table through postgres_fdw and runs `EXCEPT` both ways:

```sql
WITH b AS MATERIALIZED (SELECT * FROM fdw_b.bench_X)
SELECT DISTINCT id FROM ((TABLE bench_X EXCEPT TABLE b) UNION ALL (TABLE b EXCEPT TABLE bench_X)) d
```

## Result

| scenario | fdw, work_mem 4MB | fdw, work_mem 2GB | tablediff | td / fdw 4MB | td / fdw 2GB | fdw bytes | tablediff bytes | bytes td/fdw | connections fdw / td |
|---|---|---|---|---|---|---|---|---|---|
| no diff | 59.0 s (57.5–62.1) | 68.8 s (65.8–78.8) | 11.1 s (10.6–11.4) | 0.19 | 0.16 | 1108251999 | 8437 | 7.61e-06 | 2 / 2 |
| big ID gap, 1,000 changed | 56.2 s (54.3–64.5) | 56.7 s (56.1–61.0) | 62.6 s (62.4–64.5) | 1.11 | 1.10 | 1138269875 | 18335119 | 0.0161 | 2 / 16 |
| dense, 100,000 changed (1%) | 54.8 s (53.9–55.2) | 56.3 s (55.2–61.7) | 139.7 s (134.0–141.1) | 2.55 | 2.48 | 1110040888 | 650532414 | 0.586 | 2 / 16 |

The table is [`summarize-fdw.sh`](summarize-fdw.sh)'s output, with scenario names spelled out. Medians (min–max) of 3 timed runs per tool and scenario. Each scenario starts with one warm-up per tool (run 0 in `fdw.sh`'s output, left out of the table). The tool order rotates each run. Then comes one more run of fdw and tablediff through the byte counter. Every row of [`results/fdw.tsv`](results/fdw.tsv), warm-ups and bytes runs included, comes from this one run. `fdw.sh` checks every run's set of differing keys, for both tools, against the rows `setup.sh` planted, and stops on any mismatch, so the two tools also agree key for key. All runs passed. B's tables are about 1.0 GB each on disk.

Read plainly:
- **No diff:** tablediff is 5× faster and moves about 8 KB against 1.1 GB.
- **Gap:** roughly even on loopback. fdw's median is 10% lower here (tablediff 62.4–64.5 s, fdw 54.3–64.5 s), but the same tablediff binary took 52.3–61.0 s on the same box and data in #7's first run. That's as big as the difference, so the sign isn't established. tablediff moves 1.6% of the bytes.
- **Dense:** fdw is 2.5× faster. tablediff moves 59% of fdw's bytes, so the byte advantage mostly goes away too. That's consistent with every leaf mismatching (1% of rows changed and spread evenly puts about 10 changed rows in each 1,024-row leaf), so tablediff fetches a (key, hash) pair for every row on both sides: 650 MB over 20M rows is about 33 bytes a row, near a key plus a hash in the text protocol. The byte counter only gives a total per run, so this isn't a measured per-phase split.
- **Raising `work_mem` made fdw slower, not faster.** At 2GB the planner switches from sort-based `SetOp` (spilling about 1.7 GB per sort at 4 MB) to in-memory `HashSetOp`, and on this box that is 17% slower on no diff and about the same on gap and dense (+1%, +3%). So the default 4 MB doesn't flatter tablediff here. The plans are in [`results/plans/`](results/plans/).

The fdw times are for this baseline on loopback, where moving 1.1 GB is nearly free; they are not a floor for the fdw approach. On a real network the bytes cost time. [`summarize-fdw.sh`](summarize-fdw.sh) adds the measured bytes at a few link speeds to the measured medians:

| scenario | 10 Gbit/s fdw / td | 1 Gbit/s fdw / td | 100 Mbit/s fdw / td | tablediff faster below |
|---|---|---|---|---|
| no diff | 60 s / 11 s | 68 s / 11 s | 148 s / 11 s | always (faster on loopback) |
| gap | 57 s / 63 s | 65 s / 63 s | 147 s / 64 s | 1400 Mbit/s |
| dense | 56 s / 140 s | 64 s / 145 s | 144 s / 192 s | 43 Mbit/s |

This is arithmetic, not a measurement, and it models bandwidth only:
- It ignores round-trip time. tablediff makes many small queries (16 connections through the proxies on gap and dense, against fdw's 2), so latency would cost it more than it costs fdw, which streams. Nothing here measures that.
- The bytes don't cross the same links. fdw's 1.1 GB crosses A↔B. tablediff's cross client↔A and client↔B. If the client sits next to one server, half of tablediff's bytes are local.
- Adding transfer time to fdw's loopback time overstates fdw, because it streams and overlaps transfer with work. Read the crossover speeds as rough.

**The 520 s run from the first version of this PR.** That earlier run had one tablediff dense run at 520 s against 136–140 s for the others, and nothing was logged that could explain it. `fdw.sh` now logs, per run, the start time, the same interval on the monotonic clock, the 1-minute load average, CPU steal, and CPU and IO pressure (last six columns of `fdw.tsv`). In this run the tablediff dense times are 134.0–141.1 s. No run's wall and monotonic times differ by more than 1 s, and steal stays under 2 s per run. So nothing reproduced it. My best guess is a box stall: this box gets paused, and its wall clock is stepped forward on resume. I saw that while waiting on other runs, but I didn't record it during that one. The tables use medians partly because of runs like it.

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

- One run per tool and scenario for bytes. The counts depend only on the data and the algorithm, so they should repeat. Against the first version of this PR, fdw's bytes are identical in all three scenarios. tablediff's are identical on no diff and within 0.001% on gap and dense, where connection and query timing varies.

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
