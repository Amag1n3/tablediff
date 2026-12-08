#!/usr/bin/env bash
# Old (02bd273) vs new (fa539da) tablediff, interleaved, order flips each run.
# Run 0 is the warm-up. Every run's keys are checked against the planted rows.
# Writes a fresh TSV with a header line and refuses to overwrite one.
#
# Depends on #7, which is not on main yet: servers.sh and setup.sh are there.
# From a checkout of #7's branch (bench-reladiff):
#   PGBIN=/path/to/postgres/bin DIR=/tmp/tablediff-bench bench/servers.sh
#   A_URL=postgres://postgres@127.0.0.1:5480/postgres B_URL=postgres://postgres@127.0.0.1:5481/postgres bench/setup.sh
# Then from this repo:
#   git checkout 02bd273 && go build -o td-old .
#   git checkout fa539da && go build -o td-new .
#   OLD=./td-old NEW=./td-new A_URL=... B_URL=... SCENARIOS="nodiff dense" RUNS=3 bench/encoding.sh
#   bench/medians.sh <the file it names>
set -euo pipefail
: "${OLD:?}" "${NEW:?}" "${SCENARIOS:?}" "${RUNS:?}"
A=${A_URL:?} B=${B_URL:?}
OUT=${OUT:-bench/results/encoding-timings-$(date +%Y%m%d-%H%M%S).tsv}
[ ! -e "$OUT" ] || { echo "$OUT exists; not appending to it" >&2; exit 1; }
printf "binary\tscenario\trun\twall_ms\tkeys\tmono_ms\tload1\n" > "$OUT"
echo "writing $OUT" >&2
tmp=$(mktemp -d)
ms() { echo $(( $(date +%s%N) / 1000000 )); }
mono() { awk '{ printf "%d", $1 * 1000 }' /proc/uptime; }
for sc in $SCENARIOS; do
  case $sc in nodiff) w=false;; dense) w="id % 100 = 7";; gap) w="id % 10000 = 3";; esac
  psql "$A" -qXAt -c "SELECT id FROM bench_$sc WHERE $w" | sort > "$tmp/planted"
  for i in $(seq 0 "$RUNS"); do
    order="old new"; [ $((i % 2)) -eq 0 ] || order="new old"
    for v in $order; do
      bin=$OLD; [ $v = old ] || bin=$NEW
      load=$(cut -d' ' -f1 /proc/loadavg); w0=$(ms); m0=$(mono)
      "$bin" -table "bench_$sc" -workers 8 "$A" "$B" > "$tmp/out" 2>/dev/null || [ $? -eq 1 ]
      wall=$(($(ms)-w0)); mn=$(($(mono)-m0))
      cut -d' ' -f2 "$tmp/out" | sort > "$tmp/keys"
      cmp -s "$tmp/keys" "$tmp/planted" || { echo "MISMATCH $v $sc" >&2; exit 1; }
      printf "%s\t%s\t%s\t%s\t%s\t%s\t%s\n" "$v" "$sc" "$i" "$wall" "$(wc -l < "$tmp/keys")" "$mn" "$load" | tee -a "$OUT"
    done
  done
done

