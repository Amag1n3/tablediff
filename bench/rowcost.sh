#!/usr/bin/env bash
# Cost of hashing one row, per expression: a checksum over all of
# bench_nodiff on server A, on one core (no parallel workers). Appends to $OUT:
#   expression  run  wall_ms  load1
#
#   A_URL=... bench/rowcost.sh
set -euo pipefail
: "${A_URL:?}"
RUNS=${RUNS:-3}
OUT=${OUT:-bench/results/rowcost.tsv}
mkdir -p "$(dirname "$OUT")"

# tablediff at 02bd273: per column CASE WHEN c IS NULL THEN 'N' ELSE 'V' ||
# octet_length(v) || ':' || v END, in column-name order.
lp() { echo "CASE WHEN $1 IS NULL THEN 'N' ELSE 'V' || octet_length($2) || ':' || $2 END"; }
v_account="account::text" v_amount="trim_scale(amount)::text" v_id="id::text"
v_note="note::text" v_status="status::text" v_ts="extract(epoch FROM ts)::text"
tablediff="$(lp account "$v_account") || $(lp amount "$v_amount") || $(lp id "$v_id") || $(lp note "$v_note") || $(lp status "$v_status") || $(lp ts "$v_ts")"
canon="$v_account, $v_amount, $v_id, $v_note, $v_status, $v_ts"

declare -A expr=(
  [tablediff-02bd273]="bit_xor(hashtextextended(($tablediff) COLLATE \"C\", 0))"
  # reladiff 0.6.0's checksum, as logged by reladiff -d on this table.
  [reladiff]="sum(('x' || substring(md5((coalesce(coalesce(\"id\"::varchar, '<null>')::varchar, '<null>') || '|' || coalesce(coalesce(\"account\"::varchar, '<null>')::varchar, '<null>') || '|' || coalesce(coalesce(\"status\"::varchar, '<null>')::varchar, '<null>') || '|' || coalesce(coalesce(to_char(\"ts\"::timestamp(6), 'YYYY-mm-dd HH24:MI:SS.US'), '<null>')::varchar, '<null>') || '|' || coalesce(coalesce(\"amount\"::decimal(38, 2)::varchar, '<null>')::varchar, '<null>') || '|' || coalesce(coalesce(TRIM(\"note\"), '<null>')::varchar, '<null>'))), 18))::bit(60)::bigint)"
  [row-text]="bit_xor(hashtextextended(row($canon)::text COLLATE \"C\", 0))"
  [concat_ws]="bit_xor(hashtextextended(concat_ws(',', $canon) COLLATE \"C\", 0))"
  [count-only]="count(*)"
)
if [ -n "${EXTRA_NAME:-}" ]; then expr[$EXTRA_NAME]=$EXTRA_EXPR; fi

ms() { echo $(( $(date +%s%N) / 1000000 )); }
for i in $(seq 1 "$RUNS"); do
  for name in "${!expr[@]}"; do
    load=$(cut -d' ' -f1 /proc/loadavg)
    t0=$(ms)
    psql "$A_URL" -qXAt -v ON_ERROR_STOP=1 > /dev/null <<SQL
SET max_parallel_workers_per_gather = 0;
SELECT count(*), ${expr[$name]} FROM bench_nodiff;
SQL
    printf "%s\t%s\t%s\t%s\n" "$name" "$i" "$(($(ms) - t0))" "$load" | tee -a "$OUT"
  done
done
