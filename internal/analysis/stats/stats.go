/*
Copyright 2026 Kunal Dadlani.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package stats implements pure-Go statistical hypothesis tests for canary analysis.
//
// It compares a baseline sample (stable workload) with a canary sample using either the
// Mann-Whitney U test (rank-based, non-parametric, with Cliff's delta as the effect size) or
// Welch's t-test (unequal variances, with Cohen's d and the relative mean shift as effect sizes).
// Only the Go standard library is used.
package stats

import (
	"fmt"
	"math"
	"sort"
)

// Method selects the statistical hypothesis test.
type Method string

// Supported statistical methods.
const (
	// MethodMannWhitneyU is the rank-based Mann-Whitney U test (default).
	MethodMannWhitneyU Method = "mannWhitneyU"
	// MethodWelchT is Welch's unequal-variance t-test.
	MethodWelchT Method = "welchT"
)

// Direction describes which direction of change is a regression.
type Direction string

// Supported test directions.
const (
	// DirectionLowerIsBetter treats an increase in the canary (for example latency or error rate) as a regression.
	DirectionLowerIsBetter Direction = "lowerIsBetter"
	// DirectionHigherIsBetter treats a decrease in the canary (for example success rate or throughput) as a regression.
	DirectionHigherIsBetter Direction = "higherIsBetter"
	// DirectionTwoSided treats a statistically significant shift in either direction as a regression.
	DirectionTwoSided Direction = "twoSided"
)

// Verdict is the outcome of a statistical comparison.
type Verdict string

// Possible verdicts.
const (
	// VerdictPass means no statistically and practically significant regression was detected.
	VerdictPass Verdict = "Pass"
	// VerdictFail means a regression was detected.
	VerdictFail Verdict = "Fail"
	// VerdictInconclusive means there were too few finite samples to decide.
	VerdictInconclusive Verdict = "Inconclusive"
)

// Defaults applied to zero-valued Config fields.
const (
	DefaultAlpha      = 0.05
	DefaultMinSamples = 10
)

// maxReportedEffect bounds effect sizes that are mathematically infinite (for example Cohen's d
// when both samples are constant but differ) so results never contain Inf.
const maxReportedEffect = 1e9

// Config configures Evaluate.
type Config struct {
	// Method is mannWhitneyU (default when empty) or welchT.
	Method Method
	// Direction is lowerIsBetter (default when empty), higherIsBetter, or twoSided.
	Direction Direction
	// Alpha is the significance level in (0, 0.5]. Defaults to 0.05 when 0.
	Alpha float64
	// MinSamples is the minimum number of finite samples required in each group. Defaults to 10 when 0.
	MinSamples int
	// MinEffectSize is the minimum absolute effect size required to declare a regression (0 disables the guard).
	MinEffectSize float64
}

// Result is the outcome of Evaluate.
type Result struct {
	Verdict   Verdict
	Method    Method
	Direction Direction
	Alpha     float64
	// PValue is the p-value of the configured test in the configured direction, in [0, 1].
	PValue float64
	// EffectSize is Cliff's delta for mannWhitneyU or Cohen's d for welchT. Positive means the
	// canary tends to be higher than the baseline.
	EffectSize float64
	// RelativeMeanShift is (mean(canary) - mean(baseline)) / |mean(baseline)| for welchT, and 0 when
	// the baseline mean is 0 or the method is mannWhitneyU.
	RelativeMeanShift float64
	BaselineSamples   int
	CanarySamples     int
	BaselineMean      float64
	CanaryMean        float64
	// Reason is a human-readable explanation of the verdict.
	Reason string
}

// finiteCopy returns the finite values of in, dropping NaN and +/-Inf.
func finiteCopy(in []float64) []float64 {
	out := make([]float64, 0, len(in))
	for _, v := range in {
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			out = append(out, v)
		}
	}
	return out
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	// Scale by the max magnitude to avoid overflow when summing large values.
	scale := 0.0
	for _, x := range xs {
		scale = math.Max(scale, math.Abs(x))
	}
	if scale == 0 {
		return 0
	}
	sum := 0.0
	for _, x := range xs {
		sum += x / scale
	}
	return sum / float64(len(xs)) * scale
}

// sampleVariance returns the unbiased sample variance, computed on scaled values for stability.
func sampleVariance(xs []float64, m float64) float64 {
	n := len(xs)
	if n < 2 {
		return 0
	}
	scale := 0.0
	for _, x := range xs {
		scale = math.Max(scale, math.Abs(x-m))
	}
	if scale == 0 {
		return 0
	}
	ss := 0.0
	for _, x := range xs {
		d := (x - m) / scale
		ss += d * d
	}
	return ss / float64(n-1) * scale * scale
}

func clampUnit(p float64) float64 {
	if math.IsNaN(p) {
		return 1
	}
	return math.Min(1, math.Max(0, p))
}

func clampEffect(e float64) float64 {
	if math.IsNaN(e) {
		return 0
	}
	if math.IsInf(e, 1) {
		return maxReportedEffect
	}
	if math.IsInf(e, -1) {
		return -maxReportedEffect
	}
	return math.Max(-maxReportedEffect, math.Min(maxReportedEffect, e))
}

// normalSurvival returns P(Z > z) for a standard normal Z.
func normalSurvival(z float64) float64 {
	return 0.5 * math.Erfc(z/math.Sqrt2)
}

// MannWhitneyU computes the Mann-Whitney U statistic of the canary relative to the baseline,
// the two-sided and directional p-values, and Cliff's delta.
//
// U is the number of (canary, baseline) pairs in which the canary value is greater, counting ties
// as one half. Ties receive average ranks and the variance is tie-corrected. P-values use the
// normal approximation with continuity correction.
//
// pGreater is the one-sided p-value for the alternative "canary tends to be greater than baseline",
// and pLess is the one-sided p-value for "canary tends to be less than baseline".
func MannWhitneyU(baseline, canary []float64) (u, pTwoSided, pGreater, pLess, cliffsDelta float64) {
	n1 := len(baseline)
	n2 := len(canary)
	if n1 == 0 || n2 == 0 {
		return 0, 1, 1, 1, 0
	}

	type obs struct {
		v      float64
		canary bool
	}
	all := make([]obs, 0, n1+n2)
	for _, v := range baseline {
		all = append(all, obs{v: v})
	}
	for _, v := range canary {
		all = append(all, obs{v: v, canary: true})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].v < all[j].v })

	rankSumCanary := 0.0
	tieTerm := 0.0
	for i := 0; i < len(all); {
		j := i
		for j+1 < len(all) && all[j+1].v == all[i].v {
			j++
		}
		// Average rank of positions i..j (1-based ranks i+1..j+1).
		avgRank := float64(i+j+2) / 2
		t := float64(j - i + 1)
		tieTerm += t*t*t - t
		for k := i; k <= j; k++ {
			if all[k].canary {
				rankSumCanary += avgRank
			}
		}
		i = j + 1
	}

	fn1, fn2 := float64(n1), float64(n2)
	n := float64(n1 + n2)
	u = rankSumCanary - fn2*(fn2+1)/2
	pairs := fn1 * fn2
	cliffsDelta = clampEffect(2*u/pairs - 1)

	mu := pairs / 2
	variance := pairs / 12 * ((n + 1) - tieTerm/(n*(n-1)))
	if variance <= 0 || math.IsNaN(variance) {
		// Every observation is tied: no evidence of a difference.
		return u, 1, 1, 1, 0
	}
	sigma := math.Sqrt(variance)

	diff := u - mu
	// Continuity correction shrinks |U - mu| by 0.5, never past 0.
	corrected := math.Max(0, math.Abs(diff)-0.5)
	pTwoSided = clampUnit(2 * normalSurvival(corrected/sigma))

	// Each one-sided tail applies the continuity correction toward the null.
	pGreater = normalSurvival((diff - 0.5) / sigma)
	pLess = 1 - normalSurvival((diff+0.5)/sigma)
	return u, pTwoSided, clampUnit(pGreater), clampUnit(pLess), cliffsDelta
}

// WelchT computes Welch's t-statistic (canary minus baseline), the Welch-Satterthwaite degrees of
// freedom, two-sided and directional p-values, Cohen's d, and the relative mean shift.
func WelchT(baseline, canary []float64) (t, df, pTwoSided, pGreater, pLess, cohensD, relShift float64) {
	n1, n2 := len(baseline), len(canary)
	if n1 < 2 || n2 < 2 {
		return 0, 0, 1, 1, 1, 0, 0
	}
	m1, m2 := mean(baseline), mean(canary)
	v1, v2 := sampleVariance(baseline, m1), sampleVariance(canary, m2)
	diff := m2 - m1

	if m1 != 0 {
		relShift = clampEffect(diff / math.Abs(m1))
	} else if diff != 0 {
		relShift = math.Copysign(maxReportedEffect, diff)
	}

	// Cohen's d with the pooled standard deviation.
	pooled := math.Sqrt((float64(n1-1)*v1 + float64(n2-1)*v2) / float64(n1+n2-2))
	switch {
	case pooled > 0:
		cohensD = clampEffect(diff / pooled)
	case diff != 0:
		cohensD = math.Copysign(maxReportedEffect, diff)
	}

	a, b := v1/float64(n1), v2/float64(n2)
	se2 := a + b
	if se2 <= 0 || math.IsNaN(se2) {
		// Both samples are constant.
		switch {
		case diff == 0:
			return 0, float64(n1 + n2 - 2), 1, 1, 1, 0, relShift
		case diff > 0:
			return maxReportedEffect, float64(n1 + n2 - 2), 0, 0, 1, cohensD, relShift
		default:
			return -maxReportedEffect, float64(n1 + n2 - 2), 0, 1, 0, cohensD, relShift
		}
	}

	t = diff / math.Sqrt(se2)
	df = se2 * se2 / (a*a/float64(n1-1) + b*b/float64(n2-1))
	if math.IsInf(t, 0) || math.IsNaN(t) {
		if diff > 0 {
			return maxReportedEffect, df, 0, 0, 1, cohensD, relShift
		}
		return -maxReportedEffect, df, 0, 1, 0, cohensD, relShift
	}

	pTwoSided = studentTTwoSided(t, df)
	upper := pTwoSided / 2 // P(T >= |t|)
	if t > 0 {
		pGreater, pLess = upper, 1-upper
	} else if t < 0 {
		pGreater, pLess = 1-upper, upper
	} else {
		pGreater, pLess = 0.5, 0.5
	}
	return t, df, clampUnit(pTwoSided), clampUnit(pGreater), clampUnit(pLess), cohensD, relShift
}

// studentTTwoSided returns P(|T| >= |t|) for Student's t distribution with df degrees of freedom,
// computed as the regularized incomplete beta I_x(df/2, 1/2) with x = df/(df+t^2).
func studentTTwoSided(t, df float64) float64 {
	if df <= 0 || math.IsNaN(df) || math.IsNaN(t) {
		return 1
	}
	if math.IsInf(t, 0) {
		return 0
	}
	x := df / (df + t*t)
	return clampUnit(regularizedIncompleteBeta(df/2, 0.5, x))
}

// regularizedIncompleteBeta computes I_x(a, b) using Lentz's continued fraction.
func regularizedIncompleteBeta(a, b, x float64) float64 {
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	lga, _ := math.Lgamma(a)
	lgb, _ := math.Lgamma(b)
	lgab, _ := math.Lgamma(a + b)
	front := math.Exp(lgab - lga - lgb + a*math.Log(x) + b*math.Log1p(-x))
	if x < (a+1)/(a+b+2) {
		return front * betaContinuedFraction(a, b, x) / a
	}
	return 1 - front*betaContinuedFraction(b, a, 1-x)/b
}

// betaContinuedFraction evaluates the continued fraction for the incomplete beta function
// with the modified Lentz algorithm.
func betaContinuedFraction(a, b, x float64) float64 {
	const (
		maxIter = 300
		eps     = 3e-16
		fpmin   = 1e-300
	)
	qab := a + b
	qap := a + 1
	qam := a - 1
	c := 1.0
	d := 1 - qab*x/qap
	if math.Abs(d) < fpmin {
		d = fpmin
	}
	d = 1 / d
	h := d
	for m := 1; m <= maxIter; m++ {
		fm := float64(m)
		m2 := 2 * fm
		aa := fm * (b - fm) * x / ((qam + m2) * (a + m2))
		d = 1 + aa*d
		if math.Abs(d) < fpmin {
			d = fpmin
		}
		c = 1 + aa/c
		if math.Abs(c) < fpmin {
			c = fpmin
		}
		d = 1 / d
		h *= d * c

		aa = -(a + fm) * (qab + fm) * x / ((a + m2) * (qap + m2))
		d = 1 + aa*d
		if math.Abs(d) < fpmin {
			d = fpmin
		}
		c = 1 + aa/c
		if math.Abs(c) < fpmin {
			c = fpmin
		}
		d = 1 / d
		del := d * c
		h *= del
		if math.Abs(del-1) < eps {
			break
		}
	}
	return h
}

// Evaluate compares baseline and canary samples and returns a verdict.
//
// NaN and Inf values are dropped first. If either group then has fewer than MinSamples values,
// the verdict is Inconclusive. A regression (Fail) is declared only when p < Alpha, the absolute
// effect size is at least MinEffectSize (when MinEffectSize > 0), and the shift is in the degraded
// direction (either direction for twoSided). Otherwise the verdict is Pass.
func Evaluate(baseline, canary []float64, cfg Config) (Result, error) {
	method := cfg.Method
	if method == "" {
		method = MethodMannWhitneyU
	}
	direction := cfg.Direction
	if direction == "" {
		direction = DirectionLowerIsBetter
	}
	alpha := cfg.Alpha
	if alpha == 0 {
		alpha = DefaultAlpha
	}
	minSamples := cfg.MinSamples
	if minSamples == 0 {
		minSamples = DefaultMinSamples
	}
	switch method {
	case MethodMannWhitneyU, MethodWelchT:
	default:
		return Result{}, fmt.Errorf("unsupported statistical method %q", cfg.Method)
	}
	switch direction {
	case DirectionLowerIsBetter, DirectionHigherIsBetter, DirectionTwoSided:
	default:
		return Result{}, fmt.Errorf("unsupported statistical direction %q", cfg.Direction)
	}
	if math.IsNaN(alpha) || alpha <= 0 || alpha > 0.5 {
		return Result{}, fmt.Errorf("alpha must be in (0, 0.5], got %g", cfg.Alpha)
	}
	if minSamples < 2 {
		return Result{}, fmt.Errorf("minSamples must be at least 2, got %d", cfg.MinSamples)
	}
	if math.IsNaN(cfg.MinEffectSize) || math.IsInf(cfg.MinEffectSize, 0) || cfg.MinEffectSize < 0 {
		return Result{}, fmt.Errorf("minEffectSize must be a finite number >= 0, got %g", cfg.MinEffectSize)
	}

	b := finiteCopy(baseline)
	c := finiteCopy(canary)
	res := Result{
		Method:          method,
		Direction:       direction,
		Alpha:           alpha,
		PValue:          1,
		BaselineSamples: len(b),
		CanarySamples:   len(c),
		BaselineMean:    mean(b),
		CanaryMean:      mean(c),
	}
	if len(b) < minSamples || len(c) < minSamples {
		res.Verdict = VerdictInconclusive
		res.Reason = fmt.Sprintf("insufficient samples for %s: baseline=%d canary=%d, need at least %d each",
			method, len(b), len(c), minSamples)
		return res, nil
	}

	var pGreater, pLess, pTwo float64
	if method == MethodMannWhitneyU {
		_, pTwo, pGreater, pLess, res.EffectSize = MannWhitneyU(b, c)
	} else {
		_, _, pTwo, pGreater, pLess, res.EffectSize, res.RelativeMeanShift = WelchT(b, c)
	}

	var degraded bool
	switch direction {
	case DirectionLowerIsBetter:
		res.PValue = pGreater
		degraded = res.EffectSize > 0
	case DirectionHigherIsBetter:
		res.PValue = pLess
		degraded = res.EffectSize < 0
	default:
		res.PValue = pTwo
		degraded = res.EffectSize != 0
	}
	res.PValue = clampUnit(res.PValue)

	significant := res.PValue < alpha
	effectOK := cfg.MinEffectSize <= 0 || math.Abs(res.EffectSize) >= cfg.MinEffectSize
	summary := fmt.Sprintf("%s %s: p=%.4g, effect=%.4g, n=%d/%d, alpha=%g",
		method, direction, res.PValue, res.EffectSize, len(b), len(c), alpha)
	switch {
	case significant && degraded && effectOK:
		res.Verdict = VerdictFail
		res.Reason = "regression detected: " + summary
	case significant && degraded && !effectOK:
		res.Verdict = VerdictPass
		res.Reason = fmt.Sprintf("significant but below minEffectSize %g: %s", cfg.MinEffectSize, summary)
	default:
		res.Verdict = VerdictPass
		res.Reason = "no significant regression: " + summary
	}
	return res, nil
}
