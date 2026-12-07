# Single-Node Full TiDB + TiKV Environment & Workstation Isolation Guide

This document defines how to deploy a complete `1 PD + 1 TiKV + 2 TiDB` stack on a **single developer workstation** and suppress internal and external noise **without rebooting or disrupting video calls and daily work**.

---

## 1. Minimal Full Single-Node Topology

```text
[Client] ──▶ [benchproxy]
                  │ (strict time-multiplexing)
         ┌────────┴────────┐
         ▼                 ▼
     [tidb-A]          [tidb-B]     ◀── Pinned to the EXACT SAME physical P-core set
         │                 │
         └────────┬────────┘
                  ▼
        [1 PD] + [1 TiKV]           ◀── data-dir on tmpfs, max-replicas = 1
```

**Core Affinity Rules**:
1. **`tidb-A` and `tidb-B` must share the exact same physical core set**: Never pin A to cores 0–1 and B to cores 2–3. Different physical cores have different thermal headroom, boost ceilings, and L3 adjacency. Since `benchproxy` strictly time-multiplexes A and B, sharing the same core set is both safe and hardware-symmetric.
2. **Disjoint Physical Cores Across Components (Avoid SMT Siblings)**: Within the same NUMA node (and the same CCD on multi-CCD AMD CPUs), assign non-overlapping physical cores to `TiDB (A/B)`, `TiKV`, `PD + benchproxy`, and the benchmark client, leaving SMT hyperthread siblings idle.

---

## 2. TiDB + TiKV Internal Stabilization Checklist

Even on an idle server, background tasks inside TiDB and TiKV easily drown out microsecond-level differences. Apply these steps before measuring:

| Component | Noise Source | Stabilization Action |
| :--- | :--- | :--- |
| **Storage & Logs** | SSD GC, `fsync` tails, log I/O contention | Mount PD and TiKV `data-dir` on **`tmpfs`** (`/dev/shm`); set all log levels to `error` on `tmpfs`. |
| **TiKV Replication** | Multi-TiKV Raft heartbeat & peer contention | Deploy **1 TiKV node** and set `max-replicas = 1` via `pd-ctl`. |
| **RocksDB** | Mid-run background compaction & cold cache misses | Run `tikv-ctl --host 127.0.0.1:20160 compact -d kv -c default --bottommost force` (and `-c write`) after loading data; size `storage.block-cache.capacity` (e.g. `4GiB`) to hold the working set. |
| **PD Scheduling & GC** | Region balancing & MVCC GC during runs | Set `region-schedule-limit`, `leader-schedule-limit`, `merge-schedule-limit`, and `replica-schedule-limit` to `0`; set `SET GLOBAL tidb_gc_life_time = '24h';`. |
| **TiDB Background Tasks** | Auto-analyze, TopSQL, slow query log | Set `tidb_enable_auto_analyze = OFF` (run `ANALYZE TABLE` upfront); set `tidb_enable_top_sql = OFF`, `tidb_enable_slow_log = OFF`, `tidb_slow_log_threshold = 999999`. |
| **TiDB Coprocessor Cache** | Asymmetric node-local cache hits between A and B | Disable TiDB coprocessor cache in config: `[tikv-client.copr-cache] capacity-mb = 0.0` (TiDB v8.5+ TOML setting). |
| **Go Runtime** | Cross-core migration & uneven GC cadence | Fix `GOMAXPROCS` to the assigned TiDB physical core count (e.g. `2`); fix `gogc = 100`; verify `EXPLAIN` plans match on A and B. |

### Guardrails for Stateful Multi-Transaction Workloads (e.g., `go-tpc tpcc`)

1. **Avoid Hot-Row Lock Contention**: Use enough `warehouses` (`warehouses >= client threads`) so pessimistic row-lock waits do not swamp CPU-level code changes.
2. **Closed-Loop Feedback Awareness**: Under closed-loop load, a slightly slower candidate B may slightly lower lock contention; keep per-transaction stratification enabled.
3. **Stratify & Filter Expected Rollbacks**: Analyze each transaction fingerprint (`NewOrder`, `Payment`, `OrderStatus`, `Delivery`, `StockLevel`) separately and exclude the 1% intentional invalid-item `ROLLBACK` in `NewOrder`.

---

## 3. Reversible Workstation Isolation (No Reboot, Call-Safe)

Following an **80/20 pragmatic design**, eliminate severe CPU/disk/frequency contention dynamically via `scripts/isolate.sh` and let the proxy + statistical engine absorb remaining shared-controller perturbations:

| Contention Vector | Isolation Level | Recommended Practice (Reverted on Exit) |
| :--- | :---: | :--- |
| **CPU Preemption** (`make -j` / `go build`) | **High (~95%+)** | Restrict `user.slice` to daily cores (`AllowedCPUs=0-5,12-17`) and isolate the benchmark stack in a sibling `bench.slice` (`AllowedCPUs=6-11`). Calls stay responsive on `user.slice`, while compilation threads cannot touch benchmark cores. |
| **Disk I/O & Memory Reclaim** | **High (100%)** | Place PD/TiKV on `tmpfs` and configure `MemorySwapMax=0` on `bench.slice`. |
| **Turbo Boost / Thermal Droop** | **High (Optional Toggle)** | Disable Turbo Boost (`/sys/devices/system/cpu/cpufreq/boost -> 0` on AMD or `no_turbo=1` on Intel) during runs and restore on exit, locking core frequency flat; or rely on block log-ratios + frequency-immune `perf instructions:u`. |
| **Shared Memory Controller / L3** | **Partial (Hardware-Dependent)** | Dual-CCD CPUs (e.g., Ryzen 9 7950X/9900X/9950X) physically isolate L3 across CCDs; remaining memory-controller contention is handled by micro-epoch pairing and exogenous gating. |

---

## 4. Benchmark Compatibility Matrix & OverlayFS Fallback

| Workload Category | Examples | Recommended Approach | Key Constraints |
| :--- | :--- | :--- | :--- |
| **Stateless / Self-Contained OLTP** | `sysbench` (`oltp_point_select`, `oltp_read_write`), `YCSB` | **Proxy Micro-Epochs (Primary)** | Lightweight switching, highest SNR, pairs cleanly with `perf` |
| **Stateful Multi-Statement OLTP** | `go-tpc tpcc`, replay | **Proxy Micro-Epochs + Stratification** | Stratify by `txn:*` fingerprint; `warehouses >= threads` |
| **Long Analytical Queries** | `TPC-H`, `TPC-DS` | **Per-Query Boundary Randomization** | Switch only at query completion, not fixed 5s windows |
| **Unmigratable / Irreversible DDL** | `TEMPORARY TABLE`, `GET_LOCK`, `ADD INDEX`, bulk load | **OverlayFS Snapshot Orchestrator (Fallback)** | Reset `tmpfs`-backed TiKV/PD via `lowerdir` snapshot per paired block |

---

## 5. Reference Workstation Topology (AMD Ryzen 9 9900X)

Tested on `AMD Ryzen 9 9900X` (12 physical cores / 24 threads, single NUMA node, **two physically independent 32 MiB L3 Caches / CCDs**):

- **CCD0 (CPUs `0-5,12-17`, 32 MiB L3 #0)** -> `user.slice`: daily IDE, browser, video calls, background builds.
- **CCD1 (CPUs `6-11,18-23`, 32 MiB L3 #1)** -> `bench.slice` (SMT siblings `18-23` left idle):
  - `tidb-A` & `tidb-B` (time-multiplexed): physical cores `6,7` (`GOMAXPROCS=2`)
  - `tikv-server`: physical cores `8,9`
  - `pd-server` + `benchproxy`: physical core `10`
  - Benchmark client (`sysbench` / `go-tpc`): physical core `11`
- **`tmpfs` & Kernel Interfaces**: `/dev/shm` (`tmpfs`), `cgroup2fs` (`cpuset cpu io memory pids`), `/proc/sys/kernel/perf_event_paranoid = 2` (allows user-space `perf_event_open` for `instructions:u`, `cycles:u`, `task-clock:u`), `/sys/devices/system/cpu/cpufreq/boost`.
