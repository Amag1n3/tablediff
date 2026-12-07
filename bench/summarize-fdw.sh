#!/usr/bin/env bash
# Tables for FDW.md from fdw.sh output: medians (min–max) of the timed runs,
# ratios against both fdw baselines, bytes and connections from the bytes
# runs, and what the measured bytes would add at a few link speeds.
set -euo pipefail
IN=${1:-bench/results/fdw.tsv}

stats() { # tool scenario -> "median min max" in seconds
  awk -F'\t' -v t="$1" -v s="$2" '$1==t && $2==s && $3=="time" {print $5}' "$IN" | sort -n |
    awk '{ w[NR]=$1 } END { if (NR) printf "%.1f %.1f %.1f\n", ((NR % 2) ? w[(NR+1)/2] : (w[NR/2] + w[NR/2+1]) / 2)/1000, w[1]/1000, w[NR]/1000 }'
}
field() { # tool scenario column -> value from the bytes row
  awk -F'\t' -v t="$1" -v s="$2" -v c="$3" '$1==t && $2==s && $3=="bytes" {print $c}' "$IN"
}
scenarios=$(cut -f2 "$IN" | awk '!seen[$0]++')

echo "| scenario | fdw, work_mem 4MB | fdw, work_mem 2GB | tablediff | td / fdw 4MB | td / fdw 2GB | fdw bytes | tablediff bytes | bytes td/fdw | connections fdw / td |"
echo "|---|---|---|---|---|---|---|---|---|---|"
for sc in $scenarios; do
  read -r f fmin fmax < <(stats fdw "$sc")
  read -r g gmin gmax < <(stats fdw-wm "$sc")
  read -r t tmin tmax < <(stats tablediff "$sc")
  fb=$(field fdw "$sc" 7) tb=$(field tablediff "$sc" 7)
  awk -v s="$sc" -v f="$f" -v g="$g" -v t="$t" -v fb="$fb" -v tb="$tb" \
    -v fr="$fmin–$fmax" -v gr="$gmin–$gmax" -v tr="$tmin–$tmax" -v fc="$(field fdw "$sc" 8)" -v tc="$(field tablediff "$sc" 8)" \
    'BEGIN { printf "| %s | %.1f s (%s) | %.1f s (%s) | %.1f s (%s) | %.2f | %.2f | %d | %d | %.3g | %d / %d |\n", s, f, fr, g, gr, t, tr, t/f, t/g, fb, tb, tb/fb, fc, tc }'
done

echo
echo "Bandwidth only, additive: median time plus measured bytes at the link speed. It"
echo "ignores round trips (tablediff makes many small queries; fdw streams), and the"
echo "paths differ: fdw's bytes cross A↔B, tablediff's cross client↔A and client↔B."
echo "The baseline is the faster fdw median."
echo
echo "| scenario | 10 Gbit/s fdw / td | 1 Gbit/s fdw / td | 100 Mbit/s fdw / td | tablediff faster below |"
echo "|---|---|---|---|---|"
for sc in $scenarios; do
  read -r f _ < <(stats fdw "$sc")
  read -r g _ < <(stats fdw-wm "$sc")
  read -r t _ < <(stats tablediff "$sc")
  awk -v s="$sc" -v f="$f" -v g="$g" -v t="$t" -v fb="$(field fdw "$sc" 7)" -v tb="$(field tablediff "$sc" 7)" 'BEGIN {
    if (g < f) f = g
    line = "| " s
    n = split("10e9 1e9 1e8", bw, " ")
    for (i = 1; i <= n; i++) line = line sprintf(" | %.0f s / %.0f s", f + fb*8/bw[i], t + tb*8/bw[i])
    if (t <= f) cross = "always (faster on loopback)"
    else cross = sprintf("%.0f Mbit/s", 8*(fb - tb)/(t - f)/1e6)
    print line " | " cross " |"
  }'
done

echo
pauses=$(awk -F'\t' '$10 != "" && ($5 - $10 > 1000 || $10 - $5 > 1000)' "$IN" | wc -l)
echo "Runs where wall and monotonic time differ by more than 1 s: $pauses."
