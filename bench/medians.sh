#!/usr/bin/env bash
# Median wall_ms per group in a results TSV with a header line. A group is
# the columns left of "run"; run 0 is a warm-up and is skipped.
#   bench/medians.sh bench/results/encoding-timings.tsv
set -euo pipefail
awk -F'\t' -v OFS='\t' '
NR == 1 { for (i = 1; i <= NF; i++) col[$i] = i; next }
$col["run"] != 0 {
  k = $1; for (i = 2; i < col["run"]; i++) k = k " " $i
  print k, $col["wall_ms"]
}' "$1" | sort -t$'\t' -k1,1 -k2,2n | awk -F'\t' '
function flush() { if (n) printf "%s\t%.1f s\t(n=%d)\n", k, (n % 2 ? a[(n + 1) / 2] : (a[n / 2] + a[n / 2 + 1]) / 2) / 1000, n }
$1 != k { flush(); k = $1; n = 0 }
{ a[++n] = $2 }
END { flush() }'
