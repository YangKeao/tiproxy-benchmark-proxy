# Calibration & Validation Plan

Before using this benchmarking framework to evaluate real TiDB PRs, run two calibration stages to quantify empirical false-positive control and the Minimum Detectable Effect (MDE).

---

## 1. Experiment 1: A/A False-Positive Rate (FPR) Calibration

**Objective**: Verify that when `tidb-A` and `tidb-B` run the exact same binary ($\delta \equiv 0$) under strong non-stationary workstation noise, empirical rejection rate at $\alpha = 0.05$ remains controlled.

### Setup
- **Identical Binaries**: Launch both `tidb-A` and `tidb-B` from the exact same `tidb-server` binary.
- **Noise Injection**: Run non-stationary bursts (`scripts/noise_injector.sh` or unpinned `stress-ng` storms) and compare unisolated vs `cgroups v2` (`user.slice` CCD0 / `bench.slice` CCD1) + Turbo-off modes.
- **Repetitions**: Run repeated trials (`scripts/run_aa_calibration.sh` + `benchproxy calibrate-aa`) across `sysbench oltp_point_select` and `go-tpc tpcc`.

### Go Criteria
1. Empirical false-positive rate at $\alpha = 0.05$ is $\le 10\%$ (target $\approx 5\%$);
2. Median estimated relative change clusters tightly around `0.0%` ($|\text{bias}| < 0.2\%$);
3. If false positives inflate, inspect core symmetry, `copr-cache` disablement, warmup duration, and exogenous gating thresholds.

---

## 2. Experiment 2: Micro-Delay Injection MDE Calibration (`A` vs `A + δ`)

**Objective**: Quantify detection power across latency injection tiers.

### 2.1 Injection Mechanisms
1. **Busy-Wait / Pure CPU Delay** (sub-microsecond precision via monotonic spin or non-optimizable hash loop; e.g. `benchproxy serve --inject-delay-b` at `500ns`, `1us`, `2us`, `5us`):
   - Note: avoid OS `time.Sleep` below `50µs` due to Linux timer slack (~50µs floor).
2. **TiDB-Internal Feature / Execution Overhead** (single-binary `InitSQL` toggle such as `tidb_enable_collect_execution_info=OFF` vs `ON`):
   - Validates simultaneous detection across wall-clock RTT and `perf` (`instructions:u`, `cycles:u`, `task-clock:u`).

### 2.2 Separating Go Code-Layout Jitter from Framework Precision
When compiling two separate Go binaries, function/loop alignment shifts can induce **`±0.5%–2%`** real physical speed differences in `cycles` and wall-clock time even on untouched code paths (while `instructions:u` remains largely immune). Calibrate in two steps:
1. **Single-binary session switch / proxy delay**: Measures pure framework MDE without binary layout drift.
2. **Two separate binaries**: Measures realistic PR-comparison sensitivity where `perf instructions:u` guards against I-cache/alignment artifacts.

---

## 3. Route A → Route B Upgrade Decision Matrix

| Evaluation Dimension | Stay on Route A (`SESSION_STATES` Migration) | Upgrade to Route B (Persistent Dual Connections) |
| :--- | :--- | :--- |
| **A/A FPR under Noise** | Empirical FPR $\le 5\%–8\%$, bias $\approx 0\%$ | Persistent FP inflation from migration GC spikes even with `1.5s` warmup |
| **Short-Burst Resilience** | Symmetric gating retains enough clean blocks within target runtime | Frequent `5s–10s` bursts straddle epoch boundaries, starving clean blocks |
| **Target MDE Power** | $\ge 80\%–90\%$ power at target regression (e.g. `+1%` / sub-microsecond to few-microsecond shift) | Migration variance masks target regressions below `3%–5%` |
| **Cross-Version Compatibility** | `SESSION_STATES` schema matches between A and B | Comparing major versions with incompatible `SESSION_STATES` formats |
