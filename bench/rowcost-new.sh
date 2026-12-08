#!/usr/bin/env bash
# The rows in results/encoding-rowcost.tsv: #7's bench/rowcost.sh (not on
# main yet) with fa539da's row hash for bench_nodiff added as tablediff-new.
#   A_URL=... OUT=/tmp/rowcost.tsv bench/rowcost-new.sh path/to/rowcost.sh
#   bench/medians.sh /tmp/rowcost.tsv   (after adding the header: expression run wall_ms load1)
set -euo pipefail
: "${1:?usage: bench/rowcost-new.sh path/to/rowcost.sh}"
export EXTRA_NAME=tablediff-new
export EXTRA_EXPR="bit_xor(hashtextextended((coalesce(account::text,'~') || ',' || coalesce(trim_scale(amount)::text,'~') || ',' || coalesce(id::text,'~') || ',' || coalesce(octet_length(note::text) || ':' || note::text,'~') || ',' || coalesce(octet_length(status::text) || ':' || status::text,'~') || ',' || coalesce(extract(epoch FROM ts)::text,'~')) COLLATE \"C\", 0))"
exec "$1"
