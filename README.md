# tiproxy-benchmark-proxy

A transparent A/B performance benchmarking proxy and single-node experimentation framework built on a slimmed fork of `pingcap/tiproxy`. It is designed to detect **sub-microsecond / sub-percent performance differences** across a **full `1 PD + 1 TiKV + 2 TiDB (A/B)` stack** running on a **shared workstation with non-stationary background noise** (compilations, video calls, IDEs, etc.).

## Goals

1. **Full TiDB + TiKV Stack**: Run a complete `1 PD + 1 TiKV + 2 TiDB (A/B)` topology on a single machine without mocks or unistore shortcuts that distort real execution paths.
2. **Zero-Modification Benchmark Compatibility**: Interleave A/B traffic transparently at the MySQL wire protocol layer so existing benchmarks (`sysbench`, `go-tpc tpcc`, `YCSB`, etc.) work unmodified.
3. **Noise Resilience & Sub-Microsecond Sensitivity**: Combine reversible `cgroups v2` CPU/L3/memory isolation, `tmpfs` storage, randomized micro-epoch time-multiplexing, and synchronized `perf_event_open` hardware counters (`instructions:u`, `cycles:u`, `task-clock:u`).
4. **Skew- & Heteroscedasticity-Aware Statistics**: Account for right-skewed latency distributions and time-varying background bursts via lower asymmetric trimmed means, paired log-ratios, Wilcoxon signed-rank / Hodges-Lehmann estimators, and symmetric-weight sign-flip permutation tests.

## Architecture

```mermaid
flowchart LR
    Client["Benchmark Client (sysbench / go-tpc / YCSB, unmodified)"] --> Proxy["benchproxy (Micro-Epoch Coordinator + Pure Backend RTT + perf/schedstat Telemetry)"]
    Proxy -->|"Strict time-multiplexing: epoch t routes only to A or B"| TidbA["tidb-A Baseline (pinned to physical cores C)"]
    Proxy -->|"Drain + Warmup before Recording"| TidbB["tidb-B Candidate (pinned to the SAME physical cores C)"]
    TidbA --> Storage["Shared Storage: 1 PD + 1 TiKV (tmpfs, max-replicas = 1)"]
    TidbB --> Storage
```

Core design principles:
- **Symmetric Core Placement + Strict Time-Multiplexing**: `tidb-A` and `tidb-B` are pinned to the **exact same set of physical P-cores**, while `benchproxy` ensures only one side carries traffic at a time. This eliminates per-core silicon/thermal bias without A/B contention.
- **Pure Backend RTT Timing**: Latency is measured strictly between forwarding the client packet to the backend socket and finishing reading the backend response, excluding client think time and migration overhead.

## Quick Start

### 1. Build & Run Unit Tests

```bash
CGO_ENABLED=0 go build -o bin/benchproxy ./cmd/benchproxy
CGO_ENABLED=0 go test -count=1 ./pkg/... ./cmd/... ./lib/...
```

### 2. Start & Stabilize Single-Node Cluster (`tmpfs`)

```bash
# Optional: enable reversible CCD0/CCD1 cgroups v2 isolation (plus optional --disable-turbo)
./scripts/isolate.sh enable --disable-turbo

# Start 1 PD + 1 TiKV + 2 TiDB on /dev/shm/tidb-bench (override candidate via TIDB_B_BIN)
./scripts/cluster.sh start
```

### 3. Run an A/B Benchmark & Statistical Analysis

```bash
# Run randomized AB/BA micro-epochs with sysbench oltp_point_select
BLOCKS=20 WARMUP=1s RECORD=5s ./scripts/run_sysbench_ab.sh

# Or analyze any recorded output directory directly
./bin/benchproxy analyze --dir ./results/<run_dir> --max-ext-cpu 0.25
```

### 4. Clean Up & Restore Workstation

```bash
./scripts/cluster.sh clean
./scripts/isolate.sh disable
```

## CLI Subcommands (`bin/benchproxy`)

- `benchproxy serve`: Runs the MySQL A/B proxy, randomized block coordinator (`WAITING -> SWITCH -> DRAIN -> WARMUP -> RECORDING -> DONE`), synchronized `perf`/`/proc` telemetry, JSONL writers (`epoch_summary.jsonl`, `samples.jsonl`, `fingerprints.json`), and HTTP admin endpoints (`GET /status`, `POST /stop`).
- `benchproxy analyze`: Runs the four-step statistical pipeline on a recorded directory and outputs Markdown and JSON reports.
- `benchproxy gencert`: Generates a shared RSA-2048 PEM certificate/key pair for TiDB `SHOW/SET SESSION_STATES` token verification.
- `benchproxy calibrate-aa`: Aggregates multiple `analyze --json-out` files to measure empirical A/A false positive rate and bias.

## Empirical Validation Summary (AMD Ryzen 9 9900X + TiDB v8.5.7)

- **2×2 Ablation under Non-Stationary 12-Second `stress-ng --cpu 12 --vm 2` Bursts** (36s per trial, 5 trials per cell, A/A ground truth $\delta \equiv 0$):
  - Sequential without `cgroups v2` (`C1`): mean `|Δ| = 15.314%`, cross-trial SD `18.040%`, FPR **`60% (3/5)`**.
  - Sequential with `cgroups v2` (`C2`): mean `|Δ| = 1.300%`, cross-trial SD `1.560%`, FPR **`40% (2/5)`** (temporal confounding + memory bandwidth contention remain).
  - TiProxy without `cgroups v2` (`C3`): mean `|Δ| = 0.845%`, cross-trial SD `1.160%`, FPR **`20% (1/5)`** (CPU preemption widens 95% CI to `3.45%`).
  - **TiProxy + `cgroups v2` + Turbo Off (`C4`)**: mean `|Δ| = 0.422%`, cross-trial SD `0.488%`, 95% CI width `1.62%`, **`perf instructions:u` `|Δ| = 0.26%`**, FPR **`0% (0/5)`**.
- **Minimum Detectable Effect (MDE) on `sysbench oltp_point_select`**:
  - Under `cgroups v2 + Turbo Off`, 20 paired blocks achieve 90% power down to **`~0.6%–1.0%` (`< 1 µs`)** on 4-thread point selects (and **`~0.2%` / `~0.13 µs`** at `THREADS=1`), as well as **`+0.30%`** on `perf instructions:u`.
  - Real TiDB-internal toggle (`tidb_enable_collect_execution_info=OFF` vs `ON`, 10 blocks): detected at `p = 0.0039` on RTT (`+2.564%`) and `p = 0.0020` on `perf instructions:u` (`+3.103%`).

## Documentation Index

- [docs/architecture-route-a.md](docs/architecture-route-a.md) — Route A proxy architecture, state machine, backend hooks, and JSONL schemas.
- [docs/single-node-environment.md](docs/single-node-environment.md) — Single-node `1 PD + 1 TiKV + 2 TiDB` stabilization checklist, reversible `cgroups v2` isolation, and OverlayFS fallback.
- [docs/statistics-methodology.md](docs/statistics-methodology.md) — Right-skewed noise model, four-step paired-block inference pipeline, and TPC-C stratification.
- [docs/validation-plan.md](docs/validation-plan.md) — A/A false-positive calibration, micro-delay MDE curves, and Route A → Route B upgrade criteria.
