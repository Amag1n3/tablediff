#!/bin/sh
# Summary of bench/results/reladiff-rerun.tsv: medians (min–max) of timed runs,
# ratio of medians td/rd from the unrounded millisecond medians, week-2 target,
# bytes from the bytes runs. Run 0 (warmup) excluded.
# Prints the published table in bench/RESULTS.md, and nothing else.
set -eu
export LC_ALL=C
IN=${1:-bench/results/reladiff-rerun.tsv}

# Bytes: decimal KB below 1 MB, decimal MB from 1 MB, one decimal, thousands
# separators, as in the #8 tables.
awk -F'\t' '
  NR == 1 { next }
  $3 == "time" { w[$2 SUBSEP $1] = w[$2 SUBSEP $1] " " $5 }
  $3 == "bytes" { b[$2 SUBSEP $1] = $7 }

  function median(list,   a, n, i, j, x) {
    n = split(list, a, " ")
    for (i = 2; i <= n; i++) { x = a[i]; for (j = i - 1; j >= 1 && a[j] + 0 > x + 0; j--) a[j + 1] = a[j]; a[j + 1] = x }
    return (n % 2) ? a[(n + 1) / 2] : (a[n / 2] + a[n / 2 + 1]) / 2
  }
  function minmax(list,   a, n, i) {
    n = split(list, a, " ")
    for (i = 1; i <= n; i++) if (i == 1 || a[i] + 0 < lo + 0) lo = a[i]
    for (i = 1; i <= n; i++) if (i == 1 || a[i] + 0 > hi + 0) hi = a[i]
    return sprintf("%.1f\342\200\223%.1f", lo / 1000, hi / 1000)
  }
  function commas(s,   out, n) {
    n = length(s)
    while (n > 3) { out = "," substr(s, n - 2, 3) out; s = substr(s, 1, n - 3); n -= 3 }
    return s out
  }
  function bytes(x,   s, dot) {
    if (x + 0 < 1000000) return sprintf("%.1f KB", x / 1000)
    s = sprintf("%.1f", x / 1000000)
    dot = index(s, ".")
    return commas(substr(s, 1, dot - 1)) substr(s, dot) " MB"
  }

  END {
    print "| scenario | tablediff median (min\342\200\223max) | reladiff median (min\342\200\223max) | ratio td/rd | target | verdict | tablediff bytes | reladiff bytes |"
    print "|---|---|---|---|---|---|---|---|"
    order = "dense nodiff gap"
    label["dense"] = "dense: 100,000 changed rows (1%)"
    label["nodiff"] = "no diff"
    label["gap"] = "big ID gap: 10^12 jump, 1,000 changed rows"
    for (i = 1; i <= split(order, scs, " "); i++) {
      sc = scs[i]
      tk = sc SUBSEP "tablediff"; rk = sc SUBSEP "reladiff"
      t = median(w[tk]); r = median(w[rk])
      ratio = t / r
      if (sc == "dense") { target = "td \342\211\244 0.95 \303\227 rd"; lim = 0.95 }
      else if (sc == "nodiff") { target = "td \342\211\244 1.2 \303\227 rd"; lim = 1.2 }
      else { target = "none set"; lim = "" }
      if (lim == "") v = (ratio < 1) ? "tablediff faster" : "reladiff faster"
      else v = (ratio <= lim) ? "**PASS**" : "**FAIL**"
      printf "| %s | %.1f s (%s) | %.1f s (%s) | %.3f | %s | %s | %s | %s |\n", \
        label[sc], t / 1000, minmax(w[tk]), r / 1000, minmax(w[rk]), ratio, target, v, bytes(b[tk]), bytes(b[rk])
    }
  }
' "$IN"
