# Statistical Methodology: Paired Inference for Right-Skewed, Non-Stationary Performance Data

This document specifies the statistical inference pipeline implemented in `pkg/bench/stats` to keep Type-I error strictly bounded ($\le \alpha$) while maximizing detection power under non-stationary, heteroscedastic workstation noise.

---

## 1. Physical Data-Generating Model & Why Standard Tests Fail

Single-query execution latency $Y$ is neither normal nor homoscedastic; it follows a multiplicative-and-one-sided-additive physical model:

$$Y = c(t) \cdot \theta + \varepsilon_{\text{int}} + \eta_{\text{noise}}(t), \quad \varepsilon_{\text{int}} \ge 0,\ \eta_{\text{noise}}(t) \ge 0$$

where:
- $\theta$: intrinsic minimum execution cost of the code path under test;
- $c(t)$: time-varying **multiplicative scale factor** (Turbo frequency droop, thermal throttling, memory bandwidth saturation);
- $\varepsilon_{\text{int}} \ge 0$: internal TiDB/TiKV jitter (Go scheduler, minor lock contention);
- $\eta_{\text{noise}}(t) \ge 0$: **one-sided right-skewed additive delay** from host interference (CPU preemption, cache eviction, background codecs — noise makes queries slower, virtually never faster).

**Why naive methods fail**:
1. **Per-query t-tests or Mann-Whitney U tests**: Adjacent queries are strongly autocorrelated within the same burst/GC/thermal window, drastically inflating false positives while right-tail spikes destroy t-test power.
2. **Sequential A-then-B runs**: Temporal trends (a compilation starting halfway through) are completely confounded with version identity (`A` vs `B`).

Therefore, **the randomized paired micro-epoch block $k$ is the atomic unit of statistical inference**.

---

## 2. Multi-Layer Metrics

| Metric | Source | Noise Immunity | Best Suited For |
| :--- | :--- | :--- | :--- |
| **`instructions:u`** | `perf_event_open` | Retired user-space instructions; **immune** to frequency scaling, preemption, and cache/bandwidth contention | Pure CPU/branch/parsing/execution overhead |
| **`cycles:u`** | `perf_event_open` | **Immune to clock frequency scaling**; captures cache/memory stall changes | Data structure & memory-locality regressions |
| **Pure Backend RTT** | `benchproxy` | Measures true wall-clock execution including locks, sleeps, and TiKV RPCs | Wait/lock/goroutine-scheduling regressions & overall user latency |

---

## 3. Four-Step Paired-Block Inference Pipeline

Assume an experiment collects $K$ paired blocks, each ordering $(A_k, B_k)$ by an independent 50/50 coin flip (`AB` or `BA`).

### Step 1: Exploit Right-Skewness via Robust Block Summaries $T$

Because exogenous noise $\eta_{\text{noise}}(t) \ge 0$ pushes latencies strictly rightward, the **lower quantiles track $c(t) \cdot \theta$ most closely**:
- **Primary high-SNR estimator**: **Lower asymmetric trimmed mean** over the fastest `[5%, 35%]` of samples in each half-block (drops the slowest 65% tail while avoiding single-point `min` timer jitter).
- **Tail-regression safeguards**: Parallel tracking of median (`P50`) and upper-trimmed mean (`[0%, 85%]`).
- **Full-distribution Shift Function**: Hodges-Lehmann paired estimates and 95% CIs across deciles $Q_{0.1}, \dots, Q_{0.9}$.
- **Hardware counters**: Per-window counter deltas (`instructions:u`, `cycles:u`, `task-clock:u`) divided by `sample_count`.

### Step 2: Log-Ratio Pairing

For each block $k$ (requiring $\ge \text{MinSamples}$ on both $A_k$ and $B_k$ symmetrically):

$$D_k = \ln T(B_k) - \ln T(A_k)$$

Log transformation provides two key properties:
1. **Cancels multiplicative block scaling**: Common clock/bandwidth shifts $c_k$ cancel exactly ($\ln(c_k \theta_B) - \ln(c_k \theta_A) = \ln(\theta_B / \theta_A)$), and small $D_k$ equals relative percentage change ($0.01 \approx +1\%$).
2. **Exact null symmetry**: Under $H_0$, coin-flip randomization guarantees exchangeability of $(A_k, B_k)$, making the distribution of $D_k$ **strictly symmetric around 0** regardless of how skewed raw latencies $Y$ are.

### Step 3: Heteroscedasticity-Resistant Nonparametric Tests

1. **Wilcoxon Signed-Rank Test + Hodges-Lehmann Estimator**:
   - Uses exact subset-sum dynamic programming for $n \le 40$ (and continuity/tie-corrected normal approximation beyond) plus Walsh-average Hodges-Lehmann median-unbiased estimates and 95% CIs.
2. **Symmetric-Weight Sign-Flip Permutation Test**:
   - Constructs block weights $w_k(A_k, B_k)$ that are **strictly symmetric under swapping A and B**:
     - **Symmetric exogenous gating**: If *either* $A_k$ or $B_k$ exceeds configured exogenous thresholds (`max-ext-cpu`, `max-run-delay-ns`, `min-freq-mhz`), **both halves** of block $k$ get $w_k = 0$ (single-sided filtering is strictly forbidden as it induces selection bias).
     - **Relative inverse-variance weighting**: $w_k = \frac{1}{(\text{IQR}(A_k)/T(A_k) + \text{IQR}(B_k)/T(B_k))^2 + 10^{-6}}$.
   - Evaluates $S = \sum_{k=1}^K w_k \psi_c(D_k)$ (with optional sign-flip-invariant Huber clipping at $c = 2.5 \cdot \text{median}(|D_k|)$) across all $2^K$ sign flips (exact for $K \le 16$) or $M = 20{,}000$ Monte Carlo flips with Phipson-Smyth `(1 + geq) / (1 + M)` validity correction.
   - **Finite-sample guarantee**: Because $w_k(A_k, B_k) = w_k(B_k, A_k)$ and $c$ depends only on $|D_k|$, the Type-I error rate is guaranteed $\le \alpha$ under arbitrary non-stationary heteroscedastic noise.

### Step 4: Blinded Noise-Adaptive Stopping

When running with `--target-clean-blocks`, the coordinator counts clean blocks using *only* symmetric exogenous telemetry (`ext_cpu_busy_ratio`, `sched_run_delay_ns`, `cpu_freq_mhz_mean`) and never peeks at $D_k$ or p-values, avoiding optional-stopping bias.

---

## 4. Stratified Aggregation for Multi-Transaction Workloads (TPC-C)

Mixed workloads (`NewOrder`, `Payment`, `OrderStatus`, `Delivery`, `StockLevel`) are never pooled into one bucket before trimming:
1. Each fingerprint $t$ is summarized separately per block ($D_{k,t} = \ln T_t(B_k) - \ln T_t(A_k)$), symmetrically skipping blocks where either half has `< MinSamples`.
2. **Per-transaction reporting** applies Holm-Bonferroni correction across strata so localized regressions in a single transaction type are caught without multiple-testing inflation.
3. **Combined prior-weighted test** aggregates $\bar{D}_k = \sum_t \pi_t D_{k,t}$ using fixed symmetric weights $\pi_t \propto N_{A,t} + N_{B,t}$ and runs the same sign-flip permutation test.
