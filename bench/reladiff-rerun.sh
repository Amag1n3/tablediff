#!/usr/bin/env bash
# tablediff at 2da0216 (#9 head, now on main) vs reladiff 0.6.0 (PGTZ=UTC), same session.
# Timing: #7's method (bench/run.sh on bench-reladiff): warm-up per tool and
# scenario logged as run 0, RUNS timed runs, tools alternate and the first
# flips each run. Every run's differing keys, both tools, must equal the
# planted rows or the script stops.
# Bytes: after the timed runs of each scenario, one run per tool with
# countproxy in front of both servers (#8's method, bench/fdw.sh).
# Appends to $OUT:
#   tool scenario kind run wall_ms keys bytes conns start mono_ms load1
set -euo pipefail
: "${TABLEDIFF:?}" "${RELADIFF:?}" "${PROXY:?}"
A_PORT=${A_PORT:-5480} B_PORT=${B_PORT:-5481}
PA_PORT=${PA_PORT:-5490} PB_PORT=${PB_PORT:-5491}
RUNS=${RUNS:-5}
SCENARIOS=${SCENARIOS:-"nodiff gap dense"}
OUT=${OUT:?}
BYTES=${BYTES:-1}
[ ! -e "$OUT" ] || { echo "$OUT exists" >&2; exit 1; }
printf "tool\tscenario\tkind\trun\twall_ms\tkeys\tbytes\tconns\tstart\tmono_ms\tload1\n" > "$OUT"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
url() { echo "postgres://postgres@127.0.0.1:$1/postgres?sslmode=disable"; }
A=$(url "$A_PORT")
ms() { echo $(( $(date +%s%N) / 1000000 )); }
mono() { awk '{ printf "%d", $1 * 1000 }' /proc/uptime; }

start_proxy() {
  "$PROXY" -listen "127.0.0.1:$2" -target "127.0.0.1:$3" > "$tmp/$1.log" &
  echo $! > "$tmp/$1.pid"
  until grep -q listening "$tmp/$1.log" 2> /dev/null; do sleep 0.05; done
}
stop_proxy() {
  kill -TERM "$(cat "$tmp/$1.pid")"
  until grep -q bytes_to_target "$tmp/$1.log"; do sleep 0.05; done
  sed -nE 's/.*bytes_to_target=([0-9]+) bytes_from_target=([0-9]+) connections=([0-9]+).*/\1 \2 \3/p' "$tmp/$1.log" | awk '{print $1 + $2, $3}'
}

planted() {
  local where
  case $1 in
  nodiff) where=false ;;
  gap) where="id % 10000 = 3" ;;
  dense) where="id % 100 = 7" ;;
  esac
  psql "$A" -qXAt -c "SELECT id FROM bench_$1 WHERE $where" | sort > "$tmp/planted"
}

run_tablediff() { # scenario a_port b_port
  "$TABLEDIFF" -table "bench_$1" -workers 8 "$(url "$2")" "$(url "$3")" > "$tmp/out" 2> "$tmp/err" || [ $? -eq 1 ]
  cut -d' ' -f2 "$tmp/out" | sort > "$tmp/keys"
}
run_reladiff() {
  PGTZ=UTC COLUMNS=100000 "$RELADIFF" "postgresql://postgres@127.0.0.1:$2/postgres?sslmode=disable" "bench_$1" \
    "postgresql://postgres@127.0.0.1:$3/postgres?sslmode=disable" "bench_$1" -k id \
    -c account -c amount -c ts -c status -c note --threads 8 > "$tmp/out" 2> "$tmp/err"
  grep -oE '^[+-] -?[0-9]+' "$tmp/out" | cut -c3- | sort -u > "$tmp/keys" || true
}

timed() { # tool scenario a_port b_port -> "wall_ms start mono_ms load1"
  local start load w0 m0
  start=$(date +%FT%T); load=$(cut -d' ' -f1 /proc/loadavg)
  w0=$(ms) m0=$(mono)
  "run_$1" "$2" "$3" "$4"
  echo "$(($(ms) - w0)) $start $(($(mono) - m0)) $load"
}
check() {
  if ! cmp -s "$tmp/keys" "$tmp/planted"; then
    echo "$1 on $2: differing keys don't match the planted rows:" >&2
    diff "$tmp/planted" "$tmp/keys" | head >&2
    exit 1
  fi
  wc -l < "$tmp/keys"
}
row() { local IFS=$'\t'; echo "$*" | tee -a "$OUT"; }

for sc in $SCENARIOS; do
  planted "$sc"
  tools=(tablediff reladiff)
  for i in $(seq 0 "$RUNS"); do
    kind=time; [ "$i" -gt 0 ] || kind=warmup
    for tool in "${tools[@]}"; do
      read -r w box < <(timed "$tool" "$sc" "$A_PORT" "$B_PORT")
      k=$(check "$tool" "$sc")
      # shellcheck disable=SC2086
      row "$tool" "$sc" "$kind" "$i" "$w" "$k" "" "" $box
    done
    tools=("${tools[@]:1}" "${tools[0]}")
  done
  [ "$BYTES" = 1 ] || continue
  for tool in tablediff reladiff; do
    start_proxy pa "$PA_PORT" "$A_PORT"
    start_proxy pb "$PB_PORT" "$B_PORT"
    read -r w box < <(timed "$tool" "$sc" "$PA_PORT" "$PB_PORT")
    k=$(check "$tool" "$sc")
    read -r ba ca < <(stop_proxy pa)
    read -r bb cb < <(stop_proxy pb)
    # shellcheck disable=SC2086
    row "$tool" "$sc" bytes 1 "$w" "$k" "$((ba + bb))" "$((ca + cb))" $box
  done
done
echo "done $(date +%T)"
