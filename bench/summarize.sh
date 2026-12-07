#!/usr/bin/env bash
# Median and spread per tool and scenario from run.sh output (wall_ms in
# column 4). Prints a markdown table.
set -euo pipefail
IN=${1:-bench/results/raw.tsv}
echo "| scenario | tool | runs | median s | min s | max s | differing keys |"
echo "|---|---|---|---|---|---|---|"
for sc in $(cut -f2 "$IN" | awk '!seen[$0]++'); do
  for tool in $(cut -f1 "$IN" | awk '!seen[$0]++'); do
    awk -F'\t' -v t="$tool" -v s="$sc" '$1==t && $2==s {print $4, $5}' "$IN" | sort -n | awk -v t="$tool" -v s="$sc" '
      { w[NR]=$1; k[$2]=1 }
      END {
        if (NR == 0) exit
        med = (NR % 2) ? w[(NR+1)/2] : (w[NR/2] + w[NR/2+1]) / 2
        keys = ""; for (x in k) keys = keys (keys == "" ? "" : ",") x
        printf "| %s | %s | %d | %.1f | %.1f | %.1f | %s |\n", s, t, NR, med/1000, w[1]/1000, w[NR]/1000, keys
      }'
  done
done
