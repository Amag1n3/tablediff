#!/usr/bin/env bash
# Builds the three 10M-row benchmark tables on both servers. Deterministic:
# every value is a function of the row number, so reruns build the same data.
#
#   A_URL=postgres://postgres@127.0.0.1:5480/postgres B_URL=postgres://postgres@127.0.0.1:5481/postgres bench/setup.sh
set -euo pipefail
: "${A_URL:?}" "${B_URL:?}"
ROWS=${ROWS:-10000000}
HALF=$((ROWS / 2))

cols="id bigint, account int, amount numeric(18,2), ts timestamptz, status text, note text"
# id_expr turns the row number g into an id; bench_gap jumps by 10^12 halfway.
build() { # table id_expr
  psql "$A_URL" -qX -v ON_ERROR_STOP=1 <<SQL
DROP TABLE IF EXISTS $1;
CREATE TABLE $1 ($cols);
INSERT INTO $1
SELECT $2, (g % 50000)::int, (hashint8(g) % 10000000)::numeric / 100,
       timestamptz '2026-01-01 00:00:00+00' + g * interval '1 second',
       (ARRAY['ok','failed','pending','refunded'])[1 + g % 4], md5(g::text)
FROM generate_series(1, $ROWS) g;
ALTER TABLE $1 ADD PRIMARY KEY (id);
SQL
  psql "$B_URL" -qX -v ON_ERROR_STOP=1 -c "DROP TABLE IF EXISTS $1" -c "CREATE TABLE $1 ($cols)"
  # Binary COPY moves the stored values exactly, independent of either session.
  psql "$A_URL" -qX -c "COPY $1 TO STDOUT (FORMAT binary)" | psql "$B_URL" -qX -v ON_ERROR_STOP=1 -c "COPY $1 FROM STDIN (FORMAT binary)"
  psql "$B_URL" -qX -v ON_ERROR_STOP=1 -c "ALTER TABLE $1 ADD PRIMARY KEY (id)"
}

build bench_nodiff g
build bench_dense g
build bench_gap "CASE WHEN g <= $HALF THEN g ELSE 1000000000000 + g END"

# Plant the differences on the target only.
psql "$B_URL" -qX -v ON_ERROR_STOP=1 <<'SQL'
UPDATE bench_dense SET amount = amount + 0.01 WHERE id % 100 = 7;   -- 1% of rows, spread evenly
UPDATE bench_gap SET status = 'drift' WHERE id % 10000 = 3;          -- 1,000 rows across both halves
SQL
for u in "$A_URL" "$B_URL"; do
  psql "$u" -qX -c "VACUUM ANALYZE bench_nodiff" -c "VACUUM ANALYZE bench_dense" -c "VACUUM ANALYZE bench_gap" -c CHECKPOINT
done
echo "setup done: $ROWS rows per table"
