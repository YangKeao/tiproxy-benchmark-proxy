// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package stats

import "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/epoch"

// Options configures the four-step paired-block statistical inference pipeline.
type Options struct {
	TrimLow            float64 `json:"trim_low"`
	TrimHigh           float64 `json:"trim_high"`
	UpperTrimHigh      float64 `json:"upper_trim_high"`
	MinSamples         int     `json:"min_samples"`
	ExcludeRollbacks   bool    `json:"exclude_rollbacks"`
	Alpha              float64 `json:"alpha"`
	Permutations       int     `json:"permutations"`
	Seed               uint64  `json:"seed"`
	UseHuber           bool    `json:"use_huber"`
	MaxExtCPUBusy      float64 `json:"max_ext_cpu_busy"`
	MaxSchedRunDelayNS uint64  `json:"max_sched_run_delay_ns"`
	MinCPUFreqMHz      float64 `json:"min_cpu_freq_mhz"`
	IncludePerStmt     bool    `json:"include_per_stmt"`
}

func DefaultOptions() Options {
	return Options{
		TrimLow:          0.05,
		TrimHigh:         0.35,
		UpperTrimHigh:    0.85,
		MinSamples:       20,
		ExcludeRollbacks: true,
		Alpha:            0.05,
		Permutations:     20000,
		Seed:             42,
		UseHuber:         true,
		IncludePerStmt:   true,
	}
}

func (o *Options) setDefaults() {
	def := DefaultOptions()
	if o.TrimHigh <= o.TrimLow || o.TrimHigh > 1 {
		o.TrimLow = def.TrimLow
		o.TrimHigh = def.TrimHigh
	}
	if o.UpperTrimHigh <= 0 || o.UpperTrimHigh > 1 {
		o.UpperTrimHigh = def.UpperTrimHigh
	}
	if o.MinSamples <= 0 {
		o.MinSamples = def.MinSamples
	}
	if o.Alpha <= 0 || o.Alpha >= 1 {
		o.Alpha = def.Alpha
	}
	if o.Permutations <= 0 {
		o.Permutations = def.Permutations
	}
	if o.Seed == 0 {
		o.Seed = def.Seed
	}
}

// RawDataset holds loaded epoch summaries, samples, and fingerprint catalog.
type RawDataset struct {
	Summaries    []epoch.EpochSummary
	Samples      []epoch.SampleEntry
	Fingerprints map[string]string
}

// PairObservation represents one paired block (A_k, B_k) for a metric/stratum.
type PairObservation struct {
	BlockID int     `json:"block_id"`
	ValA    float64 `json:"val_a"`
	ValB    float64 `json:"val_b"`
	IQRA    float64 `json:"iqr_a"`
	IQRB    float64 `json:"iqr_b"`
	NA      int     `json:"n_a"`
	NB      int     `json:"n_b"`
	Clean   bool    `json:"clean"`
	LogDiff float64 `json:"log_diff"`
	Weight  float64 `json:"weight"`
}

// QuantileShift summarizes the B-vs-A difference at a single quantile (Shift Function).
type QuantileShift struct {
	Quantile      float64 `json:"quantile"`
	HLEstimatePct float64 `json:"hl_estimate_pct"`
	CI95LowPct    float64 `json:"ci95_low_pct"`
	CI95HighPct   float64 `json:"ci95_high_pct"`
	PValue        float64 `json:"p_value"`
}

// WilcoxonResult summarizes the Wilcoxon signed-rank test and Hodges-Lehmann estimator.
type WilcoxonResult struct {
	PValue        float64 `json:"p_value"`
	HLEstimatePct float64 `json:"hl_estimate_pct"`
	CI95LowPct    float64 `json:"ci95_low_pct"`
	CI95HighPct   float64 `json:"ci95_high_pct"`
	Significant   bool    `json:"significant"`
}

// PermutationResult summarizes the symmetric-weight sign-flip permutation test.
type PermutationResult struct {
	PValue              float64 `json:"p_value"`
	WeightedChangePct   float64 `json:"weighted_change_pct"`
	WeightedCI95LowPct  float64 `json:"weighted_ci95_low_pct"`
	WeightedCI95HighPct float64 `json:"weighted_ci95_high_pct"`
	EffectiveESS        float64 `json:"effective_ess"`
	Significant         bool    `json:"significant"`
}

// StratumResult contains full statistical inference output for one metric or SQL/txn stratum.
type StratumResult struct {
	Name               string            `json:"name"`
	DisplaySQL         string            `json:"display_sql,omitempty"`
	Kind               string            `json:"kind"` // latency_overall, latency_stmt, latency_txn, hardware
	Unit               string            `json:"unit"`
	TotalBlocks        int               `json:"total_blocks"`
	CleanBlocks        int               `json:"clean_blocks"`
	SamplesA           int               `json:"samples_a"`
	SamplesB           int               `json:"samples_b"`
	MedianA            float64           `json:"median_a"`
	MedianB            float64           `json:"median_b"`
	Wilcoxon           WilcoxonResult    `json:"wilcoxon"`
	Permutation        PermutationResult `json:"permutation"`
	HolmAdjustedP      float64           `json:"holm_adjusted_p,omitempty"`
	HolmSignificant    bool              `json:"holm_significant,omitempty"`
	P50ChangePct       float64           `json:"p50_change_pct,omitempty"`
	P50WilcoxonP       float64           `json:"p50_wilcoxon_p,omitempty"`
	UpperTrimChangePct float64           `json:"upper_trim_change_pct,omitempty"`
	UpperTrimWilcoxonP float64           `json:"upper_trim_wilcoxon_p,omitempty"`
	ShiftFunction      []QuantileShift   `json:"shift_function,omitempty"`
}

// TelemetrySummary summarizes exogenous telemetry across all recorded half-blocks.
type TelemetrySummary struct {
	MeanDrainMS       float64 `json:"mean_drain_ms"`
	MaxDrainMS        float64 `json:"max_drain_ms"`
	MeanWarmupMS      float64 `json:"mean_warmup_ms"`
	MeanExtCPUBusy    float64 `json:"mean_ext_cpu_busy"`
	MaxExtCPUBusy     float64 `json:"max_ext_cpu_busy"`
	MeanCPUFreqMHz    float64 `json:"mean_cpu_freq_mhz"`
	MinCPUFreqMHz     float64 `json:"min_cpu_freq_mhz"`
	MaxSchedRunDelay  uint64  `json:"max_sched_run_delay_ns"`
	MeanSchedRunDelay float64 `json:"mean_sched_run_delay_ns"`
}

// AnalysisReport is the complete JSON/Markdown output of `benchproxy analyze`.
type AnalysisReport struct {
	Dir          string           `json:"dir"`
	Options      Options          `json:"options"`
	TotalEpochs  int              `json:"total_epochs"`
	TotalBlocks  int              `json:"total_blocks"`
	CleanBlocks  int              `json:"clean_blocks"`
	GatedBlocks  int              `json:"gated_blocks"`
	Telemetry    TelemetrySummary `json:"telemetry"`
	Overall      *StratumResult   `json:"overall,omitempty"`
	Hardware     []*StratumResult `json:"hardware,omitempty"`
	Transactions []*StratumResult `json:"transactions,omitempty"`
	CombinedTxn  *StratumResult   `json:"combined_txn,omitempty"`
	Statements   []*StratumResult `json:"statements,omitempty"`
}

// AACalibrationReport aggregates multiple A/A AnalysisReports.
type AACalibrationReport struct {
	Runs                    int       `json:"runs"`
	Alpha                   float64   `json:"alpha"`
	WilcoxonRejects         int       `json:"wilcoxon_rejects"`
	WilcoxonFPR             float64   `json:"wilcoxon_fpr"`
	PermutationRejects      int       `json:"permutation_rejects"`
	PermutationFPR          float64   `json:"permutation_fpr"`
	MedianChangePct         float64   `json:"median_change_pct"`
	MeanAbsBiasPct          float64   `json:"mean_abs_bias_pct"`
	PermutationPValues      []float64 `json:"permutation_p_values"`
	WilcoxonPValues         []float64 `json:"wilcoxon_p_values"`
	OverallEstimatesPct     []float64 `json:"overall_estimates_pct"`
	PassFPR                 bool      `json:"pass_fpr"`
	PassBias                bool      `json:"pass_bias"`
}
