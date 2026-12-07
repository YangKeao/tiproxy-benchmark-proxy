// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package stats

import (
	"fmt"
	"strings"
)

// FormatMarkdown renders an AnalysisReport as a human-readable Markdown report.
func FormatMarkdown(r *AnalysisReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Benchmark A/B Analysis Report\n\n")
	if r.Dir != "" {
		fmt.Fprintf(&b, "- **Dataset**: `%s`\n", r.Dir)
	}
	fmt.Fprintf(&b, "- **Blocks**: %d total (%d clean, %d gated), %d half-epochs\n",
		r.TotalBlocks, r.CleanBlocks, r.GatedBlocks, r.TotalEpochs)
	fmt.Fprintf(&b, "- **Lower Trimmed Mean Window**: `[%.0f%%, %.0f%%]`, MinSamples/half: `%d`, ExcludeRollbacks: `%v`, Alpha: `%.3f`\n",
		r.Options.TrimLow*100, r.Options.TrimHigh*100, r.Options.MinSamples, r.Options.ExcludeRollbacks, r.Options.Alpha)
	fmt.Fprintf(&b, "- **Telemetry Summary**: mean drain `%.2f ms` (max `%.2f ms`), mean warmup `%.2f ms`, mean ext CPU busy `%.3f` (max `%.3f`), mean CPU freq `%.1f MHz` (min `%.1f MHz`), max sched run_delay `%d ns`\n\n",
		r.Telemetry.MeanDrainMS, r.Telemetry.MaxDrainMS, r.Telemetry.MeanWarmupMS,
		r.Telemetry.MeanExtCPUBusy, r.Telemetry.MaxExtCPUBusy,
		r.Telemetry.MeanCPUFreqMHz, r.Telemetry.MinCPUFreqMHz, r.Telemetry.MaxSchedRunDelay)

	if r.Overall != nil {
		fmt.Fprintf(&b, "## Overall Statement Latency (`%s`)\n\n", r.Overall.Name)
		writeStratumTable(&b, []*StratumResult{r.Overall}, false)
		fmt.Fprintf(&b, "- **P50 Change**: `%+.3f%%` (Wilcoxon `p=%.4f`), **Upper-Trim [0,85%%] Change**: `%+.3f%%` (Wilcoxon `p=%.4f`)\n\n",
			r.Overall.P50ChangePct, r.Overall.P50WilcoxonP, r.Overall.UpperTrimChangePct, r.Overall.UpperTrimWilcoxonP)

		if len(r.Overall.ShiftFunction) > 0 {
			fmt.Fprintf(&b, "### Shift Function (Decile B vs A)\n\n")
			fmt.Fprintf(&b, "| Quantile | HL Change (%%) | 95%% CI (%%) | Wilcoxon p |\n")
			fmt.Fprintf(&b, "| :--- | ---: | ---: | ---: |\n")
			for _, sf := range r.Overall.ShiftFunction {
				fmt.Fprintf(&b, "| Q%.1f | %+.3f%% | [%+.3f%%, %+.3f%%] | %.4f |\n",
					sf.Quantile, sf.HLEstimatePct, sf.CI95LowPct, sf.CI95HighPct, sf.PValue)
			}
			b.WriteByte('\n')
		}
	}

	if len(r.Hardware) > 0 {
		fmt.Fprintf(&b, "## Hardware Counters (`perf stat`)\n\n")
		writeStratumTable(&b, r.Hardware, false)
		b.WriteByte('\n')
	}

	if len(r.Transactions) > 0 {
		fmt.Fprintf(&b, "## Transaction Strata (Holm-Bonferroni Adjusted)\n\n")
		writeStratumTable(&b, r.Transactions, true)
		if r.CombinedTxn != nil {
			fmt.Fprintf(&b, "\n- **Combined Prior-Weighted Txn**: Perm `%+.3f%%` (95%% CI `[%+.3f%%, %+.3f%%]`, `p=%.4f`, sig=`%v`), Wilcoxon `%+.3f%%` (`p=%.4f`)\n",
				r.CombinedTxn.Permutation.WeightedChangePct,
				r.CombinedTxn.Permutation.WeightedCI95LowPct,
				r.CombinedTxn.Permutation.WeightedCI95HighPct,
				r.CombinedTxn.Permutation.PValue,
				r.CombinedTxn.Permutation.Significant,
				r.CombinedTxn.Wilcoxon.HLEstimatePct,
				r.CombinedTxn.Wilcoxon.PValue)
		}
		b.WriteByte('\n')
	}

	if len(r.Statements) > 0 {
		fmt.Fprintf(&b, "## Per-Statement Strata (Holm-Bonferroni Adjusted)\n\n")
		writeStratumTable(&b, r.Statements, true)
		b.WriteByte('\n')
	}

	return b.String()
}

func writeStratumTable(b *strings.Builder, rows []*StratumResult, showHolm bool) {
	if showHolm {
		fmt.Fprintf(b, "| Stratum | Unit | Med A | Med B | Clean/Tot | Perm Δ (%%) | Perm 95%% CI | Perm p | Holm p | Sig | Wilc HL (%%) | Wilc p |\n")
		fmt.Fprintf(b, "| :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :---: | ---: | ---: |\n")
	} else {
		fmt.Fprintf(b, "| Stratum | Unit | Med A | Med B | Clean/Tot | Perm Δ (%%) | Perm 95%% CI | Perm p | Sig | Wilc HL (%%) | Wilc p |\n")
		fmt.Fprintf(b, "| :--- | :--- | ---: | ---: | ---: | ---: | ---: | ---: | :---: | ---: | ---: |\n")
	}
	for _, s := range rows {
		sig := "no"
		if showHolm {
			if s.HolmSignificant {
				sig = "YES"
			}
			fmt.Fprintf(b, "| `%s` | %s | %.2f | %.2f | %d/%d | %+.3f%% | [%+.3f%%, %+.3f%%] | %.4f | %.4f | %s | %+.3f%% | %.4f |\n",
				s.Name, s.Unit, s.MedianA, s.MedianB, s.CleanBlocks, s.TotalBlocks,
				s.Permutation.WeightedChangePct, s.Permutation.WeightedCI95LowPct, s.Permutation.WeightedCI95HighPct,
				s.Permutation.PValue, s.HolmAdjustedP, sig,
				s.Wilcoxon.HLEstimatePct, s.Wilcoxon.PValue)
		} else {
			if s.Permutation.Significant {
				sig = "YES"
			}
			fmt.Fprintf(b, "| `%s` | %s | %.2f | %.2f | %d/%d | %+.3f%% | [%+.3f%%, %+.3f%%] | %.4f | %s | %+.3f%% | %.4f |\n",
				s.Name, s.Unit, s.MedianA, s.MedianB, s.CleanBlocks, s.TotalBlocks,
				s.Permutation.WeightedChangePct, s.Permutation.WeightedCI95LowPct, s.Permutation.WeightedCI95HighPct,
				s.Permutation.PValue, sig,
				s.Wilcoxon.HLEstimatePct, s.Wilcoxon.PValue)
		}
	}
	for _, s := range rows {
		if s.DisplaySQL != "" {
			fmt.Fprintf(b, "- `%s`: `%s`\n", s.Name, s.DisplaySQL)
		}
	}
}

// FormatAACalibrationMarkdown renders an aggregate A/A calibration summary.
func FormatAACalibrationMarkdown(c *AACalibrationReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# A/A Calibration Summary\n\n")
	fmt.Fprintf(&b, "- **Runs**: %d (alpha = %.3f)\n", c.Runs, c.Alpha)
	fmt.Fprintf(&b, "- **Permutation FPR**: %d/%d (%.1f%%) — Go Criteria (<=10%%): `%v`\n",
		c.PermutationRejects, c.Runs, c.PermutationFPR*100, c.PassFPR)
	fmt.Fprintf(&b, "- **Wilcoxon FPR**: %d/%d (%.1f%%)\n",
		c.WilcoxonRejects, c.Runs, c.WilcoxonFPR*100)
	fmt.Fprintf(&b, "- **Median Relative Change**: `%+.4f%%` — Go Criteria (|bias|<0.2%%): `%v`\n",
		c.MedianChangePct, c.PassBias)
	fmt.Fprintf(&b, "- **Mean |Bias|**: `%.4f%%`\n", c.MeanAbsBiasPct)
	return b.String()
}
