#!/usr/bin/env bash
set -euo pipefail

# Non-stationary background CPU/cache/memory noise generator pinned to CCD0 (user cores).

NOISE_CPUS="${NOISE_CPUS:-0-5,12-17}"
WORKERS="${WORKERS:-4}"
MIN_SLEEP="${MIN_SLEEP:-3}"
MAX_SLEEP="${MAX_SLEEP:-8}"
MIN_BURST="${MIN_BURST:-3}"
MAX_BURST="${MAX_BURST:-8}"

CHILD_PID=""
cleanup() {
  if [[ -n "$CHILD_PID" ]] && kill -0 "$CHILD_PID" 2>/dev/null; then
    kill -TERM "$CHILD_PID" 2>/dev/null || true
    wait "$CHILD_PID" 2>/dev/null || true
  fi
  exit 0
}
trap cleanup INT TERM EXIT

rand_between() {
  local lo="$1" hi="$2"
  echo $(( lo + RANDOM % (hi - lo + 1) ))
}

echo "[noise] Starting non-stationary CCD0 stress-ng bursts on CPUs=$NOISE_CPUS (workers=$WORKERS)"
while true; do
  s="$(rand_between "$MIN_SLEEP" "$MAX_SLEEP")"
  sleep "$s" &
  CHILD_PID=$!
  wait "$CHILD_PID" || true
  CHILD_PID=""

  d="$(rand_between "$MIN_BURST" "$MAX_BURST")"
  echo "[noise] Bursting for ${d}s on CPUs=$NOISE_CPUS"
  taskset -c "$NOISE_CPUS" stress-ng --cpu "$WORKERS" --vm 2 --vm-bytes 512M --timeout "${d}s" --quiet &
  CHILD_PID=$!
  wait "$CHILD_PID" || true
  CHILD_PID=""
done
