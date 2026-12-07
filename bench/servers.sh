#!/usr/bin/env bash
# Creates and starts the two servers the results were measured on, both on
# 127.0.0.1 with trust auth for user postgres:
#   A: locale C,                TimeZone UTC
#   B: ICU en (libc C.utf8),    TimeZone Asia/Kolkata
# B's zone is what makes reladiff need PGTZ=UTC (see RESULTS.md). Settings
# not listed are Postgres defaults. Rerunning starts existing data dirs.
#
#   PGBIN=/path/to/postgres/bin DIR=/tmp/tablediff-bench bench/servers.sh
set -euo pipefail
: "${PGBIN:?}" "${DIR:?}"
A_PORT=${A_PORT:-5480}
B_PORT=${B_PORT:-5481}
mkdir -p "$DIR"

[ -d "$DIR/dataA" ] || "$PGBIN/initdb" -D "$DIR/dataA" -U postgres --auth=trust \
  --encoding=UTF8 --locale=C > "$DIR/initdb-A.log"
[ -d "$DIR/dataB" ] || "$PGBIN/initdb" -D "$DIR/dataB" -U postgres --auth=trust \
  --encoding=UTF8 --locale=C.utf8 --locale-provider=icu --icu-locale=en > "$DIR/initdb-B.log"

# fsync off: both tools only read, and setup.sh is rerunnable.
opts="-k /tmp -c listen_addresses=127.0.0.1 -c fsync=off"
"$PGBIN/pg_ctl" -D "$DIR/dataA" -l "$DIR/A.log" -w -o "-p $A_PORT $opts -c timezone=UTC" start
"$PGBIN/pg_ctl" -D "$DIR/dataB" -l "$DIR/B.log" -w -o "-p $B_PORT $opts -c timezone=Asia/Kolkata" start
