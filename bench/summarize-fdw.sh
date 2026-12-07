#!/usr/bin/env bash
# Median wall time (min–max) and bytes per tool and scenario from fdw.sh
# output. Prints a markdown table.
set -euo pipefail
IN=${1:-bench/results/fdw.tsv}
echo "| scenario | tool | timed runs | median s (min–max) | bytes moved | differing keys |"
echo "|---|---|---|---|---|---|"
for sc in $(cut -f2 "$IN" | awk '!seen[$0]++'); do
  for tool in $(cut -f1 "$IN" | awk '!seen[$0]++'); do
    bytes=$(awk -F'\t' -v t="$tool" -v s="$sc" '$1==t && $2==s && $3=="bytes" {print $7}' "$IN")
    awk -F'\t' -v t="$tool" -v s="$sc" '$1==t && $2==s && $3=="time" {print $5, $6}' "$IN" | sort -n |
      awk -v t="$tool" -v s="$sc" -v b="$bytes" '
        { w[NR]=$1; k[$2]=1 }
        END {
          if (NR == 0) exit
          med = (NR % 2) ? w[(NR+1)/2] : (w[NR/2] + w[NR/2+1]) / 2
          keys = ""; for (x in k) keys = keys (keys == "" ? "" : ",") x
          printf "| %s | %s | %d | %.1f (%.1f–%.1f) | %s | %s |\n", s, t, NR, med/1000, w[1]/1000, w[NR]/1000, b, keys
        }'
  done
done
