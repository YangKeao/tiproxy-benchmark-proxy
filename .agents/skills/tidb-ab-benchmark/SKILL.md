---
name: tidb-ab-benchmark
description: >-
  Run high-sensitivity randomized-block A/B benchmarks for TiDB on a full
  `1 PD + 1 TiKV + 2 TiDB` stack on a single-owner personal Linux workstation.
  Use when comparing two TiDB commits, PRs, binaries, or runtime/system
  variable configurations under OLTP workloads (`sysbench`, `YCSB`, `go-tpc tpcc`)
  with reversible `cgroups v2` isolation, Linux `perf_event_open` counters, and
  skew-aware nonparametric statistics.
---

# TiDB Randomized-Block A/B Benchmarking

This workflow uses `tiproxy-benchmark-proxy` (`bin/benchproxy` and `./scripts/*`) to isolate `1 PD + 1 TiKV + 2 TiDB (A/B)` on dedicated physical CPU cores of a developer's personal Linux workstation, multiplex traffic across `tidb-A` and `tidb-B` in randomized `block` (`block pair`) order, collect hardware counters (`perf_event_open`), and analyze results with nonparametric statistics.

---

## Scope & Preconditions Gate

Verify these conditions **before** starting any benchmark:

1. **Single-owner personal Linux workstation only**:
   - Required host features: `systemd` / `cgroups v2`, `tmpfs` (`/dev/shm`), passwordless `sudo -n` (recommended for `cgroups v2` and CPU boost control), and user-space `perf_event_open` (`/proc/sys/kernel/perf_event_paranoid <= 2`).
   - `./scripts/isolate.sh` mutates **host-wide** `user.slice` `AllowedCPUs` and optional `cpufreq/boost` (or `no_turbo`). **Do NOT run on a shared multi-user development server or concurrently with another benchmark on the same host.**
   - Run `./scripts/isolate.sh status` and `pgrep -a 'pd-server|tikv-server|tidb-server|benchproxy'` first to ensure no previous run is active or leaked.
2. **Supported vs. out-of-scope workloads**:
   - **Supported**: Stateless short OLTP (`sysbench oltp_point_select`, `select_random_points`, `YCSB`) and stateful multi-statement OLTP (`sysbench oltp_read_only`, `go-tpc tpcc` with `warehouses >= threads`).
   - **Not supported (out of scope)**: Long analytical queries taking tens of seconds or minutes (`TPC-H`, `TPC-DS`), unmigratable DDL or bulk loads (`TEMPORARY TABLE`, `GET_LOCK`, `ADD INDEX`, bulk imports), and large-scale multi-core lock-contention or multi-node Raft/NVMe cluster validation.

---

## Step 1: Discover Host CPU Topology & Plan Core Pinning

Inspect the workstation topology before setting any CPU environment variables—**never hardcode CPU IDs from another machine**:

```bash
lscpu -e=CPU,CORE,SOCKET,NODE
```

Partition physical cores cleanly (`SMT` siblings left idle for all benchmark processes):

- **`CCD0_CPUS` (`user.slice` / `EXT_CPUS`)**: Daily workstation cores (IDE, browser, video calls, background builds). Put a separate CCD / NUMA node or E-cores here when available.
- **`CCD1_CPUS` (`bench.slice`)**: Disjoint physical cores assigned to the 4 benchmark roles:
  - `TIDB_CPUS` / `BENCH_CPUS` (`TIDB_GOMAXPROCS` = physical core count, e.g., `2–4` cores): **exact same physical core set shared symmetrically by `tidb-A` and `tidb-B`** (mutually exclusive in time; only one backend executes per side of a block).
  - `TIKV_CPUS`: dedicated physical core(s) for `tikv-server` (e.g., `2` cores).
  - `PD_CPUS` / `PROXY_CPU`: dedicated low-load physical core(s) for `pd-server` + `bin/benchproxy`.
  - `CLIENT_CPU`: dedicated physical core(s) for `sysbench` / `go-tpc` (`CLIENT` must not share cores with `tidb-A/B` or `tikv-server`).
- **`ALL_CPUS`**: Full logical CPU range of the host (used by `./scripts/isolate.sh disable` on teardown).

---

## Step 2: Build Binaries Consistently

1. Build `benchproxy`:
   ```bash
   make build
   ```
2. Build or locate `tidb-A` and `tidb-B`:
   - When comparing competing PRs or commits, **rebase all candidates onto the exact same base commit** before compiling so unrelated baseline changes do not confound the comparison.
   - Compile both `tidb-server` binaries with the **exact same Go toolchain and build flags** (`CGO_ENABLED=0`).
   - Verify binary paths before launching (note `scripts/cluster.sh` exports `PD_BIN`, `TIKV_BIN`, `TIDB_A_BIN`, `TIDB_B_BIN`, `PD_CTL`, `TIKV_CTL`, and `TIDB_GOGC`).

---

## Step 3: Enable Isolation & Start the Full Stack

1. Check pre-run isolation state and enable `cgroups v2` + fixed clock frequency:
   ```bash
   ./scripts/isolate.sh status
   CCD0_CPUS="<user_cpus>" CCD1_CPUS="<bench_cpus>" ALL_CPUS="<all_cpus>" \
     ./scripts/isolate.sh enable --disable-turbo
   ```
2. Start the `1 PD + 1 TiKV + 2 TiDB (A/B)` stack in `tmpfs` (`/dev/shm/tidb-bench`):
   ```bash
   TIDB_A_BIN="<path_to_tidb_a>" TIDB_B_BIN="<path_to_tidb_b>" \
   PD_CPUS="<pd_cpus>" TIKV_CPUS="<tikv_cpus>" \
   TIDB_CPUS="<tidb_cpus>" TIDB_GOMAXPROCS="<n_tidb_cores>" \
     ./scripts/cluster.sh start
   ./scripts/cluster.sh status
   ```
   Wait until `cluster.sh status` reports `RUNNING` for `pd`, `tikv`, `tidb-a`, and `tidb-b`.

---

## Step 4: Run Randomized-Block A/B Benchmarks

One **`block` (`block pair`, ~10–13 s)** flips a `50/50` fair coin to choose `AB` or `BA` order, then routes exclusively to each backend (`~4–6.5 s` per side) through four stages (`SWITCH` at `SERVER_STATUS_IN_TRANS == 0` → `DRAIN` `3–6 ms` → `WARMUP` `0.8–1.5 s` → `RECORDING` `3–5 s` with synchronized `perf_event_open` counters and Pure Backend RTT).

### Option A: `sysbench` Workloads (`./scripts/run_sysbench_ab.sh`)

Recommended baselines:
- `oltp_point_select`: `THREADS=16`, `BLOCKS=12` (or `TARGET_CLEAN_BLOCKS=12`–`20`), `WARMUP=1s`, `RECORD=4s`.
- `select_random_points` / `oltp_read_only`: `THREADS=32`, `BLOCKS=12`, `WARMUP=1s`, `RECORD=4s`.
- **Config / system-variable A/B (same binary)**: Pass `TIDB_B_BIN="$TIDB_A_BIN"` with `INIT_SQL_A="..."` and `INIT_SQL_B="..."` (remember `benchproxy` serializes `InitSQL` per `SQLServer` instance to avoid concurrent global-variable conflicts).

```bash
WORKLOAD=oltp_read_only THREADS=32 BLOCKS=12 WARMUP=1s RECORD=4s \
BENCH_CPUS="<tidb_cpus>" EXT_CPUS="<user_cpus>" \
PROXY_CPU="<proxy_cpu>" CLIENT_CPU="<client_cpu>" \
MAX_RUN_DELAY_NS=5000000 OUT_DIR="results/<run_name>" \
  ./scripts/run_sysbench_ab.sh
```

Note: `run_sysbench_ab.sh` automatically prepares tables if `sbtest.sbtest1` is missing, runs `./scripts/cluster.sh stabilize` (`max-replicas=1`, PD sched limits `0`, `tikv-ctl compact`, `auto_analyze=OFF`), stops `sysbench` cleanly before stopping `benchproxy`, and executes `bin/benchproxy analyze`.

### Option B: Stateful `TPC-C` (`go-tpc tpcc`)

1. Ensure `warehouses >= threads` (e.g., `16 warehouses`, `16 threads`) and prepare data directly on `tidb-A` (`127.0.0.1:4001`):
   ```bash
   mysql -h 127.0.0.1 -P 4001 -u root -e "CREATE DATABASE IF NOT EXISTS tpcc;"
   taskset -c "<client_cpu>" go-tpc tpcc -H 127.0.0.1 -P 4001 -D tpcc --warehouses 16 prepare
   ./scripts/cluster.sh stabilize
   ```
2. Start `bin/benchproxy serve` on `<proxy_cpu>` (`--exit-on-done=false`, `--blocks=12`, `--warmup=1.5s`, `--record=5s`, `--listen=127.0.0.1:6000`, `--admin-addr=127.0.0.1:16080`, `--tidb-a-pid` / `--tidb-b-pid` from `/dev/shm/tidb-bench/pids/*.pid`, `--bench-cpus`, `--ext-cpus`, `--out-dir=results/<run_name>`).
3. Run `taskset -c "<client_cpu>" go-tpc tpcc -H 127.0.0.1 -P 6000 -D tpcc --warehouses 16 --threads 16 --time 1h run`.
4. Poll `http://127.0.0.1:16080/status` until `"done":true`, stop `go-tpc` cleanly **before** stopping `benchproxy`, and analyze with `./bin/benchproxy analyze --dir="results/<run_name>" --json-out="results/<run_name>/report.json" --md-out="results/<run_name>/report.md"`.
5. Because `TPC-C` writes grow tables continuously (`~6%` drift across 12 blocks, canceled within each block), reset `tmpfs` state (`./scripts/cluster.sh clean` and restart) between multi-pair sweeps.

### Option C: A/A Calibration (New Host or New Workload)

Set `TIDB_B_BIN="$TIDB_A_BIN"` and aggregate 5 independent trials via `./scripts/run_aa_calibration.sh` (or run `calibrate-aa --inputs="..." --json-out="..."`) to confirm empirical `FPR == 0` at `α = 0.05`.

---

## Step 5: Mandatory Teardown & Host Restoration

Always clean up the cluster and revert host-wide `cgroups v2` and CPU boost settings—even if a run failed mid-way:

```bash
./scripts/cluster.sh clean
CCD0_CPUS="<user_cpus>" CCD1_CPUS="<bench_cpus>" ALL_CPUS="<all_cpus>" \
  ./scripts/isolate.sh disable
./scripts/isolate.sh status
```

Verify both teardown checks pass:
- `user.slice` and `bench.slice` `AllowedCPUs` are restored to `<all_cpus>`, `cpufreq boost` is `1` (or `no_turbo = 0`), and `bench-work` cgroup is removed.
- Zero lingering benchmark processes remain (`pgrep -a 'pd-server|tikv-server|tidb-server|benchproxy'`).

---

## Step 6: Interpret & Report Results (Fixed 4-Step Order)

Read `results/<run_name>/report.md` / `report.json` and `epoch_summary.jsonl` strictly in this order rather than cherry-picking p-values:

1. **Check exogenous telemetry & symmetric block gating**:
   - Confirm `sched_run_delay_ns` is `0 ns` (or minimal symmetric noise), `cpu_freq_mhz_mean` drift `< 0.1%`, and `ext_cpu_busy_ratio` is bounded.
   - Symmetric gating (`--max-ext-cpu`, `--max-run-delay-ns`, `--min-freq-mhz`) drops the **entire block** if *either* `A_k` or `B_k` fails.
   - Confirm `CleanBlocks >= 12` (`16–20` for noisy runs / `TPC-C`) and `EffectiveESS` has not collapsed far below `CleanBlocks`.
2. **Verify within-block log-ratio tests (Permutation primary, Wilcoxon cross-check)**:
   - Each block `k` is the independent unit of analysis (`D_k = ln T(B_k) - ln T(A_k)`).
   - **Primary verdict**: Symmetric-Weight Sign-Flip Permutation Test (`20,000` flips, `α = 0.05`, relative-IQR inverse-variance weights + Huber clipping).
   - **Cross-check**: Unweighted Wilcoxon Signed-Rank (`n <= 40` exact DP) + Hodges-Lehmann estimate & `95% CI`. Inspect `EffectiveESS` and per-block `D_k` if the two tests disagree sharply.
3. **Evaluate metrics in fixed priority order**:
   - **`perf instructions:u` (`inst/op`)**: Primary, clock/contention-immune measure of pure CPU work.
   - **`cycles:u` and `task-clock:u`**: Separate cache/branch/stack (`newstack`) stalls from off-CPU scheduler/lock/TiKV RPC waiting.
   - **Workload RTT metric**:
     - Homogeneous OLTP (`sysbench` point/range/read-only): `[5%, 35%]` trimmed mean Permutation `p` and `95% CI`, cross-checked against `P50` and `[0%, 85%]`.
     - Mixed OLTP (`TPC-C`): prioritize `combined_txn`, then inspect per-transaction strata (`NewOrder`, `Payment`, etc.) strictly via **Holm-Bonferroni adjusted `p`-values**.
   - **Decile `Shift Function` (`Q0.1..Q0.9`)**: Distinguish bulk CPU shifts (`Q0.1–Q0.3`) from tail GC/lock shifts (`Q0.8–Q0.9`).
4. **Apply warning signs & low-core caveats**:
   - Distrust and re-run if asymmetric `sched_run_delay_ns` spikes occur on one backend, `CleanBlocks < 10`, or large `% RTT` changes appear with completely flat `inst/op` and `cycles/op`.
   - Never compare two candidates by subtracting their separate `vs base` runs; always run a direct Head-to-Head A/B benchmark for any pair whose relative ranking matters.
   - When running on `2–4` TiDB cores, treat `perf instructions:u` and `p`-values as the primary signal; do not linearly extrapolate raw `% RTT` magnitudes directly to high-core production topologies (global allocator/mutex contention is masked while high-utilization queueing leverage can amplify RTT percentages).
