#!/usr/bin/env bash
set -euo pipefail

/usr/local/bin/sounder-worker "$@" &
worker_pid=$!

/dockerstartup/kasm_default_profile.sh
/dockerstartup/vnc_startup.sh --wait &
kasm_pid=$!

shutdown() {
  kill -TERM "$worker_pid" "$kasm_pid" 2>/dev/null || true
  wait "$worker_pid" 2>/dev/null || true
  wait "$kasm_pid" 2>/dev/null || true
}
trap shutdown TERM INT

set +e
wait -n "$worker_pid" "$kasm_pid"
status=$?
set -e
shutdown
exit "$status"
