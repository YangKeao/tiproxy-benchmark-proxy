#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"

TIUP_BASE="${TIUP_BASE:-$HOME/.tiup/components}"
PD_BIN="${PD_BIN:-$TIUP_BASE/pd/v8.5.7/pd-server}"
TIKV_BIN="${TIKV_BIN:-$TIUP_BASE/tikv/v8.5.7/tikv-server}"
TIDB_A_BIN="${TIDB_A_BIN:-$TIUP_BASE/tidb/v8.5.7/tidb-server}"
TIDB_B_BIN="${TIDB_B_BIN:-$TIDB_A_BIN}"
PD_CTL="${PD_CTL:-$TIUP_BASE/ctl/v8.5.7/pd-ctl}"
TIKV_CTL="${TIKV_CTL:-$TIUP_BASE/ctl/v8.5.7/tikv-ctl}"
PROXY_BIN="${PROXY_BIN:-$REPO_DIR/bin/benchproxy}"

BASE_DIR="${BENCH_BASE_DIR:-/dev/shm/tidb-bench}"
CERT_DIR="$BASE_DIR/certs"
CONF_DIR="$BASE_DIR/conf"
DATA_DIR="$BASE_DIR/data"
LOG_DIR="$BASE_DIR/logs"
PID_DIR="$BASE_DIR/pids"

# CCD1 physical core layout (SMT siblings 18-23 left idle)
PD_CPUS="${PD_CPUS:-10}"
TIKV_CPUS="${TIKV_CPUS:-8,9}"
TIDB_CPUS="${TIDB_CPUS:-6,7}"
TIDB_GOMAXPROCS="${TIDB_GOMAXPROCS:-2}"
TIDB_GOGC="${TIDB_GOGC:-100}"

PD_PORT="${PD_PORT:-2379}"
PD_PEER_PORT="${PD_PEER_PORT:-2380}"
TIKV_PORT="${TIKV_PORT:-20160}"
TIKV_STATUS_PORT="${TIKV_STATUS_PORT:-20180}"
TIDB_A_PORT="${TIDB_A_PORT:-4001}"
TIDB_A_STATUS="${TIDB_A_STATUS:-10081}"
TIDB_B_PORT="${TIDB_B_PORT:-4002}"
TIDB_B_STATUS="${TIDB_B_STATUS:-10082}"

wait_tcp() {
  local host="$1" port="$2" name="$3" timeout="${4:-30}"
  for _ in $(seq 1 "$((timeout * 5))"); do
    if (echo > "/dev/tcp/$host/$port") >/dev/null 2>&1; then
      return 0
    fi
    sleep 0.2
  done
  echo "ERROR: timed out waiting for $name ($host:$port)" >&2
  return 1
}

write_configs() {
  mkdir -p "$CERT_DIR" "$CONF_DIR" "$DATA_DIR/pd" "$DATA_DIR/tikv" "$BASE_DIR/tmp-a" "$BASE_DIR/tmp-b" "$LOG_DIR" "$PID_DIR"

  if [[ ! -f "$CERT_DIR/session-token.crt" || ! -f "$CERT_DIR/session-token.key" ]]; then
    "$PROXY_BIN" gencert --cert "$CERT_DIR/session-token.crt" --key "$CERT_DIR/session-token.key"
  fi

  cat > "$CONF_DIR/pd.toml" <<EOF
[log]
level = "error"
EOF

  cat > "$CONF_DIR/tikv.toml" <<EOF
[log]
level = "error"

[storage.block-cache]
capacity = "4GiB"
EOF

  for side in a b; do
    cat > "$CONF_DIR/tidb-${side}.toml" <<EOF
[log]
level = "error"

[instance]
slow-threshold = 999999

[security]
session-token-signing-cert = "$CERT_DIR/session-token.crt"
session-token-signing-key = "$CERT_DIR/session-token.key"

[performance]
gogc = $TIDB_GOGC

[tikv-client.copr-cache]
capacity-mb = 0.0
EOF
  done
}

is_running() {
  local pidfile="$1"
  [[ -f "$pidfile" ]] || return 1
  local pid
  pid="$(cat "$pidfile")"
  [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null
}

start_cluster() {
  if [[ -d /sys/fs/cgroup/bench.slice/bench-work ]]; then
    local sudo_bin="/run/wrappers/bin/sudo"
    [[ -x "$sudo_bin" ]] || sudo_bin="sudo"
    if "$sudo_bin" -n bash -c "echo $$ > /sys/fs/cgroup/bench.slice/bench-work/cgroup.procs" 2>/dev/null; then
      echo "[cluster] Entered cgroup /bench.slice/bench-work (cpuset=$(cat /sys/fs/cgroup/bench.slice/bench-work/cpuset.cpus.effective 2>/dev/null || echo '?'))"
    fi
  fi
  write_configs

  if ! is_running "$PID_DIR/pd.pid"; then
    echo "[cluster] Starting PD on CPU $PD_CPUS (:$PD_PORT)"
    taskset -c "$PD_CPUS" "$PD_BIN" \
      --name="pd-bench" \
      --data-dir="$DATA_DIR/pd" \
      --client-urls="http://127.0.0.1:$PD_PORT" \
      --peer-urls="http://127.0.0.1:$PD_PEER_PORT" \
      --advertise-client-urls="http://127.0.0.1:$PD_PORT" \
      --advertise-peer-urls="http://127.0.0.1:$PD_PEER_PORT" \
      --initial-cluster="pd-bench=http://127.0.0.1:$PD_PEER_PORT" \
      --config="$CONF_DIR/pd.toml" \
      --log-file="$LOG_DIR/pd.log" \
      >/dev/null 2>&1 &
    echo $! > "$PID_DIR/pd.pid"
  fi
  wait_tcp 127.0.0.1 "$PD_PORT" "PD" 30

  if ! is_running "$PID_DIR/tikv.pid"; then
    echo "[cluster] Starting TiKV on CPUs $TIKV_CPUS (:$TIKV_PORT)"
    taskset -c "$TIKV_CPUS" "$TIKV_BIN" \
      --addr="127.0.0.1:$TIKV_PORT" \
      --advertise-addr="127.0.0.1:$TIKV_PORT" \
      --status-addr="127.0.0.1:$TIKV_STATUS_PORT" \
      --pd-endpoints="127.0.0.1:$PD_PORT" \
      --data-dir="$DATA_DIR/tikv" \
      --config="$CONF_DIR/tikv.toml" \
      --log-file="$LOG_DIR/tikv.log" \
      >/dev/null 2>&1 &
    echo $! > "$PID_DIR/tikv.pid"
  fi
  wait_tcp 127.0.0.1 "$TIKV_PORT" "TiKV" 45

  if ! is_running "$PID_DIR/tidb-a.pid"; then
    echo "[cluster] Starting TiDB-A on CPUs $TIDB_CPUS (GOMAXPROCS=$TIDB_GOMAXPROCS, :$TIDB_A_PORT)"
    GOMAXPROCS="$TIDB_GOMAXPROCS" taskset -c "$TIDB_CPUS" "$TIDB_A_BIN" \
      --store=tikv \
      --path="127.0.0.1:$PD_PORT" \
      --host=127.0.0.1 \
      -P "$TIDB_A_PORT" \
      --status-host=127.0.0.1 \
      --status="$TIDB_A_STATUS" \
      --socket="$BASE_DIR/tidb-a.sock" \
      --temp-dir="$BASE_DIR/tmp-a" \
      --config="$CONF_DIR/tidb-a.toml" \
      --log-file="$LOG_DIR/tidb-a.log" \
      >/dev/null 2>&1 &
    echo $! > "$PID_DIR/tidb-a.pid"
  fi
  wait_tcp 127.0.0.1 "$TIDB_A_PORT" "TiDB-A" 60

  if ! is_running "$PID_DIR/tidb-b.pid"; then
    echo "[cluster] Starting TiDB-B on CPUs $TIDB_CPUS (GOMAXPROCS=$TIDB_GOMAXPROCS, :$TIDB_B_PORT)"
    GOMAXPROCS="$TIDB_GOMAXPROCS" taskset -c "$TIDB_CPUS" "$TIDB_B_BIN" \
      --store=tikv \
      --path="127.0.0.1:$PD_PORT" \
      --host=127.0.0.1 \
      -P "$TIDB_B_PORT" \
      --status-host=127.0.0.1 \
      --status="$TIDB_B_STATUS" \
      --socket="$BASE_DIR/tidb-b.sock" \
      --temp-dir="$BASE_DIR/tmp-b" \
      --config="$CONF_DIR/tidb-b.toml" \
      --log-file="$LOG_DIR/tidb-b.log" \
      >/dev/null 2>&1 &
    echo $! > "$PID_DIR/tidb-b.pid"
  fi
  wait_tcp 127.0.0.1 "$TIDB_B_PORT" "TiDB-B" 60

  echo "[cluster] Cluster is UP (tidb-a pid=$(cat "$PID_DIR/tidb-a.pid"), tidb-b pid=$(cat "$PID_DIR/tidb-b.pid"))"
}

stabilize_cluster() {
  echo "[cluster] Applying PD stabilization settings..."
  "$PD_CTL" -u "http://127.0.0.1:$PD_PORT" config set max-replicas 1 >/dev/null
  "$PD_CTL" -u "http://127.0.0.1:$PD_PORT" config set region-schedule-limit 0 >/dev/null
  "$PD_CTL" -u "http://127.0.0.1:$PD_PORT" config set leader-schedule-limit 0 >/dev/null
  "$PD_CTL" -u "http://127.0.0.1:$PD_PORT" config set merge-schedule-limit 0 >/dev/null
  "$PD_CTL" -u "http://127.0.0.1:$PD_PORT" config set replica-schedule-limit 0 >/dev/null

  echo "[cluster] Compacting TiKV RocksDB (kv default/write)..."
  "$TIKV_CTL" --host "127.0.0.1:$TIKV_PORT" compact -d kv -c default --bottommost force >/dev/null 2>&1 || true
  "$TIKV_CTL" --host "127.0.0.1:$TIKV_PORT" compact -d kv -c write --bottommost force >/dev/null 2>&1 || true

  echo "[cluster] Setting TiDB-A and TiDB-B global stabilization variables..."
  local sql="SET GLOBAL tidb_gc_life_time = '24h';
SET GLOBAL tidb_enable_auto_analyze = OFF;
SET GLOBAL tidb_enable_top_sql = OFF;
SET GLOBAL tidb_enable_slow_log = OFF;
SET GLOBAL tidb_slow_log_threshold = 999999;"
  mysql -h 127.0.0.1 -P "$TIDB_A_PORT" -u root -e "$sql"
  mysql -h 127.0.0.1 -P "$TIDB_B_PORT" -u root -e "$sql"

  # Run ANALYZE TABLE on existing sbtest tables if present.
  local tables
  tables=$(mysql -h 127.0.0.1 -P "$TIDB_A_PORT" -u root -N -B -e "SELECT table_name FROM information_schema.tables WHERE table_schema='sbtest';" 2>/dev/null || true)
  if [[ -n "$tables" ]]; then
    echo "[cluster] Analyzing sbtest tables..."
    for tbl in $tables; do
      mysql -h 127.0.0.1 -P "$TIDB_A_PORT" -u root -e "ANALYZE TABLE sbtest.\`${tbl}\`;"
    done
  fi
  echo "[cluster] Stabilization complete."
}

stop_one() {
  local name="$1"
  local pidfile="$PID_DIR/${name}.pid"
  if [[ -f "$pidfile" ]]; then
    local pid
    pid="$(cat "$pidfile")"
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
      echo "[cluster] Stopping $name (pid=$pid)"
      kill -TERM "$pid" 2>/dev/null || true
      for _ in $(seq 1 50); do
        if ! kill -0 "$pid" 2>/dev/null; then
          break
        fi
        sleep 0.1
      done
      if kill -0 "$pid" 2>/dev/null; then
        kill -KILL "$pid" 2>/dev/null || true
      fi
    fi
    rm -f "$pidfile"
  fi
}

stop_cluster() {
  stop_one "tidb-b"
  stop_one "tidb-a"
  stop_one "tikv"
  stop_one "pd"
}

status_cluster() {
  for name in pd tikv tidb-a tidb-b; do
    if is_running "$PID_DIR/${name}.pid"; then
      echo "$name: RUNNING (pid=$(cat "$PID_DIR/${name}.pid"))"
    else
      echo "$name: STOPPED"
    fi
  done
}

case "${1:-}" in
  start) start_cluster ;;
  start-fg)
    trap 'stop_cluster; exit 0' INT TERM EXIT
    start_cluster
    while true; do
      sleep 2
    done
    ;;
  stop) stop_cluster ;;
  status) status_cluster ;;
  stabilize) stabilize_cluster ;;
  clean)
    stop_cluster
    rm -rf "$BASE_DIR"
    echo "[cluster] Cleaned $BASE_DIR"
    ;;
  *)
    echo "Usage: $0 <start|start-fg|stop|status|stabilize|clean>" >&2
    exit 2
    ;;
esac
