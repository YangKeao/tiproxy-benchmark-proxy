// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package stats

import (
	"math"
	"math/rand/v2"
	"sort"
	"testing"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/epoch"
	"github.com/stretchr/testify/require"
)

func TestPrimitives(t *testing.T) {
	vals := []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 1000}
	sort.Float64s(vals)
	tm := TrimmedMean(vals, 0.05, 0.35)
	// indices floor(0.5)=0 .. ceil(3.5)=4 -> {10,20,30,40} -> mean 25
	require.InDelta(t, 25.0, tm, 1e-6)

	adj := HolmBonferroni([]float64{0.01, 0.04, 0.03})
	require.InDelta(t, 0.03, adj[0], 1e-9)
	require.InDelta(t, 0.06, adj[2], 1e-9)
	require.InDelta(t, 0.06, adj[1], 1e-9)
}

func generateSyntheticDataset(rng *rand.Rand, blocks, samplesPerHalf int, deltaPct float64, withBursts bool) *RawDataset {
	ds := &RawDataset{
		Fingerprints: map[string]string{
			"sql:point": "SELECT c FROM sbtest1 WHERE id = ?",
		},
	}
	baseNS := 200000.0 // 200 us

	for b := 1; b <= blocks; b++ {
		order := "AB"
		if rng.IntN(2) == 1 {
			order = "BA"
		}
		// Block-level multiplicative factor c_k (e.g., thermal/freq drift)
		blockScale := 1.0 + 0.06*rng.NormFloat64()
		// Heteroscedastic block-level background noise burst
		noisyBlock := withBursts && (b%4 == 0)

		for i := 0; i < 2; i++ {
			be := string(order[i])
			theta := baseNS * blockScale
			if be == "B" {
				theta *= (1.0 + deltaPct/100.0)
			}
			extBusy := 0.05
			if noisyBlock {
				extBusy = 0.85
			}
			ds.Summaries = append(ds.Summaries, epoch.EpochSummary{
				BlockID:         b,
				PairOrder:       order,
				Backend:         be,
				SampleCount:     samplesPerHalf,
				ExtCPUBusyRatio: extBusy,
				CPUFreqMHzMean:  4400,
			})
			for s := 0; s < samplesPerHalf; s++ {
				// Right-skewed latency: theta + internal lognormal + optional single-sided burst spike
				internal := math.Exp(rng.NormFloat64()*0.12) * 0.05 * baseNS
				noise := 0.0
				if noisyBlock && rng.Float64() < 0.45 {
					noise = math.Abs(rng.ExpFloat64()) * 180000.0
				}
				rtt := int64(theta + internal + noise)
				ds.Samples = append(ds.Samples, epoch.SampleEntry{
					BlockID:      b,
					Backend:      be,
					ConnID:       1,
					Fingerprint:  "sql:point",
					TxnSeq:       uint64(s + 1),
					BackendRTTNS: rtt,
				})
			}
		}
	}
	return ds
}

func TestMonteCarloAACalibrationAndPower(t *testing.T) {
	opts := DefaultOptions()
	opts.Permutations = 1000
	opts.IncludePerStmt = false

	// 1. A/A Calibration across 200 synthetic noisy runs.
	const runs = 200
	reports := make([]*AnalysisReport, 0, runs)
	rng := rand.New(rand.NewPCG(777, 999))
	for r := 0; r < runs; r++ {
		ds := generateSyntheticDataset(rng, 20, 80, 0.0, true)
		opts.Seed = uint64(r + 1)
		rep := AnalyzeDataset(ds, opts)
		reports = append(reports, rep)
	}
	cal := AggregateAACalibration(reports, 0.05)
	t.Logf("A/A Calibration (200 runs): Perm FPR=%.3f, Wilc FPR=%.3f, MedianBias=%.4f%%",
		cal.PermutationFPR, cal.WilcoxonFPR, cal.MedianChangePct)
	require.LessOrEqual(t, cal.PermutationFPR, 0.09, "A/A FPR must remain controlled")
	require.Less(t, math.Abs(cal.MedianChangePct), 0.20, "A/A bias must be < 0.2%")

	// 2. Power test at +1.5% regression under right-skewed bursts.
	const powerRuns = 80
	detected := 0
	for r := 0; r < powerRuns; r++ {
		ds := generateSyntheticDataset(rng, 20, 100, 1.5, true)
		opts.Seed = uint64(1000 + r)
		rep := AnalyzeDataset(ds, opts)
		if rep.Overall != nil && rep.Overall.Permutation.Significant && rep.Overall.Permutation.WeightedChangePct > 0 {
			detected++
		}
	}
	power := float64(detected) / float64(powerRuns)
	t.Logf("Power at +1.5%% regression: %.2f%% (%d/%d)", power*100, detected, powerRuns)
	require.GreaterOrEqual(t, power, 0.85)
}

func TestStratifiedTPCCAndGating(t *testing.T) {
	ds := &RawDataset{
		Fingerprints: map[string]string{
			"txn:NewOrder": "Explicit transaction (NewOrder)",
			"txn:Payment":  "Explicit transaction (Payment)",
		},
	}
	rng := rand.New(rand.NewPCG(42, 84))
	for b := 1; b <= 18; b++ {
		for _, be := range []string{"A", "B"} {
			extBusy := 0.05
			if b == 1 {
				extBusy = 0.90 // should be gated symmetrically for BOTH A and B
			}
			ds.Summaries = append(ds.Summaries, epoch.EpochSummary{
				BlockID:         b,
				PairOrder:       "AB",
				Backend:         be,
				SampleCount:     60,
				ExtCPUBusyRatio: extBusy,
				CPUFreqMHzMean:  4400,
			})
			for i := 0; i < 30; i++ {
				noRTT := int64(500000 + rng.Float64()*5000)
				if be == "B" {
					noRTT += 25000 // +5% only on NewOrder
				}
				if b == 1 && be == "B" {
					noRTT += 5000000 // huge burst on gated block
				}
				ds.Samples = append(ds.Samples, epoch.SampleEntry{
					BlockID:      b,
					Backend:      be,
					Fingerprint:  "txn:NewOrder",
					BackendRTTNS: noRTT,
				})
				ds.Samples = append(ds.Samples, epoch.SampleEntry{
					BlockID:      b,
					Backend:      be,
					Fingerprint:  "txn:Payment",
					BackendRTTNS: int64(300000 + rng.Float64()*3000),
				})
			}
		}
	}

	opts := DefaultOptions()
	opts.MaxExtCPUBusy = 0.50
	opts.Permutations = 2000
	rep := AnalyzeDataset(ds, opts)
	require.Equal(t, 18, rep.TotalBlocks)
	require.Equal(t, 17, rep.CleanBlocks)
	require.Equal(t, 1, rep.GatedBlocks)
	require.Len(t, rep.Transactions, 2)
	require.NotNil(t, rep.CombinedTxn)

	var newOrder, payment *StratumResult
	for _, tr := range rep.Transactions {
		if tr.Name == "txn:NewOrder" {
			newOrder = tr
		} else if tr.Name == "txn:Payment" {
			payment = tr
		}
	}
	require.NotNil(t, newOrder)
	require.NotNil(t, payment)
	require.True(t, newOrder.HolmSignificant)
	require.InDelta(t, 5.0, newOrder.Permutation.WeightedChangePct, 1.0)
	require.False(t, payment.HolmSignificant)
	require.NotEmpty(t, FormatMarkdown(rep))
}
