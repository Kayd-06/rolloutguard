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

package analysis

import (
	"strings"
	"testing"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func i32(v int32) *int32 { return &v }

func TestComputeScore(t *testing.T) {
	cfg := &rolloutv1alpha1.ScoringSpec{PassScore: i32(80), MarginalScore: i32(60)}
	cases := []struct {
		name     string
		cfg      *rolloutv1alpha1.ScoringSpec
		metrics  []MetricScore
		score    float64
		verdict  rolloutv1alpha1.ScoreVerdict
		critical bool
		allInc   bool
	}{
		{
			name: "all pass",
			cfg:  cfg,
			metrics: []MetricScore{
				{Name: "a", Weight: 3, Outcome: MetricOutcomePass},
				{Name: "b", Weight: 1, Outcome: MetricOutcomePass},
			},
			score: 100, verdict: rolloutv1alpha1.ScoreVerdictPass,
		},
		{
			name: "low-weight failure still passes",
			cfg:  cfg,
			metrics: []MetricScore{
				{Name: "latency", Weight: 5, Outcome: MetricOutcomePass},
				{Name: "errors", Weight: 4, Outcome: MetricOutcomePass},
				{Name: "cpu", Weight: 1, Outcome: MetricOutcomeFail},
			},
			score: 90, verdict: rolloutv1alpha1.ScoreVerdictPass,
		},
		{
			name: "marginal band",
			cfg:  cfg,
			metrics: []MetricScore{
				{Name: "a", Weight: 7, Outcome: MetricOutcomePass},
				{Name: "b", Weight: 3, Outcome: MetricOutcomeFail},
			},
			score: 70, verdict: rolloutv1alpha1.ScoreVerdictMarginal,
		},
		{
			name: "below marginal fails",
			cfg:  cfg,
			metrics: []MetricScore{
				{Name: "a", Weight: 1, Outcome: MetricOutcomePass},
				{Name: "b", Weight: 1, Outcome: MetricOutcomeFail},
			},
			score: 50, verdict: rolloutv1alpha1.ScoreVerdictFail,
		},
		{
			name: "critical failure overrides high score",
			cfg:  cfg,
			metrics: []MetricScore{
				{Name: "a", Weight: 50, Outcome: MetricOutcomePass},
				{Name: "b", Weight: 49, Outcome: MetricOutcomePass},
				{Name: "smoke", Weight: 1, Critical: true, Outcome: MetricOutcomeFail},
			},
			score: 99, verdict: rolloutv1alpha1.ScoreVerdictFail, critical: true,
		},
		{
			name: "critical inconclusive does not force fail",
			cfg:  cfg,
			metrics: []MetricScore{
				{Name: "a", Weight: 1, Outcome: MetricOutcomePass},
				{Name: "smoke", Weight: 1, Critical: true, Outcome: MetricOutcomeInconclusive},
			},
			score: 100, verdict: rolloutv1alpha1.ScoreVerdictPass,
		},
		{
			name: "inconclusive excluded from denominator by default",
			cfg:  cfg,
			metrics: []MetricScore{
				{Name: "a", Weight: 4, Outcome: MetricOutcomePass},
				{Name: "b", Weight: 1, Outcome: MetricOutcomeFail},
				{Name: "c", Weight: 5, Outcome: MetricOutcomeInconclusive},
			},
			score: 80, verdict: rolloutv1alpha1.ScoreVerdictPass,
		},
		{
			name: "inconclusive counted as zero",
			cfg: &rolloutv1alpha1.ScoringSpec{
				PassScore: i32(80), MarginalScore: i32(60),
				InconclusivePolicy: rolloutv1alpha1.InconclusivePolicyCountAsZero,
			},
			metrics: []MetricScore{
				{Name: "a", Weight: 4, Outcome: MetricOutcomePass},
				{Name: "b", Weight: 1, Outcome: MetricOutcomeFail},
				{Name: "c", Weight: 5, Outcome: MetricOutcomeInconclusive},
			},
			score: 40, verdict: rolloutv1alpha1.ScoreVerdictFail,
		},
		{
			name: "all inconclusive is marginal",
			cfg:  cfg,
			metrics: []MetricScore{
				{Name: "a", Weight: 1, Outcome: MetricOutcomeInconclusive},
				{Name: "b", Weight: 2, Outcome: MetricOutcomeInconclusive},
			},
			score: 0, verdict: rolloutv1alpha1.ScoreVerdictMarginal, allInc: true,
		},
		{
			name: "defaults 80/60 and default weight",
			cfg:  &rolloutv1alpha1.ScoringSpec{},
			metrics: []MetricScore{
				{Name: "a", Outcome: MetricOutcomePass},
				{Name: "b", Outcome: MetricOutcomePass},
				{Name: "c", Outcome: MetricOutcomeFail},
			},
			score: 66.67, verdict: rolloutv1alpha1.ScoreVerdictMarginal,
		},
		{
			name: "threshold boundaries are inclusive",
			cfg:  &rolloutv1alpha1.ScoringSpec{PassScore: i32(75), MarginalScore: i32(75)},
			metrics: []MetricScore{
				{Name: "a", Weight: 3, Outcome: MetricOutcomePass},
				{Name: "b", Weight: 1, Outcome: MetricOutcomeFail},
			},
			score: 75, verdict: rolloutv1alpha1.ScoreVerdictPass,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeScore(tc.cfg, tc.metrics)
			if got.Score != tc.score || got.Verdict != tc.verdict || got.CriticalFailure != tc.critical || got.AllInconclusive != tc.allInc {
				t.Fatalf("ComputeScore = {score %v verdict %s critical %v allInc %v}, want {%v %s %v %v}",
					got.Score, got.Verdict, got.CriticalFailure, got.AllInconclusive, tc.score, tc.verdict, tc.critical, tc.allInc)
			}
			for i, m := range got.Metrics {
				want := int32(0)
				if m.Outcome == MetricOutcomePass {
					want = m.Weight
				}
				if m.Contribution != want {
					t.Errorf("metric %d contribution = %d, want %d", i, m.Contribution, want)
				}
			}
		})
	}
}

func TestMetricWeightAndThresholds(t *testing.T) {
	if w := MetricWeight(rolloutv1alpha1.MetricTemplateRef{Name: "x"}); w != 1 {
		t.Errorf("default weight = %d, want 1", w)
	}
	if w := MetricWeight(rolloutv1alpha1.MetricTemplateRef{Name: "x", Weight: i32(7)}); w != 7 {
		t.Errorf("weight = %d, want 7", w)
	}
	if w := MetricWeight(rolloutv1alpha1.MetricTemplateRef{Name: "x", Weight: i32(0)}); w != 1 {
		t.Errorf("zero weight = %d, want default 1", w)
	}
	p, m := ScoringThresholds(nil)
	if p != 80 || m != 60 {
		t.Errorf("default thresholds = %d/%d, want 80/60", p, m)
	}
	p, m = ScoringThresholds(&rolloutv1alpha1.ScoringSpec{PassScore: i32(95)})
	if p != 95 || m != 60 {
		t.Errorf("thresholds = %d/%d, want 95/60", p, m)
	}
}

func TestScoreSummaryAndFormat(t *testing.T) {
	s := ComputeScore(&rolloutv1alpha1.ScoringSpec{}, []MetricScore{
		{Name: "latency", Weight: 2, Outcome: MetricOutcomePass},
		{Name: "smoke", Weight: 1, Critical: true, Outcome: MetricOutcomeFail},
	})
	msg := s.Summary()
	for _, want := range []string{"weighted score 66.67", "Fail", "critical metric failed", "latency=Pass(w=2)", "smoke=Fail(w=1, critical)"} {
		if !strings.Contains(msg, want) {
			t.Errorf("summary %q missing %q", msg, want)
		}
	}
	for in, want := range map[float64]string{100: "100", 66.67: "66.67", 90.5: "90.5", 0: "0"} {
		if got := FormatScore(in); got != want {
			t.Errorf("FormatScore(%v) = %q, want %q", in, got, want)
		}
	}
}
