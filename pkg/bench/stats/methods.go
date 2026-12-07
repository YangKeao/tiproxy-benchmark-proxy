// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package stats

import (
	"math"
	"math/rand/v2"
	"sort"
)

// Quantile computes the linear-interpolated quantile q in [0, 1] of a sorted slice.
func Quantile(sorted []float64, q float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 || q <= 0 {
		return sorted[0]
	}
	if q >= 1 {
		return sorted[n-1]
	}
	pos := q * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

// TrimmedMean computes the asymmetric trimmed mean over [lowFrac, highFrac] of a sorted slice.
func TrimmedMean(sorted []float64, lowFrac, highFrac float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	lo := int(math.Floor(lowFrac * float64(n)))
	hi := int(math.Ceil(highFrac * float64(n)))
	if lo < 0 {
		lo = 0
	}
	if hi > n {
		hi = n
	}
	if hi <= lo {
		hi = lo + 1
		if hi > n {
			lo = n - 1
			hi = n
		}
	}
	var sum float64
	for _, v := range sorted[lo:hi] {
		sum += v
	}
	return sum / float64(hi-lo)
}

// Median returns the median of vals (does not mutate input).
func Median(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	return Quantile(cp, 0.5)
}

// PctChangeFromLog converts a natural-log ratio ln(B/A) to percentage change.
func PctChangeFromLog(logDiff float64) float64 {
	return (math.Exp(logDiff) - 1.0) * 100.0
}

// WilcoxonSignedRank computes the two-sided Wilcoxon signed-rank p-value.
func WilcoxonSignedRank(diffs []float64) float64 {
	var nz []float64
	for _, d := range diffs {
		if d != 0 && !math.IsNaN(d) && !math.IsInf(d, 0) {
			nz = append(nz, d)
		}
	}
	n := len(nz)
	if n == 0 {
		return 1.0
	}

	type item struct {
		abs  float64
		sign int
	}
	items := make([]item, n)
	for i, d := range nz {
		s := 1
		a := d
		if d < 0 {
			s = -1
			a = -d
		}
		items[i] = item{abs: a, sign: s}
	}
	sort.Slice(items, func(i, j int) bool {
		return items[i].abs < items[j].abs
	})

	ranks := make([]float64, n)
	var tieCorrection float64
	var wPlus float64
	hasTies := false
	for i := 0; i < n; {
		j := i + 1
		for j < n && items[j].abs == items[i].abs {
			j++
		}
		cnt := j - i
		if cnt > 1 {
			hasTies = true
			c := float64(cnt)
			tieCorrection += c*c*c - c
		}
		avgRank := float64(i+1+j) / 2.0
		for k := i; k < j; k++ {
			ranks[k] = avgRank
			if items[k].sign > 0 {
				wPlus += avgRank
			}
		}
		i = j
	}

	totalRank := float64(n*(n+1)) / 2.0
	if n <= 40 && !hasTies {
		// Exact subset-sum DP for W in {0 .. n(n+1)/2}.
		maxS := n * (n + 1) / 2
		target := int(math.Floor(math.Min(wPlus, totalRank-wPlus) + 1e-9))
		if target > maxS {
			target = maxS
		}
		dp := make([]float64, target+1)
		dp[0] = 1
		for k := 1; k <= n; k++ {
			for s := target; s >= k; s-- {
				dp[s] += dp[s-k]
			}
		}
		var extreme float64
		for s := 0; s <= target; s++ {
			extreme += dp[s]
		}
		p := (2.0 * extreme) / math.Exp2(float64(n))
		if p > 1.0 {
			p = 1.0
		}
		return p
	}

	mu := totalRank / 2.0
	variance := (float64(n)*float64(n+1)*float64(2*n+1))/24.0 - tieCorrection/48.0
	if variance <= 0 {
		return 1.0
	}
	sd := math.Sqrt(variance)
	diff := math.Abs(wPlus - mu)
	if diff >= 0.5 {
		diff -= 0.5
	} else {
		diff = 0
	}
	z := diff / sd
	p := math.Erfc(z / math.Sqrt2)
	if p > 1.0 {
		p = 1.0
	}
	return p
}

// HodgesLehmannAndCI computes the Hodges-Lehmann pseudomedian and symmetric Wilcoxon CI.
func HodgesLehmannAndCI(diffs []float64, alpha float64) (est, ciLow, ciHigh float64) {
	n := len(diffs)
	if n == 0 {
		return 0, 0, 0
	}
	walsh := make([]float64, 0, n*(n+1)/2)
	for i := 0; i < n; i++ {
		for j := i; j < n; j++ {
			walsh = append(walsh, 0.5*(diffs[i]+diffs[j]))
		}
	}
	sort.Float64s(walsh)
	est = Quantile(walsh, 0.5)
	if n < 2 {
		return est, est, est
	}
	// Normal approximation for Wilcoxon quantile (z for alpha/2).
	z := inverseNormalCDF(1.0 - alpha/2.0)
	m := float64(n*(n+1)) / 2.0
	sd := math.Sqrt(float64(n) * float64(n+1) * float64(2*n+1) / 24.0)
	k := int(math.Floor(m/2.0 - 0.5 - z*sd))
	if k < 0 {
		k = 0
	}
	hi := len(walsh) - 1 - k
	if hi < k {
		hi = k
	}
	if hi >= len(walsh) {
		hi = len(walsh) - 1
	}
	return est, walsh[k], walsh[hi]
}

// SymmetricPermutationTest runs the exact or Monte Carlo symmetric-weight sign-flip permutation test.
func SymmetricPermutationTest(pairs []PairObservation, useHuber bool, permutations int, seed uint64) (pVal, est, ciLow, ciHigh, ess float64) {
	var clean []PairObservation
	for _, p := range pairs {
		if p.Clean && p.Weight > 0 && !math.IsNaN(p.LogDiff) && !math.IsInf(p.LogDiff, 0) {
			clean = append(clean, p)
		}
	}
	m := len(clean)
	if m == 0 {
		return 1.0, 0, 0, 0, 0
	}

	// Sign-flip invariant Huber scale c = 2.5 * median(|D_k|).
	huberC := math.Inf(1)
	if useHuber && m >= 5 {
		absD := make([]float64, m)
		for i, p := range clean {
			absD[i] = math.Abs(p.LogDiff)
		}
		medAbs := Median(absD)
		if medAbs > 0 {
			huberC = 2.5 * medAbs
		}
	}

	psi := make([]float64, m)
	weights := make([]float64, m)
	var sumW, sumW2, obsNum float64
	for i, p := range clean {
		d := p.LogDiff
		if d > huberC {
			d = huberC
		} else if d < -huberC {
			d = -huberC
		}
		psi[i] = d
		weights[i] = p.Weight
		sumW += p.Weight
		sumW2 += p.Weight * p.Weight
		obsNum += p.Weight * d
	}
	if sumW <= 0 {
		return 1.0, 0, 0, 0, 0
	}
	est = obsNum / sumW
	if sumW2 > 0 {
		ess = (sumW * sumW) / sumW2
	}

	absObs := math.Abs(obsNum)
	// Centered residuals for sign-flip CI width estimation.
	centered := make([]float64, m)
	for i := range clean {
		centered[i] = weights[i] * (psi[i] - est)
	}

	if m <= 16 {
		total := 1 << m
		geq := 0
		nullNullMeans := make([]float64, total)
		for mask := 0; mask < total; mask++ {
			var s, cs float64
			for b := 0; b < m; b++ {
				if (mask>>b)&1 == 1 {
					s += weights[b] * psi[b]
					cs += centered[b]
				} else {
					s -= weights[b] * psi[b]
					cs -= centered[b]
				}
			}
			if math.Abs(s) >= absObs-1e-12 {
				geq++
			}
			nullNullMeans[mask] = math.Abs(cs) / sumW
		}
		pVal = float64(geq) / float64(total)
		sort.Float64s(nullNullMeans)
		hw := Quantile(nullNullMeans, 0.95)
		ciLow = est - hw
		ciHigh = est + hw
		return pVal, est, ciLow, ciHigh, ess
	}

	rng := rand.New(rand.NewPCG(seed, seed^0x517cc1b727220a95))
	geq := 0
	nullHalfWidths := make([]float64, permutations)
	for iter := 0; iter < permutations; iter++ {
		var s, cs float64
		for i := 0; i < m; i++ {
			if rng.IntN(2) == 1 {
				s += weights[i] * psi[i]
				cs += centered[i]
			} else {
				s -= weights[i] * psi[i]
				cs -= centered[i]
			}
		}
		if math.Abs(s) >= absObs-1e-12 {
			geq++
		}
		nullHalfWidths[iter] = math.Abs(cs) / sumW
	}
	// Phipson-Smyth (2010) exact validity correction.
	pVal = float64(1+geq) / float64(1+permutations)
	sort.Float64s(nullHalfWidths)
	hw := Quantile(nullHalfWidths, 0.95)
	ciLow = est - hw
	ciHigh = est + hw
	return pVal, est, ciLow, ciHigh, ess
}

// HolmBonferroni adjusts p-values for multiple comparisons using the step-down Holm procedure.
func HolmBonferroni(pVals []float64) []float64 {
	n := len(pVals)
	if n == 0 {
		return nil
	}
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		return pVals[idx[a]] < pVals[idx[b]]
	})
	adj := make([]float64, n)
	runningMax := 0.0
	for rank, origIdx := range idx {
		val := pVals[origIdx] * float64(n-rank)
		if val > 1.0 {
			val = 1.0
		}
		if val > runningMax {
			runningMax = val
		}
		adj[origIdx] = runningMax
	}
	return adj
}

// Acklam's rational approximation for standard normal inverse CDF.
func inverseNormalCDF(p float64) float64 {
	if p <= 0 {
		return math.Inf(-1)
	}
	if p >= 1 {
		return math.Inf(1)
	}
	const (
		a1 = -3.969683028665376e+01
		a2 = 2.209460984245205e+02
		a3 = -2.759285104469687e+02
		a4 = 1.383577518672690e+02
		a5 = -3.066479806614716e+01
		a6 = 2.506628277459239e+00

		b1 = -5.447609879822406e+01
		b2 = 1.615858368580409e+02
		b3 = -1.556989798598866e+02
		b4 = 6.680131188771972e+01
		b5 = -1.328068155288572e+01

		c1 = -7.784894002430293e-03
		c2 = -3.223964580411365e-01
		c3 = -2.400758277161838e+00
		c4 = -2.549732539343734e+00
		c5 = 4.374664141464968e+00
		c6 = 2.938163982698783e+00

		d1 = 7.784695709041462e-03
		d2 = 3.224671290700398e-01
		d3 = 2.445134137142996e+00
		d4 = 3.754408661907416e+00

		pLow  = 0.02425
		pHigh = 1 - pLow
	)
	var q, r float64
	if p < pLow {
		q = math.Sqrt(-2 * math.Log(p))
		return (((((c1*q+c2)*q+c3)*q+c4)*q+c5)*q + c6) / ((((d1*q+d2)*q+d3)*q+d4)*q + 1)
	}
	if p <= pHigh {
		q = p - 0.5
		r = q * q
		return (((((a1*r+a2)*r+a3)*r+a4)*r+a5)*r + a6) * q / (((((b1*r+b2)*r+b3)*r+b4)*r+b5)*r + 1)
	}
	q = math.Sqrt(-2 * math.Log(1-p))
	return -(((((c1*q+c2)*q+c3)*q+c4)*q+c5)*q + c6) / ((((d1*q+d2)*q+d3)*q+d4)*q + 1)
}
