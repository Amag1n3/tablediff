# tablediff vs reladiff, 10M rows

Run on 2026-12-07, 20:19–21:16 IST. Raw numbers: [`results/raw.tsv`](results/raw.tsv). Scripts: [`setup.sh`](setup.sh) builds the data, [`run.sh`](run.sh) times both tools, [`summarize.sh`](summarize.sh) makes the tables, including the ratio of medians.

## Result

| scenario | tablediff median (min–max) | reladiff median (min–max) | ratio td/rd | target | verdict |
|---|---|---|---|---|---|
| dense: 100,000 changed rows (1%) | 174.9 s (159.2–196.4) | 155.1 s (122.3–166.0) | 1.13 | td ≤ 0.95 × rd | **FAIL** |
| no diff | 10.3 s (10.1–12.0) | 7.5 s (7.0–8.8) | 1.39 | td ≤ 1.2 × rd | **FAIL** |
| big ID gap: 10^12 jump, 1,000 changed rows | 62.0 s (57.6–64.0) | 87.4 s (79.4–299.0) | 0.71 | none set | tablediff faster |

5 timed runs per tool and scenario, after one warm-up run each. Warm-ups are logged as run 0 in `raw.tsv` and left out of the table. The two tools alternate run by run, and which goes first flips each run. The cache is warm: the data (about 7.5 GB) fits in the OS page cache, and caches are not dropped between runs. Per-run ratios, tablediff/reladiff: dense 1.06–1.30, no diff 1.36–1.46, gap 0.72–0.75 apart from one run (0.19, the 299 s reladiff run). No per-run pair flips a verdict.

Both tools found the same number of differing keys in every run: 0, 1,000 and 100,000. `run.sh` also checks every run's set of differing keys, for both tools, against the rows `setup.sh` planted (the same predicates, read back from A), and stops on any mismatch. Every run, warm-ups included, passed.

These numbers replace a first run of the same scripts earlier the same day (dense 129.8 vs 107.3 s, 1.21; no diff 9.0 vs 6.5 s, 1.39; gap 57.7 vs 76.5 s, 0.75). The box was busier during this run (load average 10–15 on 8 vCPUs, including other users' processes), which is why both tools are slower. Every verdict is the same.

## Why the two targets were missed

These are measured, not guessed. Diagnostic runs below are **not** part of the result above.

**No diff (1.39×): the per-row encoding costs more than reladiff's md5.** With no differences, each tool runs one checksum over all 10M rows per side, and Postgres runs it with 2 parallel workers. The time is just the cost of hashing a row. Measured on one core (`max_parallel_workers_per_gather = 0`, 10M rows):

| expression | time |
|---|---|
| tablediff's canonical encoding (length-prefixed, NULL-marked) | 28.8 s |
| reladiff-style `md5(concat(...))` | 19.6 s |
| tablediff's canonical values inside one `row(...)::text` | 16.5 s |
| the same values joined by `concat_ws` (not injective, shown for scale) | 10.9 s |
| `count(*)` only | 0.9 s |

The canonical functions themselves (`trim_scale`, `extract(epoch)`) are not the main cost. The cost is building the length prefix: each value is computed twice (once for `octet_length`, once for the text), wrapped in a `CASE`, and joined with four concatenations per column. With 2 workers the numbers line up with the first full run: 9.0 s against 6.5 s.

Likely fix, as a separate PR: encode the row as `row(v1, v2, ...)::text` over the canonical text values. Record output quotes and escapes every value and writes NULL as an empty field and `''` as `""`, so it stays unambiguous. On one core that measured 16.5 s against 28.8 s, which would put no-diff under reladiff. It changes the hash format, so it needs the gate re-run.

**Dense (1.13×): the default bisection shape does too many full passes.** With 1% of rows changed, every range mismatches all the way down. Each level re-hashes every row and also runs a `row_number()` scan to find split keys. The defaults (`-factor 16 -leaf 1024`) take about 5 levels to reach the leaves. reladiff's defaults (factor 32, download threshold 16,384) reach them in about 2. A single diagnostic run of tablediff with reladiff's shape (`-factor 32 -leaf 16384`) took **40.5 s** on dense and 41.0 s on gap. That one run is not a measured result, but it says the algorithm is not the problem; the defaults are. Changing the defaults is a design decision (bigger leaves move more hashes per range on sparse diffs), so this PR doesn't change them.

## Setup

**Data.** `setup.sh` builds three tables per server, each with 10,000,000 rows: `id bigint primary key, account int, amount numeric(18,2), ts timestamptz, status text, note text`. Every value is a function of the row number, so reruns build the same data. The target gets the same rows through binary `COPY`, then the differences are planted on the target only:

- `bench_nodiff`: identical.
- `bench_dense`: `amount + 0.01` where `id % 100 = 7`, which gives 100,000 rows spread evenly.
- `bench_gap`: ids 1..5M, then 10^12+5M+1..10^12+10M. `status` is changed where `id % 10000 = 3`, which gives 1,000 rows in both halves.

**Commands.**
- tablediff: `tablediff -table bench_X -workers 8 A B`, with default `-factor 16 -leaf 1024 -rechecks 3`.
- reladiff: `PGTZ=UTC reladiff A bench_X B bench_X -k id -c account -c amount -c ts -c status -c note --threads 8`, with default bisection settings.
- Wall time is measured around the whole process. Differing keys are the ids on tablediff's output lines and the distinct ids in reladiff's `+`/`-` lines; both sets must equal the planted ids.

**Why `PGTZ=UTC` for reladiff.** reladiff 0.6.0 runs `SET TIME ZONE 'UTC'` on one pooled connection only. Its other `--threads` connections keep the server default. Server B here runs Asia/Kolkata, so without `PGTZ` those threads render the same `timestamptz` 5:30 apart and report false differences. On a 300k-row identical pair, `--threads 8` gave 37,500, 0 and 18,750 false lines in three runs; `--threads 1` and a UTC server gave 0. libpq reads `PGTZ`, which sets the zone on every connection, so with it reladiff's answers are correct and the timing is fair. tablediff needs no session setting: it hashes timestamps as epoch values.

**Box.**
- KVM guest, 8 vCPU "Intel Xeon Processor" (1 thread per core), 16 GB RAM, virtio disks. It's a shared cloud box, so expect noise.
- Both Postgres servers and both tools run on the same box over loopback TCP.
- Outliers are kept in the spread: the tablediff dense warm-up (471 s, run 0, not in the table) and reladiff gap run 2 (299 s). I haven't established their cause. Medians are robust to them.

**Versions.**
- tablediff at `02bd273` (main after #5), built with Go 1.27.3.
- reladiff 0.6.0 with sqeleton 0.1.7 and psycopg2-binary 2.9.13 on Python 3.13.5.
- PostgreSQL 16.9 (zonky embedded binaries) on both servers, created by [`servers.sh`](servers.sh).
  - A: locale `C`, TimeZone UTC.
  - B: ICU `en`, TimeZone Asia/Kolkata.
  - Both: `shared_buffers` 128 MB, `work_mem` 4 MB, `max_parallel_workers_per_gather` 2, `fsync` off (both tools only read).

## Reproduce

Needs PostgreSQL 16.9 binaries (any build; these runs used the zonky embedded-postgres-binaries 16.9 for linux-amd64), `psql`, Go 1.27, and Python 3.13.

```
PGBIN=/path/to/pg16.9/bin DIR=/tmp/tablediff-bench bench/servers.sh   # A on 5480, B on 5481
python3 -m venv /tmp/rd && /tmp/rd/bin/pip install reladiff==0.6.0 sqeleton==0.1.7 psycopg2-binary==2.9.13
export A_URL=postgres://postgres@127.0.0.1:5480/postgres B_URL=postgres://postgres@127.0.0.1:5481/postgres
bench/setup.sh                                   # ~2 min, ~7.5 GB across both servers
go build -o /tmp/tablediff .
TABLEDIFF=/tmp/tablediff RELADIFF=/tmp/rd/bin/reladiff RUNS=5 bench/run.sh   # ~45 min
bench/summarize.sh
```
