#!/usr/bin/env bash
# Compares tablediff with the do-it-in-SQL baseline: postgres_fdw on server A
# pulls B's table over, and EXCEPT in both directions finds the differing rows.
# Wall time is measured on direct connections. Bytes are measured in a
# separate run, with bench/countproxy in front of both servers, so both
# approaches are counted the same way: every byte on every TCP connection
# that touches either server (client to A, client to B, A's fdw to B).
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

stop_proxy() { # name -> total bytes both ways
  kill -TERM "$(cat "$tmp/$1.pid")"
  # Called inside $(...), where wait can't see the proxy, so poll for its last line.
  until grep -q bytes_to_target "$tmp/$1.log"; do sleep 0.05; done
  sed -nE 's/.*bytes_to_target=([0-9]+) bytes_from_target=([0-9]+).*/\1 \2/p' "$tmp/$1.log" | awk '{print $1 + $2}'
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

# The baseline query. B's table is fetched once (MATERIALIZED) and compared
# with EXCEPT both ways; only the differing keys go back to the client.
fdw_sql() { # schema table
  echo "WITH b AS MATERIALIZED (SELECT * FROM $1.$2)
        SELECT DISTINCT id FROM ((TABLE $2 EXCEPT TABLE b) UNION ALL (TABLE b EXCEPT TABLE $2)) d"
}

run() { # tool scenario a_port b_port fdw_schema -> "wall_ms keys"
  local t0 t1
  t0=$(ms)
  case $1 in
  fdw) psql "$(url "$3")" -qXAt -v ON_ERROR_STOP=1 -c "$(fdw_sql "$5" "bench_$2")" > "$tmp/out" ;;
  tablediff) "$TABLEDIFF" -table "bench_$2" "$(url "$3")" "$(url "$4")" > "$tmp/out" 2> /dev/null || [ $? -eq 1 ] ;;
  esac
  t1=$(ms)
  echo "$((t1 - t0)) $(grep -c . "$tmp/out" || true)"
}

for sc in $SCENARIOS; do
  for tool in fdw tablediff; do
    read -r w k < <(run "$tool" "$sc" "$A_PORT" "$B_PORT" fdw_b)
    echo "warmup $tool $sc ${w}ms keys=$k" >&2
  done
  for i in $(seq 1 "$RUNS"); do
    for tool in fdw tablediff; do
      read -r w k < <(run "$tool" "$sc" "$A_PORT" "$B_PORT" fdw_b)
      printf "%s\t%s\ttime\t%s\t%s\t%s\t\n" "$tool" "$sc" "$i" "$w" "$k" | tee -a "$OUT"
    done
  done
  for tool in fdw tablediff; do
    start_proxy pa "$PA_PORT" "$A_PORT"
    start_proxy pb "$PB_PORT" "$B_PORT"
    read -r w k < <(run "$tool" "$sc" "$PA_PORT" "$PB_PORT" fdw_bp)
    ba=$(stop_proxy pa)
    bb=$(stop_proxy pb)
    printf "%s\t%s\tbytes\t1\t%s\t%s\t%s\n" "$tool" "$sc" "$w" "$k" "$((ba + bb))" | tee -a "$OUT"
  done
done
