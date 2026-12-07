#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
BASE_DIR="${BENCH_BASE_DIR:-/dev/shm/tidb-bench}"
PROXY_BIN="${PROXY_BIN:-$REPO_DIR/bin/benchproxy}"

WORKLOAD="${WORKLOAD:-oltp_point_select}"
TABLES="${TABLES:-4}"
TABLE_SIZE="${TABLE_SIZE:-50000}"
THREADS="${THREADS:-4}"
BLOCKS="${BLOCKS:-10}"
TARGET_CLEAN_BLOCKS="${TARGET_CLEAN_BLOCKS:-0}"
MAX_BLOCKS="${MAX_BLOCKS:-60}"
WARMUP="${WARMUP:-1s}"
RECORD="${RECORD:-6s}"
DRAIN_TIMEOUT="${DRAIN_TIMEOUT:-15s}"
LISTEN_ADDR="${LISTEN_ADDR:-127.0.0.1:6000}"
ADMIN_ADDR="${ADMIN_ADDR:-127.0.0.1:16080}"
PROXY_CPU="${PROXY_CPU:-10}"
CLIENT_CPU="${CLIENT_CPU:-11}"
BENCH_CPUS="${BENCH_CPUS:-6,7}"
EXT_CPUS="${EXT_CPUS:-0-5,12-17}"
ENABLE_PERF="${ENABLE_PERF:-true}"
SEED="${SEED:-0}"
INIT_SQL_A="${INIT_SQL_A:-}"
INIT_SQL_B="${INIT_SQL_B:-}"
INJECT_DELAY_B="${INJECT_DELAY_B:-0s}"
SKIP_STABILIZE="${SKIP_STABILIZE:-0}"
MAX_EXT_CPU="${MAX_EXT_CPU:-0}"
MAX_RUN_DELAY_NS="${MAX_RUN_DELAY_NS:-0}"
MIN_FREQ_MHZ="${MIN_FREQ_MHZ:-0}"
OUT_DIR="${OUT_DIR:-$REPO_DIR/results/$(date +%Y%m%d_%H%M%S)_${WORKLOAD}}"

PROXY_PID=""
CLIENT_PID=""
cleanup() {
  if [[ -n "$CLIENT_PID" ]] && kill -0 "$CLIENT_PID" 2>/dev/null; then
    kill -TERM "$CLIENT_PID" 2>/dev/null || true
    wait "$CLIENT_PID" 2>/dev/null || true
  fi
  if [[ -n "$PROXY_PID" ]] && kill -0 "$PROXY_PID" 2>/dev/null; then
    kill -TERM "$PROXY_PID" 2>/dev/null || true
    wait "$PROXY_PID" 2>/dev/null || true
  fi
}
trap cleanup INT TERM EXIT

if [[ -d /sys/fs/cgroup/bench.slice/bench-work ]]; then
  SUDO_BIN="/run/wrappers/bin/sudo"
  [[ -x "$SUDO_BIN" ]] || SUDO_BIN="sudo"
  "$SUDO_BIN" -n bash -c "echo $$ > /sys/fs/cgroup/bench.slice/bench-work/cgroup.procs" 2>/dev/null || true
fi

if [[ ! -f "$BASE_DIR/pids/tidb-a.pid" || ! -f "$BASE_DIR/pids/tidb-b.pid" ]]; then
  echo "ERROR: Cluster is not running. Run scripts/cluster.sh start first." >&2
  exit 1
fi
PID_A="$(cat "$BASE_DIR/pids/tidb-a.pid")"
PID_B="$(cat "$BASE_DIR/pids/tidb-b.pid")"

# Prepare sysbench tables if sbtest1 does not exist yet.
HAS_TBL=$(mysql -h 127.0.0.1 -P 4001 -u root -N -B -e "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='sbtest' AND table_name='sbtest1';" 2>/dev/null || echo 0)
if [[ "$HAS_TBL" -eq 0 ]]; then
  echo "[run] Preparing sysbench $WORKLOAD (tables=$TABLES, table_size=$TABLE_SIZE)..."
  mysql -h 127.0.0.1 -P 4001 -u root -e "CREATE DATABASE IF NOT EXISTS sbtest;"
  taskset -c "$CLIENT_CPU" sysbench "$WORKLOAD" \
    --mysql-host=127.0.0.1 --mysql-port=4001 --mysql-user=root --mysql-db=sbtest \
    --tables="$TABLES" --table-size="$TABLE_SIZE" --threads="$THREADS" prepare
  "$SCRIPT_DIR/cluster.sh" stabilize
elif [[ "$SKIP_STABILIZE" -eq 0 ]]; then
  "$SCRIPT_DIR/cluster.sh" stabilize
fi

mkdir -p "$OUT_DIR"
LISTEN_PORT="${LISTEN_ADDR##*:}"
ADMIN_PORT="${ADMIN_ADDR##*:}"

echo "[run] Starting benchproxy (blocks=$BLOCKS, target_clean=$TARGET_CLEAN_BLOCKS, warmup=$WARMUP, record=$RECORD, out=$OUT_DIR)"
taskset -c "$PROXY_CPU" "$PROXY_BIN" serve \
  --listen="$LISTEN_ADDR" \
  --admin-addr="$ADMIN_ADDR" \
  --backend-a="127.0.0.1:4001" \
  --backend-b="127.0.0.1:4002" \
  --tidb-a-pid="$PID_A" \
  --tidb-b-pid="$PID_B" \
  --bench-cpus="$BENCH_CPUS" \
  --ext-cpus="$EXT_CPUS" \
  --enable-perf="$ENABLE_PERF" \
  --blocks="$BLOCKS" \
  --target-clean-blocks="$TARGET_CLEAN_BLOCKS" \
  --max-blocks="$MAX_BLOCKS" \
  --warmup="$WARMUP" \
  --record="$RECORD" \
  --drain-timeout="$DRAIN_TIMEOUT" \
  --seed="$SEED" \
  --init-sql-a="$INIT_SQL_A" \
  --init-sql-b="$INIT_SQL_B" \
  --inject-delay-b="$INJECT_DELAY_B" \
  --max-ext-cpu="$MAX_EXT_CPU" \
  --max-run-delay-ns="$MAX_RUN_DELAY_NS" \
  --min-freq-mhz="$MIN_FREQ_MHZ" \
  --exit-on-done=false \
  --out-dir="$OUT_DIR" \
  >"$OUT_DIR/proxy.log" 2>&1 &
PROXY_PID=$!

for _ in $(seq 1 100); do
  if (echo > "/dev/tcp/127.0.0.1/$LISTEN_PORT") >/dev/null 2>&1 && (echo > "/dev/tcp/127.0.0.1/$ADMIN_PORT") >/dev/null 2>&1; then
    break
  fi
  sleep 0.1
done

echo "[run] Starting sysbench ($WORKLOAD, threads=$THREADS) -> $LISTEN_ADDR"
taskset -c "$CLIENT_CPU" sysbench "$WORKLOAD" \
  --mysql-host=127.0.0.1 --mysql-port="$LISTEN_PORT" \
  --mysql-user=root --mysql-db=sbtest \
  --tables="$TABLES" --table-size="$TABLE_SIZE" \
  --threads="$THREADS" --time=3600 --report-interval=0 \
  --db-ps-mode=auto \
  run >"$OUT_DIR/sysbench.log" 2>&1 &
CLIENT_PID=$!

while kill -0 "$PROXY_PID" 2>/dev/null; do
  if ! kill -0 "$CLIENT_PID" 2>/dev/null; then
    wait "$CLIENT_PID" || {
      echo "ERROR: sysbench exited unexpectedly! Log:" >&2
      cat "$OUT_DIR/sysbench.log" >&2
      exit 1
    }
    break
  fi
  if grep -q '"done":true' < <(curl -fsS "http://127.0.0.1:${ADMIN_PORT}/status" 2>/dev/null || true); then
    break
  fi
  sleep 0.5
done

# Stop sysbench cleanly BEFORE shutting down benchproxy so sysbench sees zero lost connections.
if [[ -n "$CLIENT_PID" ]] && kill -0 "$CLIENT_PID" 2>/dev/null; then
  kill -TERM "$CLIENT_PID" 2>/dev/null || true
  wait "$CLIENT_PID" 2>/dev/null || true
fi
CLIENT_PID=""

if [[ -n "$PROXY_PID" ]] && kill -0 "$PROXY_PID" 2>/dev/null; then
  kill -TERM "$PROXY_PID" 2>/dev/null || true
  wait "$PROXY_PID" 2>/dev/null || true
fi
PROXY_PID=""

echo "[run] Analyzing results in $OUT_DIR..."
"$PROXY_BIN" analyze \
  --dir="$OUT_DIR" \
  --max-ext-cpu="$MAX_EXT_CPU" \
  --max-run-delay-ns="$MAX_RUN_DELAY_NS" \
  --min-freq-mhz="$MIN_FREQ_MHZ" \
  --json-out="$OUT_DIR/report.json" \
  --md-out="$OUT_DIR/report.md"
