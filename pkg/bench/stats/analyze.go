// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package stats

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/epoch"
)

type blockHalfKey struct {
	blockID int
	backend string
}

type blockPairSummary struct {
	blockID int
	sumA    *epoch.EpochSummary
	sumB    *epoch.EpochSummary
	clean   bool
}

// Analyze runs the four-step statistical inference pipeline on dir.
func Analyze(dir string, opts Options) (*AnalysisReport, error) {
	ds, err := LoadDataset(dir)
	if err != nil {
		return nil, err
	}
	rep := AnalyzeDataset(ds, opts)
	rep.Dir = dir
	return rep, nil
}

// AnalyzeDataset runs the four-step statistical inference pipeline on an in-memory RawDataset.
func AnalyzeDataset(ds *RawDataset, opts Options) *AnalysisReport {
	opts.setDefaults()
	rep := &AnalysisReport{
		Options:     opts,
		TotalEpochs: len(ds.Summaries),
	}

	// Group summaries by blockID.
	blocksMap := make(map[int]*blockPairSummary)
	var blockIDs []int
	var tel TelemetrySummary
	for i := range ds.Summaries {
		s := &ds.Summaries[i]
		tel.MeanDrainMS += s.DrainMS
		if s.DrainMS > tel.MaxDrainMS {
			tel.MaxDrainMS = s.DrainMS
		}
		tel.MeanWarmupMS += s.WarmupMS
		tel.MeanExtCPUBusy += s.ExtCPUBusyRatio
		if s.ExtCPUBusyRatio > tel.MaxExtCPUBusy {
			tel.MaxExtCPUBusy = s.ExtCPUBusyRatio
		}
		tel.MeanCPUFreqMHz += s.CPUFreqMHzMean
		if s.CPUFreqMHzMean > 0 && (tel.MinCPUFreqMHz == 0 || s.CPUFreqMHzMean < tel.MinCPUFreqMHz) {
			tel.MinCPUFreqMHz = s.CPUFreqMHzMean
		}
		tel.MeanSchedRunDelay += float64(s.SchedRunDelayNS)
		if s.SchedRunDelayNS > tel.MaxSchedRunDelay {
			tel.MaxSchedRunDelay = s.SchedRunDelayNS
		}

		bp, ok := blocksMap[s.BlockID]
		if !ok {
			bp = &blockPairSummary{blockID: s.BlockID}
			blocksMap[s.BlockID] = bp
			blockIDs = append(blockIDs, s.BlockID)
		}
		switch s.Backend {
		case "A":
			bp.sumA = s
		case "B":
			bp.sumB = s
		}
	}
	if n := float64(len(ds.Summaries)); n > 0 {
		tel.MeanDrainMS /= n
		tel.MeanWarmupMS /= n
		tel.MeanExtCPUBusy /= n
		tel.MeanCPUFreqMHz /= n
		tel.MeanSchedRunDelay /= n
	}
	rep.Telemetry = tel
	sort.Ints(blockIDs)

	var validBlocks []*blockPairSummary
	for _, bid := range blockIDs {
		bp := blocksMap[bid]
		if bp.sumA == nil || bp.sumB == nil {
			continue
		}
		bp.clean = epochClean(bp.sumA, opts) && epochClean(bp.sumB, opts)
		validBlocks = append(validBlocks, bp)
		rep.TotalBlocks++
		if bp.clean {
			rep.CleanBlocks++
		} else {
			rep.GatedBlocks++
		}
	}

	// Bucket samples by (blockID, backend) for overall statement latency, and by fingerprint.
	overallBuckets := make(map[blockHalfKey][]float64)
	stmtBuckets := make(map[string]map[blockHalfKey][]float64)
	fpCounts := make(map[string]int)

	for _, sm := range ds.Samples {
		if opts.ExcludeRollbacks && sm.IsRollback {
			continue
		}
		if sm.BackendRTTNS <= 0 {
			continue
		}
		val := float64(sm.BackendRTTNS)
		key := blockHalfKey{blockID: sm.BlockID, backend: sm.Backend}

		// Do not double-count txn:* or prep:* summaries inside the overall statement latency pool.
		if !strings.HasPrefix(sm.Fingerprint, "txn:") && !strings.HasPrefix(sm.Fingerprint, "prep:") {
			overallBuckets[key] = append(overallBuckets[key], val)
		}
		if opts.IncludePerStmt && sm.Fingerprint != "" {
			bmap, ok := stmtBuckets[sm.Fingerprint]
			if !ok {
				bmap = make(map[blockHalfKey][]float64)
				stmtBuckets[sm.Fingerprint] = bmap
			}
			bmap[key] = append(bmap[key], val)
			fpCounts[sm.Fingerprint]++
		}
	}

	rep.Overall = analyzeLatencyStratum("overall_statement_rtt", "", "latency_overall", validBlocks, overallBuckets, opts, true)

	// Hardware counter strata from epoch_summary.jsonl.
	hwDefs := []struct {
		name string
		unit string
		val  func(*epoch.EpochSummary) float64
	}{
		{"perf_instructions_per_op", "inst/op", func(s *epoch.EpochSummary) float64 {
			if s.SampleCount <= 0 || s.PerfInstructionsU == 0 {
				return 0
			}
			return float64(s.PerfInstructionsU) / float64(s.SampleCount)
		}},
		{"perf_cycles_per_op", "cycles/op", func(s *epoch.EpochSummary) float64 {
			if s.SampleCount <= 0 || s.PerfCyclesU == 0 {
				return 0
			}
			return float64(s.PerfCyclesU) / float64(s.SampleCount)
		}},
		{"perf_task_clock_ns_per_op", "ns/op", func(s *epoch.EpochSummary) float64 {
			if s.SampleCount <= 0 || s.PerfTaskClockNS == 0 {
				return 0
			}
			return float64(s.PerfTaskClockNS) / float64(s.SampleCount)
		}},
	}
	for _, hw := range hwDefs {
		if res := analyzeHardwareStratum(hw.name, hw.unit, validBlocks, hw.val, opts); res != nil {
			rep.Hardware = append(rep.Hardware, res)
		}
	}

	// Per-fingerprint strata sorted by descending sample count.
	if opts.IncludePerStmt {
		fps := make([]string, 0, len(stmtBuckets))
		for fp := range stmtBuckets {
			fps = append(fps, fp)
		}
		sort.Slice(fps, func(i, j int) bool {
			if fpCounts[fps[i]] != fpCounts[fps[j]] {
				return fpCounts[fps[i]] > fpCounts[fps[j]]
			}
			return fps[i] < fps[j]
		})
		for _, fp := range fps {
			kind := "latency_stmt"
			if strings.HasPrefix(fp, "txn:") {
				kind = "latency_txn"
			}
			res := analyzeLatencyStratum(fp, ds.Fingerprints[fp], kind, validBlocks, stmtBuckets[fp], opts, false)
			if res == nil {
				continue
			}
			if kind == "latency_txn" {
				rep.Transactions = append(rep.Transactions, res)
			} else {
				rep.Statements = append(rep.Statements, res)
			}
		}

		applyHolmCorrection(rep.Transactions, opts.Alpha)
		applyHolmCorrection(rep.Statements, opts.Alpha)

		if len(rep.Transactions) > 1 {
			rep.CombinedTxn = combineStratifiedTransactions(validBlocks, rep.Transactions, stmtBuckets, opts)
		}
	}

	return rep
}

func epochClean(s *epoch.EpochSummary, opts Options) bool {
	if opts.MaxExtCPUBusy > 0 && s.ExtCPUBusyRatio > opts.MaxExtCPUBusy {
		return false
	}
	if opts.MaxSchedRunDelayNS > 0 && s.SchedRunDelayNS > opts.MaxSchedRunDelayNS {
		return false
	}
	if opts.MinCPUFreqMHz > 0 && s.CPUFreqMHzMean > 0 && s.CPUFreqMHzMean < opts.MinCPUFreqMHz {
		return false
	}
	return true
}

func analyzeLatencyStratum(
	name, displaySQL, kind string,
	blocks []*blockPairSummary,
	buckets map[blockHalfKey][]float64,
	opts Options,
	computeShift bool,
) *StratumResult {
	var pairs []PairObservation
	var valsA, valsB []float64
	var p50Diffs, upperDiffs []float64
	var totalA, totalB int

	// Also track sorted per-block samples if Shift Function is requested.
	type sortedPair struct {
		a []float64
		b []float64
	}
	var sortedPairs []sortedPair

	for _, bp := range blocks {
		rawA := buckets[blockHalfKey{blockID: bp.blockID, backend: "A"}]
		rawB := buckets[blockHalfKey{blockID: bp.blockID, backend: "B"}]
		if len(rawA) < opts.MinSamples || len(rawB) < opts.MinSamples {
			continue
		}
		sa := append([]float64(nil), rawA...)
		sb := append([]float64(nil), rawB...)
		sort.Float64s(sa)
		sort.Float64s(sb)

		ta := TrimmedMean(sa, opts.TrimLow, opts.TrimHigh)
		tb := TrimmedMean(sb, opts.TrimLow, opts.TrimHigh)
		if ta <= 0 || tb <= 0 {
			continue
		}
		iqrA := Quantile(sa, 0.75) - Quantile(sa, 0.25)
		iqrB := Quantile(sb, 0.75) - Quantile(sb, 0.25)

		relSpread := (iqrA/ta + iqrB/tb)
		weight := 1.0 / (relSpread*relSpread + 1e-6)
		logDiff := math.Log(tb) - math.Log(ta)

		pairs = append(pairs, PairObservation{
			BlockID: bp.blockID,
			ValA:    ta,
			ValB:    tb,
			IQRA:    iqrA,
			IQRB:    iqrB,
			NA:      len(sa),
			NB:      len(sb),
			Clean:   bp.clean,
			LogDiff: logDiff,
			Weight:  weight,
		})
		valsA = append(valsA, ta)
		valsB = append(valsB, tb)
		totalA += len(sa)
		totalB += len(sb)

		p50A := Quantile(sa, 0.5)
		p50B := Quantile(sb, 0.5)
		if p50A > 0 && p50B > 0 {
			p50Diffs = append(p50Diffs, math.Log(p50B)-math.Log(p50A))
		}
		upA := TrimmedMean(sa, 0.0, opts.UpperTrimHigh)
		upB := TrimmedMean(sb, 0.0, opts.UpperTrimHigh)
		if upA > 0 && upB > 0 {
			upperDiffs = append(upperDiffs, math.Log(upB)-math.Log(upA))
		}
		if computeShift && bp.clean {
			sortedPairs = append(sortedPairs, sortedPair{a: sa, b: sb})
		}
	}

	if len(pairs) == 0 {
		return nil
	}

	diffs := make([]float64, 0, len(pairs))
	cleanCount := 0
	for _, p := range pairs {
		if p.Clean {
			diffs = append(diffs, p.LogDiff)
			cleanCount++
		}
	}
	if len(diffs) == 0 {
		for _, p := range pairs {
			diffs = append(diffs, p.LogDiff)
		}
	}

	wp := WilcoxonSignedRank(diffs)
	hlEst, hlLo, hlHi := HodgesLehmannAndCI(diffs, opts.Alpha)

	permP, permEst, permLo, permHi, ess := SymmetricPermutationTest(pairs, opts.UseHuber, opts.Permutations, opts.Seed)

	res := &StratumResult{
		Name:        name,
		DisplaySQL:  displaySQL,
		Kind:        kind,
		Unit:        "us",
		TotalBlocks: len(pairs),
		CleanBlocks: cleanCount,
		SamplesA:    totalA,
		SamplesB:    totalB,
		MedianA:     Median(valsA) / 1000.0,
		MedianB:     Median(valsB) / 1000.0,
		Wilcoxon: WilcoxonResult{
			PValue:        wp,
			HLEstimatePct: PctChangeFromLog(hlEst),
			CI95LowPct:    PctChangeFromLog(hlLo),
			CI95HighPct:   PctChangeFromLog(hlHi),
			Significant:   wp <= opts.Alpha,
		},
		Permutation: PermutationResult{
			PValue:              permP,
			WeightedChangePct:   PctChangeFromLog(permEst),
			WeightedCI95LowPct:  PctChangeFromLog(permLo),
			WeightedCI95HighPct: PctChangeFromLog(permHi),
			EffectiveESS:        ess,
			Significant:         permP <= opts.Alpha,
		},
	}

	if len(p50Diffs) > 0 {
		p50Est, _, _ := HodgesLehmannAndCI(p50Diffs, opts.Alpha)
		res.P50ChangePct = PctChangeFromLog(p50Est)
		res.P50WilcoxonP = WilcoxonSignedRank(p50Diffs)
	}
	if len(upperDiffs) > 0 {
		upEst, _, _ := HodgesLehmannAndCI(upperDiffs, opts.Alpha)
		res.UpperTrimChangePct = PctChangeFromLog(upEst)
		res.UpperTrimWilcoxonP = WilcoxonSignedRank(upperDiffs)
	}

	if computeShift && len(sortedPairs) > 0 {
		quantiles := []float64{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9}
		for _, q := range quantiles {
			qDiffs := make([]float64, 0, len(sortedPairs))
			for _, sp := range sortedPairs {
				qa := Quantile(sp.a, q)
				qb := Quantile(sp.b, q)
				if qa > 0 && qb > 0 {
					qDiffs = append(qDiffs, math.Log(qb)-math.Log(qa))
				}
			}
			if len(qDiffs) == 0 {
				continue
			}
			est, lo, hi := HodgesLehmannAndCI(qDiffs, opts.Alpha)
			res.ShiftFunction = append(res.ShiftFunction, QuantileShift{
				Quantile:      q,
				HLEstimatePct: PctChangeFromLog(est),
				CI95LowPct:    PctChangeFromLog(lo),
				CI95HighPct:   PctChangeFromLog(hi),
				PValue:        WilcoxonSignedRank(qDiffs),
			})
		}
	}

	return res
}

func analyzeHardwareStratum(
	name, unit string,
	blocks []*blockPairSummary,
	extract func(*epoch.EpochSummary) float64,
	opts Options,
) *StratumResult {
	var pairs []PairObservation
	var valsA, valsB []float64
	var diffs []float64
	var totalA, totalB int
	cleanCount := 0

	for _, bp := range blocks {
		va := extract(bp.sumA)
		vb := extract(bp.sumB)
		if va <= 0 || vb <= 0 {
			continue
		}
		d := math.Log(vb) - math.Log(va)
		pairs = append(pairs, PairObservation{
			BlockID: bp.blockID,
			ValA:    va,
			ValB:    vb,
			NA:      bp.sumA.SampleCount,
			NB:      bp.sumB.SampleCount,
			Clean:   bp.clean,
			LogDiff: d,
			Weight:  1.0,
		})
		valsA = append(valsA, va)
		valsB = append(valsB, vb)
		totalA += bp.sumA.SampleCount
		totalB += bp.sumB.SampleCount
		if bp.clean {
			diffs = append(diffs, d)
			cleanCount++
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	if len(diffs) == 0 {
		for _, p := range pairs {
			diffs = append(diffs, p.LogDiff)
		}
	}

	wp := WilcoxonSignedRank(diffs)
	hlEst, hlLo, hlHi := HodgesLehmannAndCI(diffs, opts.Alpha)
	permP, permEst, permLo, permHi, ess := SymmetricPermutationTest(pairs, opts.UseHuber, opts.Permutations, opts.Seed)

	return &StratumResult{
		Name:        name,
		Kind:        "hardware",
		Unit:        unit,
		TotalBlocks: len(pairs),
		CleanBlocks: cleanCount,
		SamplesA:    totalA,
		SamplesB:    totalB,
		MedianA:     Median(valsA),
		MedianB:     Median(valsB),
		Wilcoxon: WilcoxonResult{
			PValue:        wp,
			HLEstimatePct: PctChangeFromLog(hlEst),
			CI95LowPct:    PctChangeFromLog(hlLo),
			CI95HighPct:   PctChangeFromLog(hlHi),
			Significant:   wp <= opts.Alpha,
		},
		Permutation: PermutationResult{
			PValue:              permP,
			WeightedChangePct:   PctChangeFromLog(permEst),
			WeightedCI95LowPct:  PctChangeFromLog(permLo),
			WeightedCI95HighPct: PctChangeFromLog(permHi),
			EffectiveESS:        ess,
			Significant:         permP <= opts.Alpha,
		},
	}
}

func applyHolmCorrection(strata []*StratumResult, alpha float64) {
	if len(strata) == 0 {
		return
	}
	pVals := make([]float64, len(strata))
	for i, s := range strata {
		pVals[i] = s.Permutation.PValue
	}
	adj := HolmBonferroni(pVals)
	for i, s := range strata {
		s.HolmAdjustedP = adj[i]
		s.HolmSignificant = adj[i] <= alpha
	}
}

func combineStratifiedTransactions(
	blocks []*blockPairSummary,
	txns []*StratumResult,
	stmtBuckets map[string]map[blockHalfKey][]float64,
	opts Options,
) *StratumResult {
	// Symmetric fixed prior weight pi_t proportional to total samples (A + B) per txn type.
	priors := make(map[string]float64, len(txns))
	var totalWeight float64
	for _, t := range txns {
		w := float64(t.SamplesA + t.SamplesB)
		priors[t.Name] = w
		totalWeight += w
	}
	if totalWeight <= 0 {
		return nil
	}
	for k := range priors {
		priors[k] /= totalWeight
	}

	var pairs []PairObservation
	var diffs []float64
	cleanCount := 0
	for _, bp := range blocks {
		var dSum, piSum float64
		var totalNA, totalNB int
		for _, t := range txns {
			bmap := stmtBuckets[t.Name]
			rawA := bmap[blockHalfKey{blockID: bp.blockID, backend: "A"}]
			rawB := bmap[blockHalfKey{blockID: bp.blockID, backend: "B"}]
			if len(rawA) < opts.MinSamples || len(rawB) < opts.MinSamples {
				continue
			}
			sa := append([]float64(nil), rawA...)
			sb := append([]float64(nil), rawB...)
			sort.Float64s(sa)
			sort.Float64s(sb)
			ta := TrimmedMean(sa, opts.TrimLow, opts.TrimHigh)
			tb := TrimmedMean(sb, opts.TrimLow, opts.TrimHigh)
			if ta <= 0 || tb <= 0 {
				continue
			}
			pi := priors[t.Name]
			dSum += pi * (math.Log(tb) - math.Log(ta))
			piSum += pi
			totalNA += len(sa)
			totalNB += len(sb)
		}
		if piSum <= 0 {
			continue
		}
		d := dSum / piSum
		pairs = append(pairs, PairObservation{
			BlockID: bp.blockID,
			NA:      totalNA,
			NB:      totalNB,
			Clean:   bp.clean,
			LogDiff: d,
			Weight:  1.0,
		})
		if bp.clean {
			diffs = append(diffs, d)
			cleanCount++
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	if len(diffs) == 0 {
		for _, p := range pairs {
			diffs = append(diffs, p.LogDiff)
		}
	}
	wp := WilcoxonSignedRank(diffs)
	hlEst, hlLo, hlHi := HodgesLehmannAndCI(diffs, opts.Alpha)
	permP, permEst, permLo, permHi, ess := SymmetricPermutationTest(pairs, opts.UseHuber, opts.Permutations, opts.Seed)

	return &StratumResult{
		Name:        "combined_weighted_txn",
		Kind:        "latency_txn_combined",
		Unit:        "ratio",
		TotalBlocks: len(pairs),
		CleanBlocks: cleanCount,
		Wilcoxon: WilcoxonResult{
			PValue:        wp,
			HLEstimatePct: PctChangeFromLog(hlEst),
			CI95LowPct:    PctChangeFromLog(hlLo),
			CI95HighPct:   PctChangeFromLog(hlHi),
			Significant:   wp <= opts.Alpha,
		},
		Permutation: PermutationResult{
			PValue:              permP,
			WeightedChangePct:   PctChangeFromLog(permEst),
			WeightedCI95LowPct:  PctChangeFromLog(permLo),
			WeightedCI95HighPct: PctChangeFromLog(permHi),
			EffectiveESS:        ess,
			Significant:         permP <= opts.Alpha,
		},
	}
}

// AggregateAACalibration summarizes false-positive rate and median bias across A/A runs.
func AggregateAACalibration(reports []*AnalysisReport, alpha float64) *AACalibrationReport {
	if alpha <= 0 {
		alpha = 0.05
	}
	out := &AACalibrationReport{
		Runs:  len(reports),
		Alpha: alpha,
	}
	if len(reports) == 0 {
		return out
	}
	var absSum float64
	for _, r := range reports {
		if r == nil || r.Overall == nil {
			continue
		}
		if r.Overall.Wilcoxon.PValue <= alpha {
			out.WilcoxonRejects++
		}
		if r.Overall.Permutation.PValue <= alpha {
			out.PermutationRejects++
		}
		out.WilcoxonPValues = append(out.WilcoxonPValues, r.Overall.Wilcoxon.PValue)
		out.PermutationPValues = append(out.PermutationPValues, r.Overall.Permutation.PValue)
		est := r.Overall.Permutation.WeightedChangePct
		out.OverallEstimatesPct = append(out.OverallEstimatesPct, est)
		absSum += math.Abs(est)
	}
	n := float64(len(out.OverallEstimatesPct))
	if n > 0 {
		out.WilcoxonFPR = float64(out.WilcoxonRejects) / n
		out.PermutationFPR = float64(out.PermutationRejects) / n
		out.MedianChangePct = Median(out.OverallEstimatesPct)
		out.MeanAbsBiasPct = absSum / n
	}
	out.PassFPR = out.PermutationFPR <= 0.10
	out.PassBias = math.Abs(out.MedianChangePct) < 0.20
	return out
}

// Unused fmt guard.
var _ = fmt.Sprintf
