// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package epoch

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/telemetry"
	"go.uber.org/zap"
)

// Phase represents the global micro-epoch lifecycle state.
type Phase string

const (
	PhaseWaiting   Phase = "WAITING"
	PhaseSwitch    Phase = "SWITCH"
	PhaseDrain     Phase = "DRAIN"
	PhaseWarmup    Phase = "WARMUP"
	PhaseRecording Phase = "RECORDING"
	PhaseDone      Phase = "DONE"
)

// NoiseGate defines blinded exogenous thresholds for adaptive clean-block counting.
// It NEVER inspects latency or A/B difference.
type NoiseGate struct {
	MaxExtCPUBusyRatio float64
	MaxSchedRunDelayNS uint64
	MinCPUFreqMHz      float64
}

func (ng NoiseGate) isClean(m telemetry.Metrics) bool {
	if ng.MaxExtCPUBusyRatio > 0 && m.ExtCPUBusyRatio > ng.MaxExtCPUBusyRatio {
		return false
	}
	if ng.MaxSchedRunDelayNS > 0 && m.SchedRunDelayNS > ng.MaxSchedRunDelayNS {
		return false
	}
	if ng.MinCPUFreqMHz > 0 && m.CPUFreqMHzMean > 0 && m.CPUFreqMHzMean < ng.MinCPUFreqMHz {
		return false
	}
	return true
}

// CoordinatorConfig configures the Route A randomized paired-block micro-epoch scheduler.
type CoordinatorConfig struct {
	Blocks            int
	TargetCleanBlocks int // if > 0, stop once cleanBlocks >= TargetCleanBlocks (up to MaxBlocks)
	MaxBlocks         int
	WarmupDuration    time.Duration
	RecordDuration    time.Duration
	DrainTimeout      time.Duration
	WaitForClients    bool
	Seed              uint64
	OutDir            string
	Telemetry         telemetry.Config
	NoiseGate         NoiseGate
	MonotonicStart    time.Time
}

func (c *CoordinatorConfig) setDefaults() {
	if c.Blocks <= 0 {
		c.Blocks = 10
	}
	if c.TargetCleanBlocks > 0 && c.MaxBlocks <= 0 {
		c.MaxBlocks = max(c.TargetCleanBlocks*3, c.Blocks)
	}
	if c.MaxBlocks <= 0 {
		c.MaxBlocks = c.Blocks
	}
	if c.WarmupDuration <= 0 {
		c.WarmupDuration = 1 * time.Second
	}
	if c.RecordDuration <= 0 {
		c.RecordDuration = 6 * time.Second
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = 15 * time.Second
	}
	if c.MonotonicStart.IsZero() {
		c.MonotonicStart = time.Now()
	}
}

// StatusSnapshot is exposed via Admin HTTP /status.
type StatusSnapshot struct {
	Phase          Phase  `json:"phase"`
	BlockID        int    `json:"block_id"`
	CleanBlocks    int    `json:"clean_blocks"`
	TargetBlocks   int    `json:"target_blocks"`
	ActiveBackend  string `json:"active_backend"`
	PairOrder      string `json:"pair_order"`
	Done           bool   `json:"done"`
	ConnsA         int64  `json:"conns_a"`
	ConnsB         int64  `json:"conns_b"`
	InflightA      int64  `json:"inflight_a"`
	InflightB      int64  `json:"inflight_b"`
	SamplesWritten int64  `json:"samples_written"`
	SamplesDropped int64  `json:"samples_dropped"`
	RedirectOK     int64  `json:"redirect_ok"`
	RedirectFail   int64  `json:"redirect_fail"`
}

// Coordinator orchestrates randomized AB/BA paired blocks and synchronized telemetry.
type Coordinator struct {
	cfg       CoordinatorConfig
	logger    *zap.Logger
	router    *ABEpochRouter
	writer    *jsonlWriter
	telemetry *telemetry.Collector
	rng       *rand.Rand

	statusMu sync.RWMutex
	phase    Phase
	blockID  int
	clean    int
	order    string
	done     bool

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	errMu    sync.Mutex
	runErr   error
}

// NewCoordinator constructs the router, JSONL writer, telemetry collector, and coordinator.
func NewCoordinator(logger *zap.Logger, addrA, addrB string, pidA, pidB int, cfg CoordinatorConfig) (*Coordinator, *ABEpochRouter, error) {
	cfg.setDefaults()
	writer, err := newJSONLWriter(cfg.OutDir)
	if err != nil {
		return nil, nil, err
	}
	rt := NewABEpochRouter(logger.Named("router"), addrA, addrB, pidA, pidB, writer)
	seed := cfg.Seed
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	c := &Coordinator{
		cfg:       cfg,
		logger:    logger,
		router:    rt,
		writer:    writer,
		telemetry: telemetry.NewCollector(cfg.Telemetry),
		rng:       rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		phase:     PhaseWaiting,
		stopCh:    make(chan struct{}),
		doneCh:    make(chan struct{}),
	}
	return c, rt, nil
}

// Run executes the block schedule until completion, Stop(), or ctx cancellation.
func (c *Coordinator) Run(ctx context.Context) error {
	defer func() {
		c.setPhase(PhaseDone)
		c.setDone()
		if err := c.writer.WriteJSONFile("fingerprints.json", c.router.tracker.SnapshotCatalog()); err != nil {
			c.logger.Warn("failed to write fingerprints.json", zap.Error(err))
		}
		meta := map[string]any{
			"blocks_executed":     c.getBlockID(),
			"clean_blocks":        c.getCleanBlocks(),
			"target_clean_blocks": c.cfg.TargetCleanBlocks,
			"warmup_ms":           c.cfg.WarmupDuration.Milliseconds(),
			"record_ms":           c.cfg.RecordDuration.Milliseconds(),
			"redirect_ok":         c.router.redirectOK.Load(),
			"redirect_fail":       c.router.redirectFail.Load(),
			"samples_written":     c.writer.samplesTotal.Load(),
			"samples_dropped":     c.writer.droppedTotal.Load(),
		}
		if err := c.writer.WriteJSONFile("run_meta.json", meta); err != nil {
			c.logger.Warn("failed to write run_meta.json", zap.Error(err))
		}
		if err := c.writer.Close(); err != nil {
			c.logger.Warn("failed to close JSONL writer", zap.Error(err))
		}
		close(c.doneCh)
	}()

	if c.cfg.WaitForClients {
		c.setPhase(PhaseWaiting)
		c.logger.Info("waiting for initial benchmark traffic before starting blocks")
		select {
		case <-c.router.trafficCh:
		case <-c.stopCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	limit := c.cfg.Blocks
	if c.cfg.TargetCleanBlocks > 0 {
		limit = c.cfg.MaxBlocks
	}

	for block := 1; block <= limit; block++ {
		if c.shouldStop(ctx) {
			break
		}
		pairOrder := "AB"
		if c.rng.IntN(2) == 1 {
			pairOrder = "BA"
		}
		c.setBlockMeta(block, pairOrder)
		c.logger.Info("starting paired block", zap.Int("block_id", block), zap.String("pair_order", pairOrder))

		var summaries [2]EpochSummary
		var okPair = true
		for i := 0; i < 2; i++ {
			targetID := string(pairOrder[i])
			sum, ok := c.runHalfBlock(ctx, block, pairOrder, targetID)
			if !ok {
				okPair = false
				break
			}
			summaries[i] = sum
		}
		if !okPair {
			break
		}

		// Blinded symmetric noise gate (reads only exogenous telemetry of BOTH halves).
		if c.cfg.NoiseGate.isClean(telemetry.Metrics{
			ExtCPUBusyRatio: summaries[0].ExtCPUBusyRatio,
			SchedRunDelayNS: summaries[0].SchedRunDelayNS,
			CPUFreqMHzMean:  summaries[0].CPUFreqMHzMean,
		}) && c.cfg.NoiseGate.isClean(telemetry.Metrics{
			ExtCPUBusyRatio: summaries[1].ExtCPUBusyRatio,
			SchedRunDelayNS: summaries[1].SchedRunDelayNS,
			CPUFreqMHzMean:  summaries[1].CPUFreqMHzMean,
		}) {
			c.incCleanBlocks()
		}

		if c.cfg.TargetCleanBlocks > 0 && c.getCleanBlocks() >= c.cfg.TargetCleanBlocks {
			c.logger.Info("reached target clean blocks, stopping",
				zap.Int("clean_blocks", c.getCleanBlocks()), zap.Int("total_blocks", block))
			break
		}
	}
	return c.getRunErr()
}

func (c *Coordinator) runHalfBlock(ctx context.Context, blockID int, pairOrder, targetID string) (EpochSummary, bool) {
	var summary EpochSummary
	target := c.router.setActiveTarget(targetID)
	other := c.router.otherBackend(targetID)

	// 1. SWITCH
	c.setPhase(PhaseSwitch)
	drainStart := time.Now()
	c.router.redirectAwayFrom(target)

	// 2. DRAIN (wait until old backend has zero connections and zero inflight requests)
	c.setPhase(PhaseDrain)
	if !c.waitDrain(ctx, target, other.ID()) {
		return summary, false
	}
	drainMS := float64(time.Since(drainStart).Microseconds()) / 1000.0

	// 3. WARMUP (traffic runs on target, samples discarded)
	c.setPhase(PhaseWarmup)
	warmupStart := time.Now()
	if !c.sleepInterruptible(ctx, c.cfg.WarmupDuration) {
		return summary, false
	}
	warmupMS := float64(time.Since(warmupStart).Microseconds()) / 1000.0

	// 4. RECORDING (synchronized sample gate + telemetry window)
	c.setPhase(PhaseRecording)
	telWin := c.telemetry.StartWindow(target.PID())
	gate := &recordGate{
		blockID: blockID,
		backend: targetID,
	}
	startTSNS := time.Since(c.cfg.MonotonicStart).Nanoseconds()
	c.router.gate.Store(gate)

	completed := c.sleepInterruptible(ctx, c.cfg.RecordDuration)

	c.router.gate.Store(nil)
	endTSNS := time.Since(c.cfg.MonotonicStart).Nanoseconds()
	gate.mu.Lock()
	gate.closed = true
	gate.mu.Unlock()

	c.router.writer.FlushBarrier()
	telMetrics := c.telemetry.StopWindow(telWin)

	summary = EpochSummary{
		BlockID:           blockID,
		PairOrder:         pairOrder,
		Backend:           targetID,
		TiDBPID:           target.PID(),
		StartTSNS:         startTSNS,
		EndTSNS:           endTSNS,
		WarmupMS:          warmupMS,
		DrainMS:           drainMS,
		SampleCount:       int(gate.sampleCount.Load()),
		PerfInstructionsU: telMetrics.PerfInstructionsU,
		PerfCyclesU:       telMetrics.PerfCyclesU,
		PerfTaskClockNS:   telMetrics.PerfTaskClockNS,
		SchedRunDelayNS:   telMetrics.SchedRunDelayNS,
		ExtCPUBusyRatio:   telMetrics.ExtCPUBusyRatio,
		CPUFreqMHzMean:    telMetrics.CPUFreqMHzMean,
	}
	if err := c.writer.WriteSummary(summary); err != nil {
		c.setRunErr(err)
		return summary, false
	}

	c.logger.Info("completed half-block",
		zap.Int("block_id", blockID),
		zap.String("backend", targetID),
		zap.Float64("drain_ms", drainMS),
		zap.Float64("warmup_ms", warmupMS),
		zap.Int("samples", summary.SampleCount),
		zap.Uint64("perf_inst", summary.PerfInstructionsU),
		zap.Float64("freq_mhz", summary.CPUFreqMHzMean),
		zap.Float64("ext_busy", summary.ExtCPUBusyRatio),
	)
	return summary, completed
}

func (c *Coordinator) waitDrain(ctx context.Context, target *ABBackend, otherID string) bool {
	if c.router.connsOn(otherID) == 0 && c.router.inflightOn(otherID) == 0 {
		return true
	}
	deadline := time.Now().Add(c.cfg.DrainTimeout)
	pollTicker := time.NewTicker(5 * time.Millisecond)
	defer pollTicker.Stop()
	retryTicker := time.NewTicker(50 * time.Millisecond)
	defer retryTicker.Stop()

	for {
		if c.router.connsOn(otherID) == 0 && c.router.inflightOn(otherID) == 0 {
			return true
		}
		if time.Now().After(deadline) {
			c.logger.Warn("drain timeout exceeded; proceeding with best effort",
				zap.String("other_backend", otherID),
				zap.Int64("conns_remaining", c.router.connsOn(otherID)),
				zap.Int64("inflight_remaining", c.router.inflightOn(otherID)))
			return true
		}
		select {
		case <-c.stopCh:
			return false
		case <-ctx.Done():
			return false
		case <-retryTicker.C:
			c.router.redirectAwayFrom(target)
		case <-pollTicker.C:
		}
	}
}

func (c *Coordinator) sleepInterruptible(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-c.stopCh:
		return false
	case <-ctx.Done():
		return false
	}
}

func (c *Coordinator) shouldStop(ctx context.Context) bool {
	select {
	case <-c.stopCh:
		return true
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

// Stop signals the coordinator to finish early and flush outputs.
func (c *Coordinator) Stop() {
	c.stopOnce.Do(func() {
		close(c.stopCh)
	})
}

// Done returns a channel that closes when Run has flushed and exited.
func (c *Coordinator) Done() <-chan struct{} {
	return c.doneCh
}

// Status returns a snapshot of coordinator and router metrics.
func (c *Coordinator) Status() StatusSnapshot {
	c.statusMu.RLock()
	phase := c.phase
	blockID := c.blockID
	clean := c.clean
	order := c.order
	done := c.done
	c.statusMu.RUnlock()

	targetBlocks := c.cfg.Blocks
	if c.cfg.TargetCleanBlocks > 0 {
		targetBlocks = c.cfg.TargetCleanBlocks
	}
	active := ""
	if be := c.router.getActiveTarget(); be != nil {
		active = be.ID()
	}
	return StatusSnapshot{
		Phase:          phase,
		BlockID:        blockID,
		CleanBlocks:    clean,
		TargetBlocks:   targetBlocks,
		ActiveBackend:  active,
		PairOrder:      order,
		Done:           done,
		ConnsA:         c.router.connsA.Load(),
		ConnsB:         c.router.connsB.Load(),
		InflightA:      c.router.inflightA.Load(),
		InflightB:      c.router.inflightB.Load(),
		SamplesWritten: c.writer.samplesTotal.Load(),
		SamplesDropped: c.writer.droppedTotal.Load(),
		RedirectOK:     c.router.redirectOK.Load(),
		RedirectFail:   c.router.redirectFail.Load(),
	}
}

func (c *Coordinator) setPhase(p Phase) {
	c.statusMu.Lock()
	c.phase = p
	c.statusMu.Unlock()
}

func (c *Coordinator) setBlockMeta(blockID int, order string) {
	c.statusMu.Lock()
	c.blockID = blockID
	c.order = order
	c.statusMu.Unlock()
}

func (c *Coordinator) incCleanBlocks() {
	c.statusMu.Lock()
	c.clean++
	c.statusMu.Unlock()
}

func (c *Coordinator) getBlockID() int {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.blockID
}

func (c *Coordinator) getCleanBlocks() int {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.clean
}

func (c *Coordinator) setDone() {
	c.statusMu.Lock()
	c.done = true
	c.statusMu.Unlock()
}

func (c *Coordinator) setRunErr(err error) {
	c.errMu.Lock()
	if c.runErr == nil {
		c.runErr = err
	}
	c.errMu.Unlock()
}

func (c *Coordinator) getRunErr() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.runErr
}
