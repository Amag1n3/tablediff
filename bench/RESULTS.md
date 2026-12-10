# tablediff vs reladiff, 10M rows

Run on 2026-12-07, 20:19–21:16 IST. Raw numbers: [`results/raw.tsv`](results/raw.tsv). Scripts: [`setup.sh`](setup.sh) builds the data, [`run.sh`](run.sh) times both tools, [`summarize.sh`](summarize.sh) makes the tables, including the ratio of medians. Each row of `raw.tsv`: tool, scenario, run (0 = warm-up), wall ms, differing keys. `diag.tsv` and `threads1.tsv` add the same interval on the monotonic clock and the 1-minute load average at the start of the run.

## Result

| scenario | tablediff median (min–max) | reladiff median (min–max) | ratio td/rd | target | verdict |
|---|---|---|---|---|---|
| dense: 100,000 changed rows (1%) | 174.9 s (159.2–196.4) | 155.1 s (122.3–166.0) | 1.127 | td ≤ 0.95 × rd | **FAIL** |
| no diff | 10.3 s (10.1–12.0) | 7.5 s (7.0–8.8) | 1.385 | td ≤ 1.2 × rd | **FAIL** |
| big ID gap: 10^12 jump, 1,000 changed rows | 62.0 s (57.6–64.0) | 87.4 s (79.4–299.0) | 0.709 | none set | tablediff faster (median of 5; per-run 0.72–0.75 apart from one outlier) |

5 timed runs per tool and scenario, after one warm-up run each. Warm-ups are logged as run 0 in `raw.tsv` and left out of the table. The two tools alternate run by run, and which goes first flips each run. The cache is warm: the data (about 7.5 GB) fits in the OS page cache, and caches are not dropped between runs. Per-run ratios, tablediff/reladiff: dense 1.06–1.30, no diff 1.36–1.46, gap 0.72–0.75 apart from one run (0.19, the 299 s reladiff run). No per-run pair flips a verdict.

Both tools found the same number of differing keys in every run: 0, 1,000 and 100,000. `run.sh` also checks every run's set of differing keys, for both tools, against the rows `setup.sh` planted (the same predicates, read back from A), and stops on any mismatch. Every run, warm-ups included, passed.

These numbers replace a first run of the same scripts earlier the same day (dense 129.8 vs 107.3 s, 1.209; no diff 9.0 vs 6.5 s, 1.385; gap 57.7 vs 76.5 s, 0.754). Both tools were slower this time, but not evenly. On no diff both slowed by the same factor (1.146×), so the ratio stayed at 1.385. On dense reladiff slowed more (1.45× against tablediff's 1.35×), which is what moved that ratio from 1.209 to 1.127. On gap reladiff also slowed more (1.14× against 1.07×). The dense min–max ranges overlapped in this run (159.2–196.4 against 122.3–166.0) and didn't in the first. Every verdict is the same. This run didn't log load, so the reason for the slowdown isn't recorded.

## Same-session rerun on 2da0216 (cheaper row encoding)

Run on 2026-12-08, 03:27–04:07 IST, with tablediff built at `2da0216` (the #9 head, now on main). Raw numbers: [`results/reladiff-rerun.tsv`](results/reladiff-rerun.tsv). Script: [`reladiff-rerun.sh`](reladiff-rerun.sh); table: [`summarize-reladiff-rerun.sh`](summarize-reladiff-rerun.sh). The table above stays as the #7 result, on the old encoding at `02bd273`.

**Method.** Same data, servers, box and tool settings as above. Timing follows the #7 method: one warm-up per tool and scenario (run 0, left out), then 5 timed runs; the tools alternate, and which goes first flips each run. reladiff 0.6.0 runs with `PGTZ=UTC`. Every run's set of differing keys, for both tools, was checked against the planted rows, and every run passed. Wall and monotonic time never differed by more than 1 s. After each scenario's timed runs, one run per tool went through [`countproxy`](countproxy/main.go) in front of both servers, counting every byte both ways (the #8 method).

| scenario | tablediff median (min–max) | reladiff median (min–max) | ratio td/rd | target | verdict | tablediff bytes | reladiff bytes |
|---|---|---|---|---|---|---|---|
| dense: 100,000 changed rows (1%) | 95.9 s (91.2–102.0) | 104.0 s (102.3–107.7) | 0.922 | td ≤ 0.95 × rd | **PASS** | 650.5 MB | 2,298.6 MB |
| no diff | 5.2 s (5.0–5.4) | 7.2 s (7.0–8.9) | 0.715 | td ≤ 1.2 × rd | **PASS** | 7.7 KB | 65.0 KB |
| big ID gap: 10^12 jump, 1,000 changed rows | 41.2 s (40.0–121.2) | 81.1 s (76.2–83.3) | 0.508 | none set | tablediff faster | 18.3 MB | 237.1 MB |

Per-run ratios, tablediff/reladiff, timed runs: dense 0.88–0.95, no diff 0.58–0.76, gap 0.51–0.53 apart from one run (1.46).

- **The dense margin is thin.** 0.922 against a target of 0.95, and one timed pair is at 0.95.
- **One unexplained outlier.** tablediff took 121.2 s in gap run 1 (03:32 IST); its other gap runs were 40.0–42.6 s. Wall and monotonic time agree for that run, so it isn't a clock step, and the 1-minute load at its start was 6.79. The cause isn't established. It stays in the spread; the median of 5 doesn't depend on it.
- load1 at the start of a run ranged from 0.77 to 16.82.

```
git worktree add /tmp/td-2da0216 2da0216 && go build -C /tmp/td-2da0216 -o /tmp/tablediff .
go build -o /tmp/countproxy ./bench/countproxy
OUT=/tmp/reladiff-rerun.tsv TABLEDIFF=/tmp/tablediff RELADIFF=/tmp/rd/bin/reladiff PROXY=/tmp/countproxy RUNS=5 bench/reladiff-rerun.sh
bench/summarize-reladiff-rerun.sh /tmp/reladiff-rerun.tsv
```

## Range rechecks, both modes, dense (2026-12-10)

Dense only (10M rows, 100,000 changed). tablediff at `92b9e57` (the code of this PR; later commits are docs only), in two modes: default (range rechecks on) and `-no-range-recheck`. reladiff 0.6.0 with `PGTZ=UTC`. Box clock 14:14–14:40. Raw numbers: [`results/range-recheck-dense.tsv`](results/range-recheck-dense.tsv). One warm-up per mode (order: default, flag, reladiff), then 5 timed runs, interleaved. The order of the timed runs was: run 1 flag, reladiff, default; run 2 reladiff, default, flag; runs 3 and 4 both default, flag, reladiff; run 5 flag, reladiff, default. Runs 4 and 5 were appended by a second invocation that restarted the order at default, so default ran first in 2 of the 5 timed runs and reladiff in none. Every run's key set matched the 100,000 planted rows. Ratios are from raw millisecond medians. One reladiff run had wall 124.1 s against monotonic 110.1 s (a box pause); it is kept, and the median of 5 doesn't depend on it. One flag run, 61.5 s, has no clock pause and is kept as an outlier.

| mode | median (min–max) | ratio to reladiff | dense target td ≤ 0.95 × rd |
|---|---|---|---|
| tablediff default (range rechecks on) | 85.7 s (84.2–93.7) | 0.813 | not reliable, see below |
| tablediff `-no-range-recheck` | 46.4 s (41.4–61.5) | 0.441 | **PASS** |
| reladiff 0.6.0 | 105.4 s (94.3–124.1) | 1 | |

**Two sessions for the default.** In an earlier clean run the default took 80.08 s (median of 3, box clock 13:21–13:29), and reladiff took 80.05 s in the #12 same-session run (median of 5). Those two figures are from different sessions, so the ratio of about 1.00 compares sessions. In the 2026-12-10 run above, the default was 85.7 s against reladiff's 105.4 s in the same session, 0.813. So the default runs at about 0.8–1.0x reladiff depending on the session and does not reliably meet the 0.95 target. `-no-range-recheck` is the mode that meets it (0.441).

Default / `-no-range-recheck` = 1.845: the second pass costs about 85% on dense, where almost every leaf mismatches. The flag gives up the second pass's check of rows that changed inside mismatched ranges after they were read.

## Why the two targets were missed

The diagnostics below were run after the result above, on the same box and data, and are **not** part of it. Raw numbers: [`results/rowcost.tsv`](results/rowcost.tsv) (3 runs per expression, [`rowcost.sh`](rowcost.sh)) and [`results/diag.tsv`](results/diag.tsv) (warm-up plus 3 runs per scenario, `run.sh` with `TOOLS=tablediff`). They point at causes but don't prove them; neither fix has been built and measured yet.

**No diff (1.385×): less parallelism, and a dearer row hash.** With no differences, tablediff runs one checksum over all 10M rows per side, which Postgres runs with 2 parallel workers. reladiff starts by splitting the key range into 32 segments and checksums them over its 8 threads, so it keeps more cores busy. Per-row cost on one core (`max_parallel_workers_per_gather = 0`, 10M rows, median of 3):

| expression | time |
|---|---|
| tablediff's encoding at `02bd273` (length-prefixed, NULL-marked) | 32.8 s |
| reladiff 0.6.0's checksum, copied from its `-d` log on this table | 28.0 s |
| tablediff's canonical values inside one `row(...)::text` | 18.5 s |
| the same values joined by `concat_ws` (not injective, shown for scale) | 13.6 s |
| `count(*)` only | 0.9 s |

The row hash is 17% dearer than reladiff's, which explains part of the 38.5% gap; the rest is probably the parallelism. The canonical functions themselves (`trim_scale`, `extract(epoch)`) are not the main cost. Building the length prefix is: each value is computed twice (once for `octet_length`, once for the text), wrapped in a `CASE`, and joined with four concatenations per column. Cheaper encodings are a separate PR. So is splitting the first checksum across workers.

**Dense (1.127×): the default bisection shape does more full passes.** With 1% of rows changed and spread evenly, every range mismatches all the way down. Each level re-hashes every row and runs a `row_number()` scan to find split keys. By arithmetic (not instrumented), the defaults (`-factor 16 -leaf 1024`) checksum 4 levels (10M, 625k, 39k and 2.4k rows per range) before fetching 153-row leaves. reladiff's defaults (factor 32, download threshold 16,384) checksum 2 levels (10M and 312k) before fetching 9.8k-row segments. tablediff with reladiff's shape (`-factor 32 -leaf 16384`), median of 3:

| scenario | tablediff defaults (result above) | tablediff `-factor 32 -leaf 16384` |
|---|---|---|
| dense | 174.9 s | 46.5 s (45.8–46.7) |
| gap | 62.0 s | 45.7 s (45.6–48.7) |
| no diff | 10.3 s | 11.6 s (11.2–11.6) |

Every run found the planted keys. That suggests the dense miss comes from the default shape and not the method. Changing the defaults is a design decision (bigger leaves move more hashes per range on sparse diffs), so this PR doesn't change them.

## Why tablediff wins on the gap

reladiff picks split points evenly in key *value*, not in rows (`split_space` via `TableSegment.choose_checkpoints` in reladiff 0.6.0). On `bench_gap` the keys run 1..5M and then 10^12+5M+1..10^12+10M. One verbose reladiff run (its first two levels are in [`results/reladiff-gap-verbose.log`](results/reladiff-gap-verbose.log)) shows its first 32-way split over 1..10^12+10^7: segment 1 holds the low 5M rows, segment 32 the high 5M, and segments 2–31 are empty. Then it splits those two again, 64 segments at the next level instead of 32. That is consistent with one extra checksum level over all 10M rows, compared with contiguous keys. tablediff splits at row quantiles (`row_number()`), so the gap doesn't change its passes. That's one logged run plus reading the code, not a timed breakdown.

## Setup

**Data.** `setup.sh` builds three tables per server, each with 10,000,000 rows: `id bigint primary key, account int, amount numeric(18,2), ts timestamptz, status text, note text`. Every value is a function of the row number, so reruns build the same data. The target gets the same rows through binary `COPY`, then the differences are planted on the target only:

- `bench_nodiff`: identical.
- `bench_dense`: `amount + 0.01` where `id % 100 = 7`, which gives 100,000 rows spread evenly.
- `bench_gap`: ids 1..5M, then 10^12+5M+1..10^12+10M. `status` is changed where `id % 10000 = 3`, which gives 1,000 rows in both halves.

**Commands.**
- tablediff: `tablediff -table bench_X -workers 8 A B`, with default `-factor 16 -leaf 1024 -rechecks 3`.
- reladiff: `PGTZ=UTC reladiff A bench_X B bench_X -k id -c account -c amount -c ts -c status -c note --threads 8`, with default bisection settings.
- The two "8"s are not the same amount of concurrency. tablediff `-workers 8` keeps 8 range checks in flight and opens up to 8 connections per side. reladiff `--threads 8` runs 8 threads per database, with a connection pool of `threads × 2` (0.6.0 `__main__.py`). The box has 8 vCPUs shared by both servers (each running up to 2 parallel workers per query plus the leader) and the client. There's no sweep over thread counts.
- One single-run data point at 1 thread each on no diff ([`results/threads1.tsv`](results/threads1.tsv), `THREADS=1 RUNS=1`): tablediff 11.2 s, reladiff 10.5 s (1.06). At 8 the ratio is 1.385, which fits the no-diff gap being partly about parallelism (see below).
- The work isn't the same either. tablediff re-reads every candidate row by key until two reads agree (`-rechecks 3`, on by default), and reladiff has no such step. That costs tablediff time on dense (100,000 candidates) and nothing on no diff.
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
