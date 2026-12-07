#!/usr/bin/env bash
# Compares tablediff with the do-it-in-SQL baseline: postgres_fdw on server A
# pulls B's table over, and EXCEPT in both directions finds the differing rows.
# Wall time is measured on direct connections. Bytes are measured in a
# separate run, with bench/countproxy in front of both servers, so both
# approaches are counted the same way: every byte on every TCP connection
# that touches either server (client to A, client to B, A's fdw to B).
#
# Every run's differing keys, for both tools, must equal the rows setup.sh
# planted, or the script stops; so the two tools also agree with each other.
#
# Appends to $OUT, one row per run:
#   tool scenario kind run wall_ms keys bytes conns start mono_ms load1 steal_ms cpu_psi_ms io_psi_ms
# kind is warmup (run 0), time or bytes. bytes and conns (TCP connections
# through both proxies) are only on bytes rows. The last six columns describe
# the box during the run (see sample).
#
# Needs the bench/setup.sh tables, superuser on A (for postgres_fdw), and
# trust or .pgpass auth. All servers on 127.0.0.1, user and db postgres.
#
#   A_PORT=5480 B_PORT=5481 TABLEDIFF=./tablediff PROXY=./countproxy bench/fdw.sh
set -euo pipefail
: "${A_PORT:?}" "${B_PORT:?}" "${TABLEDIFF:?}" "${PROXY:?}"
PA_PORT=${PA_PORT:-5490}
PB_PORT=${PB_PORT:-5491}
RUNS=${RUNS:-3}
SCENARIOS=${SCENARIOS:-"nodiff gap dense"}
OUT=${OUT:-bench/results/fdw.tsv}
# fdw-wm is the same baseline with work_mem raised, so its sorts don't spill.
FDW_WORK_MEM=${FDW_WORK_MEM:-2GB}
PLANS=$(dirname "$OUT")/plans
mkdir -p "$PLANS"
mkdir -p "$(dirname "$OUT")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

url() { echo "postgres://postgres@127.0.0.1:$1/postgres?sslmode=disable"; }
A=$(url "$A_PORT")

# The settings each server ran with, other than defaults.
for side in A B; do
  port=A_PORT; [ $side = A ] || port=B_PORT
  psql "$(url "${!port}")" -qXAt -F $'\t' -c "SELECT name, setting, unit, source FROM pg_settings WHERE source NOT IN ('default', 'override') ORDER BY name" \
    > "$(dirname "$OUT")/settings-$side.tsv"
done

start_proxy() { # name listen target
  "$PROXY" -listen "127.0.0.1:$2" -target "127.0.0.1:$3" > "$tmp/$1.log" &
  echo $! > "$tmp/$1.pid"
  until grep -q listening "$tmp/$1.log" 2> /dev/null; do sleep 0.05; done
}

stop_proxy() { # name -> "bytes_both_ways connections"
  kill -TERM "$(cat "$tmp/$1.pid")"
  # Called inside $(...), where wait can't see the proxy, so poll for its last line.
  until grep -q bytes_to_target "$tmp/$1.log"; do sleep 0.05; done
  sed -nE 's/.*bytes_to_target=([0-9]+) bytes_from_target=([0-9]+) connections=([0-9]+).*/\1 \2 \3/p' "$tmp/$1.log" | awk '{print $1 + $2, $3}'
}

# Two foreign servers for B: direct for timing, through the proxy for bytes.
# fetch_size 10000 instead of the default 100, which would make the
# baseline pay for 100k round trips it doesn't need.
# IMPORT FOREIGN SCHEMA connects to B, so the proxy has to be up for it.
start_proxy pb "$PB_PORT" "$B_PORT"
psql "$A" -qX -v ON_ERROR_STOP=1 <<SQL
CREATE EXTENSION IF NOT EXISTS postgres_fdw;
DROP SERVER IF EXISTS bench_b CASCADE;
DROP SERVER IF EXISTS bench_bp CASCADE;
CREATE SERVER bench_b FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '$B_PORT', dbname 'postgres', fetch_size '10000');
CREATE SERVER bench_bp FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '$PB_PORT', dbname 'postgres', fetch_size '10000');
CREATE USER MAPPING FOR postgres SERVER bench_b OPTIONS (user 'postgres');
CREATE USER MAPPING FOR postgres SERVER bench_bp OPTIONS (user 'postgres');
DROP SCHEMA IF EXISTS fdw_b CASCADE; CREATE SCHEMA fdw_b;
DROP SCHEMA IF EXISTS fdw_bp CASCADE; CREATE SCHEMA fdw_bp;
IMPORT FOREIGN SCHEMA public LIMIT TO (bench_nodiff, bench_gap, bench_dense) FROM SERVER bench_b INTO fdw_b;
IMPORT FOREIGN SCHEMA public LIMIT TO (bench_nodiff, bench_gap, bench_dense) FROM SERVER bench_bp INTO fdw_bp;
-- Foreign tables have no statistics until analyzed. Without them the planner
-- guesses 640 rows for B and picks an in-memory HashSetOp over all 10M rows,
-- which made one run take 48 s and the next 568 s.
ANALYZE fdw_b.bench_nodiff, fdw_b.bench_gap, fdw_b.bench_dense;
ANALYZE fdw_bp.bench_nodiff, fdw_bp.bench_gap, fdw_bp.bench_dense;
SQL
stop_proxy pb > /dev/null

ms() { echo $(( $(date +%s%N) / 1000000 )); }

# Box state, for explaining outliers. Prints: monotonic ms, CPU steal ms (all
# CPUs), and the cpu and io pressure "some" totals in ms. Wall time and
# monotonic time disagree when the box is paused and its wall clock is then
# stepped forward.
sample() {
  awk '{ printf "%d ", $1 * 1000 }' /proc/uptime
  awk '$1 == "cpu" { printf "%d ", $9 * 10 }' /proc/stat
  for f in cpu io; do awk -F'total=' 'NR == 1 { printf "%d ", $2 / 1000 }' "/proc/pressure/$f"; done
  echo
}

# The baseline query. B's table is fetched once (MATERIALIZED) and compared
# with EXCEPT both ways; only the differing keys go back to the client.
fdw_sql() { # schema table
  echo "WITH b AS MATERIALIZED (SELECT * FROM $1.$2)
        SELECT DISTINCT id FROM ((TABLE $2 EXCEPT TABLE b) UNION ALL (TABLE b EXCEPT TABLE $2)) d"
}

# The rows setup.sh changed on B, as sorted ids. Same predicates as setup.sh.
planted() { # scenario -> $tmp/planted
  local where
  case $1 in
  nodiff) where=false ;;
  gap) where="id % 10000 = 3" ;;
  dense) where="id % 100 = 7" ;;
  esac
  psql "$A" -qXAt -c "SELECT id FROM bench_$1 WHERE $where" | sort > "$tmp/planted"
}

run() { # tool scenario a_port b_port fdw_schema -> prints "wall_ms box", sorted keys in $tmp/keys
  local t0 t1 start load m0 s0 c0 i0 m1 s1 c1 i1
  start=$(date +%FT%T)
  load=$(cut -d' ' -f1 /proc/loadavg)
  read -r m0 s0 c0 i0 < <(sample)
  t0=$(ms)
  case $1 in
  fdw) psql "$(url "$3")" -qXAt -v ON_ERROR_STOP=1 -c "$(fdw_sql "$5" "bench_$2")" > "$tmp/out" ;;
  fdw-wm) psql "$(url "$3")" -qXAt -v ON_ERROR_STOP=1 -c "SET work_mem = '$FDW_WORK_MEM'" -c "$(fdw_sql "$5" "bench_$2")" > "$tmp/out" ;;
  tablediff)
    "$TABLEDIFF" -table "bench_$2" "$(url "$3")" "$(url "$4")" > "$tmp/raw" 2> "$tmp/err" || [ $? -eq 1 ]
    cut -d' ' -f2 "$tmp/raw" > "$tmp/out"
    ;;
  esac
  t1=$(ms)
  read -r m1 s1 c1 i1 < <(sample)
  sort "$tmp/out" > "$tmp/keys"
  # box: start  mono_ms  load1  steal_ms  cpu_psi_ms  io_psi_ms
  echo "$((t1 - t0)) $start $((m1 - m0)) $load $((s1 - s0)) $((c1 - c0)) $((i1 - i0))"
}

check() { # tool scenario -> prints key count, or stops the run
  if ! cmp -s "$tmp/keys" "$tmp/planted"; then
    echo "$1 on $2: differing keys don't match the planted rows:" >&2
    diff "$tmp/planted" "$tmp/keys" | head >&2
    exit 1
  fi
  wc -l < "$tmp/keys"
}

row() { # tool scenario kind run wall_ms keys bytes conns box...
  local IFS=$'\t'
  echo "$*" | tee -a "$OUT"
}

for sc in $SCENARIOS; do
  planted "$sc"
  # Run 0 is the warm-up. The tool order rotates each run.
  tools=(fdw fdw-wm tablediff)
  for i in $(seq 0 "$RUNS"); do
    kind=time; [ "$i" -gt 0 ] || kind=warmup
    for tool in "${tools[@]}"; do
      read -r w box < <(run "$tool" "$sc" "$A_PORT" "$B_PORT" fdw_b)
      k=$(check "$tool" "$sc")
      # shellcheck disable=SC2086 # box is several fields
      row "$tool" "$sc" "$kind" "$i" "$w" "$k" "" "" $box
    done
    tools=("${tools[@]:1}" "${tools[0]}")
  done
  # The plans, at both work_mem settings. Not timed.
  for wm in 4MB "$FDW_WORK_MEM"; do
    psql "$A" -qXA -v ON_ERROR_STOP=1 -c "SET work_mem = '$wm'" \
      -c "EXPLAIN (ANALYZE, BUFFERS) $(fdw_sql fdw_b "bench_$sc")" > "$PLANS/$sc-work_mem-$wm.txt"
  done
  # fdw-wm moves the same bytes as fdw, so it gets no bytes run.
  for tool in fdw tablediff; do
    start_proxy pa "$PA_PORT" "$A_PORT"
    start_proxy pb "$PB_PORT" "$B_PORT"
    read -r w box < <(run "$tool" "$sc" "$PA_PORT" "$PB_PORT" fdw_bp)
    k=$(check "$tool" "$sc")
    read -r ba ca < <(stop_proxy pa)
    read -r bb cb < <(stop_proxy pb)
    # shellcheck disable=SC2086
    row "$tool" "$sc" bytes 1 "$w" "$k" "$((ba + bb))" "$((ca + cb))" $box
  done
done
