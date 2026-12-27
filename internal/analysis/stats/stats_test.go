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

package stats

import (
	"math"
	"testing"
)

func repeat(v float64, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}

func closeTo(t *testing.T, name string, got, want, tol float64) {
	t.Helper()
	if math.IsNaN(got) || math.Abs(got-want) > tol {
		t.Errorf("%s = %.17g, want %.17g (tol %g)", name, got, want, tol)
	}
}

var (
	latBase    = []float64{100, 102, 98, 101, 99, 103, 97, 100, 101, 99, 102, 98}
	latCanary  = []float64{120, 122, 118, 121, 119, 123, 117, 120, 121, 119, 122, 118}
	latOverlap = []float64{11, 13, 12, 14, 10, 15, 11, 13, 12, 14, 16, 9}
	latBaseOv  = []float64{10, 12, 11, 13, 9, 14, 10, 12, 11, 13, 15, 8}
	tieBase    = []float64{1, 2, 2, 3, 3, 3, 4, 4, 5, 5, 6, 2}
	tieCanary  = []float64{2, 3, 3, 4, 4, 4, 5, 5, 6, 6, 7, 3}
)

// Reference values from SciPy 1.18.1: mannwhitneyu(..., method="asymptotic", use_continuity=True)
// and ttest_ind(..., equal_var=False).
func TestMannWhitneyUAgainstSciPy(t *testing.T) {
	cases := []struct {
		name                  string
		base, canary          []float64
		u, two, greater, less float64
		delta                 float64
	}{
		{"separated", latBase, latCanary, 144, 3.517874789070032e-05, 1.758937394535016e-05, 0.9999863515305345, 1},
		{"overlap", latBaseOv, latOverlap, 91, 0.2812530505841613, 0.14062652529208064, 0.8719699087637878, 2*91.0/144 - 1},
		{"ties", tieBase, tieCanary, 98, 0.1340818340927467, 0.06704091704637336, 0.9402589149258731, 2*98.0/144 - 1},
		{"canary lower", latCanary, latBase, 0, 3.517874789070032e-05, 0.9999863515305345, 1.758937394535016e-05, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, two, greater, less, delta := MannWhitneyU(tc.base, tc.canary)
			closeTo(t, "U", u, tc.u, 1e-12)
			closeTo(t, "two-sided p", two, tc.two, 1e-9)
			closeTo(t, "greater p", greater, tc.greater, 1e-9)
			closeTo(t, "less p", less, tc.less, 1e-9)
			closeTo(t, "Cliff's delta", delta, tc.delta, 1e-12)
		})
	}
}

func TestWelchTAgainstSciPy(t *testing.T) {
	cases := []struct {
		name                 string
		base, canary         []float64
		tv, df, two, greater float64
	}{
		{"separated", latBase, latCanary, 26.357861106418767, 22, 3.8876405310775654e-18, 1.9438202655387827e-18},
		{"overlap", latBaseOv, latOverlap, 1.1850127928207932, 22, 0.24865586672262394, 0.12432793336131197},
		{"ties", tieBase, tieCanary, 1.6357492704188112, 22, 0.1161200360532928, 0.0580600180266464},
		{"canary lower", latCanary, latBase, -26.357861106418767, 22, 3.8876405310775654e-18, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tv, df, two, greater, _, _, _ := WelchT(tc.base, tc.canary)
			closeTo(t, "t", tv, tc.tv, 1e-9)
			closeTo(t, "df", df, tc.df, 1e-9)
			closeTo(t, "two-sided p", two, tc.two, 1e-9)
			closeTo(t, "greater p", greater, tc.greater, 1e-9)
		})
	}
}

func TestStudentTTwoSidedReference(t *testing.T) {
	// scipy.stats.t.sf(|t|, df) * 2
	cases := []struct{ df, tv, want float64 }{
		{1, 1, 0.5000000000000001},
		{5, 2, 0.10193947882985835},
		{10, 2.228, 0.05001177181711132},
		{30, 1.5, 0.144065929128646},
		{2.7, 3.1, 0.061281770530354274},
		{100, 0.3, 0.7647998803003035},
		{4, 12, 0.000276428548502973},
		{10, 0, 1},
	}
	for _, tc := range cases {
		got := studentTTwoSided(tc.tv, tc.df)
		tol := math.Max(1e-12, math.Abs(tc.want)*1e-9)
		closeTo(t, "t p", got, tc.want, tol)
		if math.Abs(got-tc.want) > 1e-6 {
			t.Errorf("df=%g t=%g: error exceeds 1e-6", tc.df, tc.tv)
		}
	}
}

func TestEvaluateDecisions(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	tests := []struct {
		name         string
		base, canary []float64
		cfg          Config
		want         Verdict
	}{
		{"identical mann-whitney", latBase, latBase, Config{}, VerdictPass},
		{"identical welch", latBase, latBase, Config{Method: MethodWelchT}, VerdictPass},
		{"latency regression mann-whitney", latBase, latCanary, Config{}, VerdictFail},
		{"latency regression welch", latBase, latCanary, Config{Method: MethodWelchT}, VerdictFail},
		{"improvement ignored by lowerIsBetter mann-whitney", latCanary, latBase, Config{}, VerdictPass},
		{"improvement ignored by lowerIsBetter welch", latCanary, latBase, Config{Method: MethodWelchT}, VerdictPass},
		{"improvement fails higherIsBetter", latCanary, latBase, Config{Direction: DirectionHigherIsBetter}, VerdictFail},
		{"improvement fails twoSided welch", latCanary, latBase, Config{Method: MethodWelchT, Direction: DirectionTwoSided}, VerdictFail},
		{"regression fails twoSided", latBase, latCanary, Config{Direction: DirectionTwoSided}, VerdictFail},
		{"overlapping noise passes", latBaseOv, latOverlap, Config{}, VerdictPass},
		{"ties regression not significant", tieBase, tieCanary, Config{}, VerdictPass},
		{"sparse baseline inconclusive", latBase[:5], latCanary, Config{}, VerdictInconclusive},
		{"sparse canary inconclusive welch", latBase, latCanary[:9], Config{Method: MethodWelchT}, VerdictInconclusive},
		{"non-finite values filtered to sparse", append(append([]float64{}, latBase[:8]...), nan, inf, -inf), latCanary, Config{}, VerdictInconclusive},
		{"all equal constants mann-whitney", repeat(5, 12), repeat(5, 12), Config{}, VerdictPass},
		{"identical constants welch", repeat(5, 12), repeat(5, 12), Config{Method: MethodWelchT}, VerdictPass},
		{"different constants welch regression", repeat(5, 12), repeat(6, 12), Config{Method: MethodWelchT}, VerdictFail},
		{"different constants welch improvement", repeat(6, 12), repeat(5, 12), Config{Method: MethodWelchT}, VerdictPass},
		{"different constants mann-whitney regression", repeat(5, 12), repeat(6, 12), Config{}, VerdictFail},
		{"custom minSamples allows small groups", latBase[:4], latCanary[:4], Config{MinSamples: 4}, VerdictFail},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Evaluate(tc.base, tc.canary, tc.cfg)
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if res.Verdict != tc.want {
				t.Fatalf("verdict = %s, want %s (%s)", res.Verdict, tc.want, res.Reason)
			}
			if math.IsNaN(res.PValue) || res.PValue < 0 || res.PValue > 1 || math.IsNaN(res.EffectSize) || math.IsInf(res.EffectSize, 0) {
				t.Fatalf("invalid result: %+v", res)
			}
		})
	}
}

func TestZeroVariancePValues(t *testing.T) {
	_, _, two, _, _, d, _ := WelchT(repeat(5, 10), repeat(5, 10))
	if two != 1 || d != 0 {
		t.Fatalf("identical constants: p=%v d=%v, want 1 and 0", two, d)
	}
	_, _, two, greater, _, d, _ := WelchT(repeat(5, 10), repeat(6, 10))
	if two != 0 || greater != 0 || d != maxReportedEffect {
		t.Fatalf("different constants: p=%v greater=%v d=%v", two, greater, d)
	}
	_, two, _, _, delta := MannWhitneyU(repeat(5, 10), repeat(5, 10))
	if two != 1 || delta != 0 {
		t.Fatalf("all tied mann-whitney: p=%v delta=%v, want 1 and 0", two, delta)
	}
}

func TestEffectSizeGuard(t *testing.T) {
	// Large samples with a tiny but consistent shift: statistically significant, practically irrelevant.
	base := make([]float64, 0, 200)
	canary := make([]float64, 0, 200)
	for i := 0; i < 200; i++ {
		base = append(base, 100+float64(i%5))
		canary = append(canary, 100.3+float64(i%5))
	}
	for _, m := range []Method{MethodMannWhitneyU, MethodWelchT} {
		unguarded, err := Evaluate(base, canary, Config{Method: m})
		if err != nil {
			t.Fatal(err)
		}
		if unguarded.Verdict != VerdictFail {
			t.Fatalf("%s: expected tiny shift to be significant without guard, got %s (%s)", m, unguarded.Verdict, unguarded.Reason)
		}
		guarded, err := Evaluate(base, canary, Config{Method: m, MinEffectSize: math.Abs(unguarded.EffectSize) + 0.01})
		if err != nil {
			t.Fatal(err)
		}
		if guarded.Verdict != VerdictPass {
			t.Fatalf("%s: effect-size guard should pass tiny shift, got %s (%s)", m, guarded.Verdict, guarded.Reason)
		}
		big, err := Evaluate(latBase, latCanary, Config{Method: m, MinEffectSize: 0.5})
		if err != nil {
			t.Fatal(err)
		}
		if big.Verdict != VerdictFail {
			t.Fatalf("%s: large regression should still fail with guard, got %s (%s)", m, big.Verdict, big.Reason)
		}
	}
}

func TestEvaluateRejectsInvalidConfig(t *testing.T) {
	for _, cfg := range []Config{
		{Method: "bogus"},
		{Direction: "sideways"},
		{Alpha: 0.9},
		{Alpha: -0.1},
		{Alpha: math.NaN()},
		{MinSamples: 1},
		{MinSamples: -3},
		{MinEffectSize: -1},
	} {
		if _, err := Evaluate(latBase, latCanary, cfg); err == nil {
			t.Errorf("config %+v: expected error", cfg)
		}
	}
}

func FuzzStatisticalTests(f *testing.F) {
	f.Add(1.0, 2.0, 3.0, 4.0, uint8(0), uint8(0))
	f.Add(math.NaN(), math.Inf(1), 0.0, math.Copysign(0, -1), uint8(1), uint8(2))
	f.Add(1e308, -1e308, 5.0, 5.0, uint8(1), uint8(1))

	f.Fuzz(func(t *testing.T, a, b, c, d float64, methodSel, dirSel uint8) {
		base := []float64{a, b, a, b, a, b, (a + b) / 2, a, b, a, math.NaN(), math.Inf(-1)}
		canary := []float64{c, d, c, d, c, d, (c + d) / 2, c, d, d, math.Inf(1)}
		methods := []Method{MethodMannWhitneyU, MethodWelchT, ""}
		dirs := []Direction{DirectionLowerIsBetter, DirectionHigherIsBetter, DirectionTwoSided, ""}
		res, err := Evaluate(base, canary, Config{
			Method:     methods[int(methodSel)%len(methods)],
			Direction:  dirs[int(dirSel)%len(dirs)],
			MinSamples: 3,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for name, v := range map[string]float64{"p": res.PValue, "effect": res.EffectSize, "rel": res.RelativeMeanShift, "bmean": res.BaselineMean, "cmean": res.CanaryMean} {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Fatalf("%s is non-finite (%v) for result %+v", name, v, res)
			}
		}
		if res.PValue < 0 || res.PValue > 1 {
			t.Fatalf("p-value %v out of [0, 1]", res.PValue)
		}
		if res.Method == MethodMannWhitneyU && math.Abs(res.EffectSize) > 1 {
			t.Fatalf("Cliff's delta %v out of [-1, 1]", res.EffectSize)
		}
		switch res.Verdict {
		case VerdictPass, VerdictFail, VerdictInconclusive:
		default:
			t.Fatalf("unknown verdict %q", res.Verdict)
		}

		_, p2, pg, pl, delta := MannWhitneyU(finiteCopy(base), finiteCopy(canary))
		_, _, w2, wg, wl, cd, rs := WelchT(finiteCopy(base), finiteCopy(canary))
		for _, p := range []float64{p2, pg, pl, w2, wg, wl} {
			if math.IsNaN(p) || p < 0 || p > 1 {
				t.Fatalf("raw p-value %v invalid", p)
			}
		}
		for _, e := range []float64{delta, cd, rs} {
			if math.IsNaN(e) || math.IsInf(e, 0) {
				t.Fatalf("raw effect %v non-finite", e)
			}
		}
	})
}
