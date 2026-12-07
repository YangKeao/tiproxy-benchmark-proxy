#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
PROXY_BIN="${PROXY_BIN:-$REPO_DIR/bin/benchproxy}"

RUNS="${RUNS:-5}"
NOISE="${NOISE:-1}"
OUT_ROOT="${OUT_ROOT:-$REPO_DIR/results/aa_$(date +%Y%m%d_%H%M%S)}"
BLOCKS="${BLOCKS:-8}"
WARMUP="${WARMUP:-1s}"
RECORD="${RECORD:-4s}"

NOISE_PID=""
cleanup() {
  if [[ -n "$NOISE_PID" ]] && kill -0 "$NOISE_PID" 2>/dev/null; then
    kill -TERM "$NOISE_PID" 2>/dev/null || true
    wait "$NOISE_PID" 2>/dev/null || true
  fi
}
trap cleanup INT TERM EXIT

mkdir -p "$OUT_ROOT"

if [[ "$NOISE" -eq 1 ]]; then
  "$SCRIPT_DIR/noise_injector.sh" >"$OUT_ROOT/noise.log" 2>&1 &
  NOISE_PID=$!
fi

for i in $(seq 1 "$RUNS"); do
  echo "========================================"
  echo "[calibrate] A/A Run $i / $RUNS"
  echo "========================================"
  OUT_DIR="$OUT_ROOT/run_${i}" \
  BLOCKS="$BLOCKS" \
  WARMUP="$WARMUP" \
  RECORD="$RECORD" \
  SEED="$((1000 + i))" \
  "$SCRIPT_DIR/run_sysbench_ab.sh"
done

cleanup
NOISE_PID=""

echo "========================================"
echo "[calibrate] Aggregate A/A Report"
echo "========================================"
"$PROXY_BIN" calibrate-aa \
  --inputs="$OUT_ROOT/run_*/report.json" \
  --json-out="$OUT_ROOT/calibration.json"
