#!/usr/bin/env bash
# Old (02bd273) vs new (encode-speedup) tablediff, interleaved, order flips each run.
# Run 0 is the warm-up. Every run's keys are checked against the planted rows.
# Columns: binary scenario run wall_ms keys mono_ms load1
# Needs the bench/setup.sh tables from #7 on A_URL and B_URL.
#   OLD=./td-old NEW=./td-new A_URL=... B_URL=... SCENARIOS="nodiff dense" RUNS=3 bench/encoding.sh
set -euo pipefail
: "${OLD:?}" "${NEW:?}"
A=${A_URL:?} B=${B_URL:?}
OUT=${OUT:-bench/results/encoding-timings.tsv}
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

