#!/usr/bin/env bash
set -euo pipefail

# Reversible cgroups v2 + Turbo Boost isolation for AMD Ryzen 9 9900X:
#   user.slice  -> CCD0 (0-5,12-17): IDE, meetings, compilation
#   bench.slice -> CCD1 (6-11):      benchmark stack (pd/tikv/tidb/proxy/client)

CCD0_CPUS="${CCD0_CPUS:-0-5,12-17}"
CCD1_CPUS="${CCD1_CPUS:-6-11}"
ALL_CPUS="${ALL_CPUS:-0-23}"
BENCH_WORK_CGROUP="/sys/fs/cgroup/bench.slice/bench-work"
BOOST_FILE="/sys/devices/system/cpu/cpufreq/boost"
DISABLE_TURBO=0

usage() {
  cat <<EOF
Usage: $0 <enable|disable|status> [--disable-turbo]
EOF
}

if [[ $# -lt 1 ]]; then
  usage
  exit 2
fi

CMD="$1"
shift
while [[ $# -gt 0 ]]; do
  case "$1" in
    --disable-turbo) DISABLE_TURBO=1 ;;
    *) echo "Unknown arg: $1" >&2; usage; exit 2 ;;
  esac
  shift
done

find_sudo() {
  if [[ -x /run/wrappers/bin/sudo ]]; then
    echo /run/wrappers/bin/sudo
  else
    command -v sudo
  fi
}

SUDO_BIN="$(find_sudo)"

has_nopass_sudo() {
  "$SUDO_BIN" -n true >/dev/null 2>&1
}

case "$CMD" in
  enable)
    if ! has_nopass_sudo; then
      echo "[isolate] WARN: passwordless sudo ($SUDO_BIN) is unavailable; falling back to taskset-only CCD1 pinning."
      exit 0
    fi
    echo "[isolate] Restricting user.slice AllowedCPUs=${CCD0_CPUS}"
    "$SUDO_BIN" -n systemctl set-property --runtime user.slice "AllowedCPUs=${CCD0_CPUS}"

    echo "[isolate] Configuring sibling bench.slice AllowedCPUs=${CCD1_CPUS}, MemorySwapMax=0"
    "$SUDO_BIN" -n systemctl set-property --runtime bench.slice "AllowedCPUs=${CCD1_CPUS}" MemorySwapMax=0

    UID_NUM="$(id -u)"
    GID_NUM="$(id -g)"
    "$SUDO_BIN" -n bash -c "
      echo '+cpuset +memory' > /sys/fs/cgroup/bench.slice/cgroup.subtree_control 2>/dev/null || true
      mkdir -p '$BENCH_WORK_CGROUP'
      echo '$CCD1_CPUS' > '$BENCH_WORK_CGROUP/cpuset.cpus'
      echo '0' > '$BENCH_WORK_CGROUP/cpuset.mems'
      chown -R '${UID_NUM}:${GID_NUM}' '$BENCH_WORK_CGROUP'
    "

    if [[ "$DISABLE_TURBO" -eq 1 && -e "$BOOST_FILE" ]]; then
      echo "[isolate] Disabling CPU Turbo Boost ($BOOST_FILE -> 0)"
      echo 0 | "$SUDO_BIN" -n tee "$BOOST_FILE" >/dev/null
    fi
    ;;
  disable)
    if ! has_nopass_sudo; then
      echo "[isolate] WARN: passwordless sudo unavailable; nothing to revert."
      exit 0
    fi
    if [[ -d "$BENCH_WORK_CGROUP" ]]; then
      "$SUDO_BIN" -n rmdir "$BENCH_WORK_CGROUP" 2>/dev/null || true
    fi
    echo "[isolate] Restoring user.slice and bench.slice AllowedCPUs=${ALL_CPUS}"
    "$SUDO_BIN" -n systemctl set-property --runtime user.slice "AllowedCPUs=${ALL_CPUS}"
    "$SUDO_BIN" -n systemctl set-property --runtime bench.slice "AllowedCPUs=${ALL_CPUS}"
    if [[ -e "$BOOST_FILE" ]]; then
      echo "[isolate] Restoring CPU Turbo Boost ($BOOST_FILE -> 1)"
      echo 1 | "$SUDO_BIN" -n tee "$BOOST_FILE" >/dev/null
    fi
    ;;
  status)
    echo "user.slice AllowedCPUs: $(systemctl show user.slice -p AllowedCPUs --value 2>/dev/null || echo 'unknown')"
    echo "bench.slice AllowedCPUs: $(systemctl show bench.slice -p AllowedCPUs --value 2>/dev/null || echo 'unknown')"
    if [[ -r "$BENCH_WORK_CGROUP/cpuset.cpus.effective" ]]; then
      echo "bench-work cpuset.cpus.effective: $(cat "$BENCH_WORK_CGROUP/cpuset.cpus.effective")"
    fi
    if [[ -r "$BOOST_FILE" ]]; then
      echo "cpufreq boost: $(cat "$BOOST_FILE")"
    fi
    ;;
  *)
    usage
    exit 2
    ;;
esac
