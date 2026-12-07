#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

MODE="${MODE:?MODE must be seq or tiproxy}"
REGIME="${REGIME:?REGIME must be quiet or burst}"
TRIALS="${TRIALS:-4}"
OUT_ROOT="${OUT_ROOT:?OUT_ROOT must be set}"
IN_BENCH_CGROUP="${IN_BENCH_CGROUP:-0}"

TABLES="${TABLES:-4}"
TABLE_SIZE="${TABLE_SIZE:-50000}"
THREADS="${THREADS:-4}"
CLIENT_CPU="${CLIENT_CPU:-11}"

# Paired onset schedule (in seconds from trial start) for 12s burst over a 36s trial.
ONSETS=(2 6 11 15 19)

SUDO_BIN="/run/wrappers/bin/sudo"
[[ -x "$SUDO_BIN" ]] || SUDO_BIN="$(command -v sudo)"

mkdir -p "$OUT_ROOT"

BURST_PID=""
cleanup_burst() {
  if [[ -n "$BURST_PID" ]] && kill -0 "$BURST_PID" 2>/dev/null; then
    pkill -P "$BURST_PID" 2>/dev/null || true
    kill -TERM "$BURST_PID" 2>/dev/null || true
    wait "$BURST_PID" 2>/dev/null || true
  fi
  BURST_PID=""
}
trap cleanup_burst INT TERM EXIT

run_seq_side() {
  local port="$1" log_file="$2"
  if [[ "$IN_BENCH_CGROUP" -eq 1 && -d /sys/fs/cgroup/bench.slice/bench-work ]]; then
    (
      "$SUDO_BIN" -n bash -c "echo $BASHPID > /sys/fs/cgroup/bench.slice/bench-work/cgroup.procs" 2>/dev/null || true
      exec taskset -c "$CLIENT_CPU" sysbench oltp_point_select \
        --mysql-host=127.0.0.1 --mysql-port="$port" \
        --mysql-user=root --mysql-db=sbtest \
        --tables="$TABLES" --table-size="$TABLE_SIZE" \
        --threads="$THREADS" --time=18 --report-interval=1 \
        --db-ps-mode=auto run
    ) >"$log_file" 2>&1
  else
    taskset -c "$CLIENT_CPU" sysbench oltp_point_select \
      --mysql-host=127.0.0.1 --mysql-port="$port" \
      --mysql-user=root --mysql-db=sbtest \
      --tables="$TABLES" --table-size="$TABLE_SIZE" \
      --threads="$THREADS" --time=18 --report-interval=1 \
      --db-ps-mode=auto run >"$log_file" 2>&1
  fi
}

for i in $(seq 1 "$TRIALS"); do
  trial_dir="$OUT_ROOT/trial_${i}"
  mkdir -p "$trial_dir"
  echo "=== Cell $(basename "$OUT_ROOT") | Trial $i/$TRIALS | mode=$MODE regime=$REGIME cgroup=$IN_BENCH_CGROUP ==="

  if [[ "$REGIME" == "burst" ]]; then
    idx=$(( (i - 1) % ${#ONSETS[@]} ))
    onset="${ONSETS[$idx]}"
    echo "[burst] Scheduling 12s unpinned 12-CPU stress-ng burst at t+${onset}s in outer user.slice"
    (
      sleep "$onset"
      stress-ng --cpu 12 --vm 2 --vm-bytes 512M --timeout 12s --quiet &
      sp=$!
      sleep 0.5
      if kill -0 "$sp" 2>/dev/null; then
        echo "[burst] active cgroup=$(cat /proc/$sp/cgroup 2>/dev/null || echo '?') $(grep Cpus_allowed_list /proc/$sp/status 2>/dev/null || echo '?')" >>"$trial_dir/burst_check.log"
      fi
      wait "$sp" 2>/dev/null || true
    ) &
    BURST_PID=$!
  fi

  if [[ "$MODE" == "seq" ]]; then
    if (( i % 2 == 1 )); then
      echo "AB" >"$trial_dir/order.txt"
      run_seq_side 4001 "$trial_dir/a.log"
      run_seq_side 4002 "$trial_dir/b.log"
    else
      echo "BA" >"$trial_dir/order.txt"
      run_seq_side 4002 "$trial_dir/b.log"
      run_seq_side 4001 "$trial_dir/a.log"
    fi
  elif [[ "$MODE" == "tiproxy" ]]; then
    SKIP_STABILIZE=1 \
    BLOCKS=6 WARMUP=800ms RECORD=2200ms \
    TABLES="$TABLES" TABLE_SIZE="$TABLE_SIZE" THREADS="$THREADS" \
    SEED="$((2000 + i))" \
    OUT_DIR="$trial_dir" \
    "$SCRIPT_DIR/run_sysbench_ab.sh" >/dev/null
  else
    echo "ERROR: unknown MODE=$MODE" >&2
    exit 2
  fi

  cleanup_burst
done
