#!/usr/bin/env bash
# Times tablediff and reladiff on the bench/setup.sh tables. One warm-up run
# per tool and scenario (logged as run 0, left out of the summary), then RUNS
# timed runs. The tools alternate run by run, and which one goes first flips
# each run, so drift on a shared box hits both alike. Every run's set of
# differing keys must equal the planted set, or the script stops. Appends to
# $OUT:
#   tool  scenario  run  wall_ms  differing_keys  mono_ms  load1
# mono_ms is the same interval on the monotonic clock. The box this ran on
# gets paused and then steps its wall clock forward; a run where wall_ms and
# mono_ms disagree by more than a second spans one of those steps. load1 is
# the 1-minute load average when the run started.
#
#   A_URL=... B_URL=... TABLEDIFF=./tablediff RELADIFF=reladiff bench/run.sh
# TOOLS picks the tools (default both); TDFLAGS adds tablediff flags, for
# diagnostic runs such as TDFLAGS="-factor 32 -leaf 16384".
set -euo pipefail
: "${A_URL:?}" "${B_URL:?}" "${TABLEDIFF:?}" "${RELADIFF:?}"
RUNS=${RUNS:-5}
SCENARIOS=${SCENARIOS:-"nodiff gap dense"}
OUT=${OUT:-bench/results/raw.tsv}
THREADS=${THREADS:-8}
TOOLS=${TOOLS:-"tablediff reladiff"}
TDFLAGS=${TDFLAGS:-}
mkdir -p "$(dirname "$OUT")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# reladiff only accepts the postgresql:// scheme.
RA=${A_URL/#postgres:/postgresql:}
RB=${B_URL/#postgres:/postgresql:}

ms() { echo $(( $(date +%s%N) / 1000000 )); }
mono() { awk '{ printf "%d", $1 * 1000 }' /proc/uptime; }

# The rows setup.sh changed on B, as sorted ids. Same predicates as setup.sh.
planted() { # scenario -> file
  local where
  case $1 in
  nodiff) where=false ;;
  gap) where="id % 10000 = 3" ;;
  dense) where="id % 100 = 7" ;;
  esac
  psql "$A_URL" -qXAt -c "SELECT id FROM bench_$1 WHERE $where" | sort > "$tmp/planted"
}

run_tablediff() { # scenario -> writes sorted keys to $tmp/keys
  # shellcheck disable=SC2086 # TDFLAGS is a list of flags
  "$TABLEDIFF" -table "bench_$1" -workers "$THREADS" $TDFLAGS "$A_URL" "$B_URL" > "$tmp/out" 2> "$tmp/err" || [ $? -eq 1 ]
  cut -d' ' -f2 "$tmp/out" | sort > "$tmp/keys"
}

run_reladiff() {
  # PGTZ=UTC: reladiff sets TIME ZONE on one pooled connection only, so on a
  # server whose TimeZone is not UTC its other threads render timestamptz
  # differently and report false differences (see bench/RESULTS.md).
  # COLUMNS stops its console output from wrapping rows over two lines.
  PGTZ=UTC COLUMNS=100000 "$RELADIFF" "$RA" "bench_$1" "$RB" "bench_$1" -k id \
    -c account -c amount -c ts -c status -c note --threads "$THREADS" > "$tmp/out" 2> "$tmp/err"
  # A changed row prints as a - line and a + line; keep distinct keys.
  grep -oE '^[+-] -?[0-9]+' "$tmp/out" | cut -c3- | sort -u > "$tmp/keys" || true
}

timed() { # tool scenario -> prints "wall_ms mono_ms load1"
  local load w0 m0
  load=$(cut -d' ' -f1 /proc/loadavg)
  w0=$(ms) m0=$(mono)
  "run_$1" "$2"
  echo "$(($(ms) - w0)) $(($(mono) - m0)) $load"
}

check() { # tool scenario -> prints key count, or stops the run
  if ! cmp -s "$tmp/keys" "$tmp/planted"; then
    echo "$1 on $2: differing keys don't match the planted rows:" >&2
    diff "$tmp/planted" "$tmp/keys" | head >&2
    exit 1
  fi
  wc -l < "$tmp/keys"
}

for sc in $SCENARIOS; do
  planted "$sc"
  for i in $(seq 0 "$RUNS"); do
    order=$TOOLS
    [ $((i % 2)) -eq 0 ] || order=$(echo "$TOOLS" | awk '{ for (j = NF; j > 0; j--) printf "%s ", $j }')
    for tool in $order; do
      read -r w m load < <(timed "$tool" "$sc")
      k=$(check "$tool" "$sc")
      printf "%s\t%s\t%s\t%s\t%s\t%s\t%s\n" "$tool" "$sc" "$i" "$w" "$k" "$m" "$load" | tee -a "$OUT"
    done
  done
done
