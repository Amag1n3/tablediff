#!/usr/bin/env bash
# Summary of enc9-rd.tsv: medians (min–max) of timed runs, ratio of medians
# td/rd, week-2 target, bytes from the bytes runs. Run 0 (warmup) excluded.
set -euo pipefail
IN=${1:-bench/results/reladiff-rerun.tsv}
med() { awk -F'\t' -v t="$1" -v s="$2" '$1==t && $2==s && $3=="time" {print $5}' "$IN" | sort -n |
  awk '{ w[NR]=$1 } END { m = (NR % 2) ? w[(NR+1)/2] : (w[NR/2] + w[NR/2+1]) / 2; printf "%.1f %.1f %.1f %d %.10g\n", m/1000, w[1]/1000, w[NR]/1000, NR, m }'; }
byt() { awk -F'\t' -v t="$1" -v s="$2" '$1==t && $2==s && $3=="bytes" {print $7, $8}' "$IN"; }
echo "| scenario | tablediff median (min–max) | reladiff median (min–max) | ratio td/rd | target | verdict | td bytes (conns) | rd bytes (conns) | bytes td/rd |"
echo "|---|---|---|---|---|---|---|---|---|"
for sc in nodiff gap dense; do
  read -r t tmin tmax tn tms < <(med tablediff "$sc")
  read -r r rmin rmax rn rms < <(med reladiff "$sc")
  read -r tb tc < <(byt tablediff "$sc")
  read -r rb rc < <(byt reladiff "$sc")
  target=none; case $sc in dense) target=0.95;; nodiff) target=1.2;; esac
  awk -v sc="$sc" -v t="$t" -v tr="$tmin–$tmax" -v r="$r" -v rr="$rmin–$rmax" -v target="$target" \
      -v tb="$tb" -v tc="$tc" -v rb="$rb" -v rc="$rc" -v tms="$tms" -v rms="$rms" 'BEGIN {
    ratio = tms / rms
    if (target == "none") v = "no target"
    else v = (ratio <= target + 0) ? "**PASS**" : "**FAIL**"
    printf "| %s | %.1f s (%s) | %.1f s (%s) | %.3f | %s | %s | %s (%s) | %s (%s) | %.3g |\n", sc, t, tr, r, rr, ratio, target, v, tb, tc, rb, rc, tb/rb }'
done
echo
echo "Per-run pairs (run index: td / rd s, ratio):"
for sc in nodiff gap dense; do
  awk -F'\t' -v s="$sc" '$2==s && ($3=="time" || $3=="warmup") { v[$4 SUBSEP $1] = $5 }
    END { for (i = 0; i <= 9; i++) { a = v[i SUBSEP "tablediff"]; b = v[i SUBSEP "reladiff"]; if (a && b) printf "%s%s %d: %.1f / %.1f (%.2f)", (n++ ? "; " : s ": "), (i ? "" : "warm "), i, a/1000, b/1000, a/b } print "" }' "$IN"
done
echo
pauses=$(awk -F'\t' 'NR > 1 && ($5 - $10 > 1000 || $10 - $5 > 1000)' "$IN" | wc -l)
echo "Runs where wall and monotonic time differ by more than 1 s: $pauses."
echo "load1 range over all runs: $(awk -F'\t' 'NR>1 {print $11}' "$IN" | sort -n | sed -n '1p;$p' | paste -sd'–')"
