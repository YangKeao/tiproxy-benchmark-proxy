# Route A Architecture: Lightweight Randomized Paired-Block Proxy on TiProxy

This document describes Stage 1 (Route A): a minimal customization of `pingcap/tiproxy` that leverages TiDB's native `SHOW SESSION_STATES` / `SET SESSION_STATES` session migration mechanism to enable zero-modification A/B micro-epoch benchmarking.

---

## 1. Why Start with Route A?

Implementing a full MySQL wire-protocol proxy from scratch before validating statistical power is costly and error-prone at protocol edge cases. Starting with Route A provides three major advantages:

1. **100% MySQL/TiDB Protocol & Session Fidelity**: TiProxy already handles handshake authentication, packet framing, prepared statement lifecycles (`COM_STMT_PREPARE` / `COM_STMT_EXECUTE`), and transaction state tracking (`SERVER_STATUS_IN_TRANS`).
2. **Native Migration of Rich Session Context**: Through `SHOW SESSION_STATES` and `SET SESSION_STATES`, TiProxy preserves session variables, user variables (`@var`), `LAST_INSERT_ID()`, `FOUND_ROWS()`, and implicit session context without breaking benchmark drivers.
3. **Minimal Patch Footprint & Fast Iteration**: Replacing the router policy, disabling background health probing, and adding synchronous epoch coordination + backend RTT hooks delivers an end-to-end calibrated prototype quickly.

---

## 2. TiProxy Customization Surface

Changes are concentrated in routing, backend observation, and `BackendConnManager`:

### 2.1 Routing & Probing Removal (`pkg/balance/router`, `pkg/proxy/proxy.go`)

Production TiProxy continuously polls PD for cluster topology, probes TiDB HTTP `/status` endpoints, and runs score-based connection balancing. Under microsecond-level benchmarking, those background probes act as noise sources and are disabled:

- **Disable Production Balancers & Probes**: Omit PD discovery, health/metric observers, and periodic idle-backend monitoring (`SetDisableBackendMonitor(true)`).
- **Static Randomized Paired-Block Router (`ABEpochRouter`)**:
  - Configures two static backends (`"A"` and `"B"`).
  - For each paired block $k = 1 \dots K$, flips a fair coin (50/50) to choose `"AB"` or `"BA"`, eliminating temporal drift and thermal/load confounding.
  - Exposes a single global active target and triggers synchronized migration across all active client connections at phase transitions.

### 2.2 Backend Connection & Instrumentation Layer (`pkg/proxy/backend`)

`BackendConnManager` manages each client session's backend connection and command forwarding. Route A adds:

- **Global Synchronized Epoch Coordinator**: All client connections share `ABEpochRouter` / `Coordinator` and migrate together on `SWITCH`.
- **Global Connection & In-Flight Tracking**: Tracks per-backend connection counts (`connsA`, `connsB`) and active in-flight requests (`inflightA`, `inflightB`) via `CmdObserver`, blocking transition into `WARMUP`/`RECORDING` until the previous backend is completely drained.
- **Transaction-Safe Migration Boundaries**: Reuses `CmdProcessor.finishedTxn()` (`SERVER_STATUS_IN_TRANS` and pending prepared statement state) so sessions only migrate outside active transactions.
- **Pure Backend RTT Measurement**: Starts the timer inside `execAndObserveCmd` *after* `clientIO.ReadPacket()` and *before* `cmdProcessor.executeCmd()`, stopping immediately after the full backend response completes (before `tryRedirect()`). Client think time and proxy idle waits are completely excluded.
- **SQL & Transaction Fingerprinting**: Normalizes SQL via `tidb/pkg/parser`, maps `(conn_id, stmt_id)` across `COM_STMT_PREPARE`/`EXECUTE`/`CLOSE`, and emits both statement-level and explicit-transaction (`txn:*`) records with `txn_seq` and `is_rollback` flags.

---

## 3. Global Micro-Epoch Lifecycle State Machine

Every half-block switch follows a strict four-stage pipeline so migration jitter and cold-start effects are excluded from formal samples:

```mermaid
stateDiagram-v2
    [*] --> SWITCH : "Block scheduler triggers switch (A->B or B->A)"
    SWITCH --> DRAIN : "Issue Redirect(target) to connections on old backend"
    DRAIN --> WARMUP : "conns_on_old == 0 and inflight_on_old == 0"
    WARMUP --> RECORDING : "Warmup discard window elapsed (0.5s - 1.5s)"
    RECORDING --> SWITCH : "Recording window elapsed (3s - 10s)"
```

Stage semantics:

1. **`SWITCH`**: Updates the global active target (`A` or `B`) and issues `Redirect` to every connection still attached to the previous backend.
2. **`DRAIN`**: Polls (with periodic `Redirect` retries for connections finishing in-flight transactions) until `conns_on_old == 0 && inflight_on_old == 0`, ensuring strict hardware time-multiplexing on shared P-cores.
3. **`WARMUP` (default `0.5s–1.5s`)**: All traffic runs on the new target TiDB, but samples are discarded (while still updating prepared-statement/transaction trackers). Absorbs TCP handshake, token auth, `SET SESSION_STATES`, and re-prepare costs.
4. **`RECORDING` (default `3s–10s`)**: Opens the lock-free recording gate and starts synchronized telemetry:
   - Window start: records monotonic start timestamp, snapshots `/proc/<tidb_pid>/schedstat` and `/proc/stat`, starts `cpufreq` sampling, and opens direct Linux `perf_event_open` counters (`instructions:u`, `cycles:u`, `task-clock:u`) across all `/proc/<tidb_pid>/task` threads.
   - During window: asynchronously streams every completed statement/transaction sample to `samples.jsonl`.
   - Window end: closes the gate, flushes the sample writer via a synchronous barrier (guaranteeing `sample_count` matches written lines), stops telemetry, and writes one line to `epoch_summary.jsonl`.

---

## 4. Telemetry & Sample Output Schemas

### 4.1 `epoch_summary.jsonl` (One entry per half-block $A_k$ or $B_k$)

| Field | Type | Description |
| :--- | :--- | :--- |
| `block_id` | int | Paired block index ($1 \dots K$); each block contains $(A_k, B_k)$ |
| `pair_order` | string | Randomized execution order for the block: `"AB"` or `"BA"` |
| `backend` | string | Active target backend for this half-block: `"A"` or `"B"` |
| `tidb_pid` | int | OS PID of the active `tidb-server` process |
| `start_ts_ns` / `end_ts_ns` | int64 | Monotonic start/end timestamps (ns) of the `RECORDING` window |
| `warmup_ms` / `drain_ms` | float64 | Actual drain and warmup durations in milliseconds |
| `sample_count` | int | Exact count of recorded samples written to `samples.jsonl` |
| `perf_instructions_u` | uint64 | User-space retired instructions (`instructions:u`) for active TiDB |
| `perf_cycles_u` | uint64 | User-space core cycles (`cycles:u`) for active TiDB |
| `perf_task_clock_ns` | uint64 | CPU time consumed by active TiDB in nanoseconds (`task-clock:u`) |
| `sched_run_delay_ns` | uint64 | Scheduler preemption wait delta from `/proc/<pid>/schedstat` |
| `ext_cpu_busy_ratio` | float64 | Busy ratio of non-benchmark external cores (`/proc/stat`) |
| `cpu_freq_mhz_mean` | float64 | Mean clock frequency (MHz) of benchmark cores during window |

### 4.2 `samples.jsonl` (Per statement / explicit transaction)

| Field | Type | Description |
| :--- | :--- | :--- |
| `block_id` | int | Paired block index |
| `backend` | string | `"A"` or `"B"` |
| `conn_id` | uint64 | Client logical connection ID |
| `fingerprint` | string | Normalized SQL hash (`sql:<hex>`), prepared stmt (`prep:...`), or txn label (`txn:NewOrder`, etc.) |
| `txn_seq` | uint64 | Per-connection monotonic transaction sequence number |
| `is_rollback` | bool | Whether the statement/transaction ended with `ROLLBACK` |
| `backend_rtt_ns` | int64 | Pure backend RTT in nanoseconds |

---

## 5. Prerequisites, Trade-Offs, and Route B Upgrade Triggers

### Deployment Prerequisites

1. **Shared Session-Token Signing Keypair**: `tidb-A` and `tidb-B` must be configured with the exact same `security.session-token-signing-cert` and `security.session-token-signing-key` (`benchproxy gencert` generates this automatically).
2. **`SESSION_STATES` Schema Compatibility**: `tidb-A` and `tidb-B` must have compatible `SHOW/SET SESSION_STATES` serialization formats.

### Known Trade-Offs

- **Connection Churn**: Each half-block switch closes and re-establishes $N_{\text{conns}}$ local TCP connections. Keep $N_{\text{conns}}$ and block duration balanced to avoid ephemeral port exhaustion.
- **Re-prepare Cost**: `SET SESSION_STATES` re-prepares cached prepared statements, setting a practical lower bound on half-block length (typically `3s–10s` recording with `0.8s–1.5s` warmup discard).

### Triggers to Upgrade from Route A to Route B (Persistent Dual Connections)

Upgrade to Route B (maintaining persistent `(connA, connB)` shadow pairs with `stmt_id` rewriting) if calibration reveals:
1. `3s–10s` epochs are too long to dodge frequent sub-second/few-second workstation bursts, requiring `1s–2s` switching.
2. `SET SESSION_STATES` GC spikes leak past the warmup discard window and inflate A/A variance or false positives.
3. You need to compare TiDB versions with incompatible `SESSION_STATES` schemas.
