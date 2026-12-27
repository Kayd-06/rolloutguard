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

package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
)

// AnalysisResult represents the outcome of evaluating SLO gates for a CanaryRollout step.
type AnalysisResult = analysis.Result

// Analyzer evaluates SLO health during a canary rollout's Analyzing phase.
type Analyzer interface {
	Evaluate(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) (AnalysisResult, error)
}

// NoopAnalyzer always reports a passing evaluation when no metric templates are configured.
type NoopAnalyzer struct{}

// Evaluate returns a passing AnalysisResult.
func (NoopAnalyzer) Evaluate(_ context.Context, _ *rolloutv1alpha1.CanaryRollout) (AnalysisResult, error) {
	return AnalysisResult{
		Passed:  true,
		Message: "no analysis templates configured",
	}, nil
}

// statisticalStatus converts statistical analysis details into the API status representation.
func statisticalStatus(s *analysis.StatisticalResult) *rolloutv1alpha1.StatisticalAnalysisResult {
	if s == nil {
		return nil
	}
	return &rolloutv1alpha1.StatisticalAnalysisResult{
		Template:        s.Template,
		Method:          s.Method,
		Direction:       s.Direction,
		Verdict:         s.Verdict,
		PValue:          analysis.FormatStat(s.PValue),
		EffectSize:      analysis.FormatStat(s.EffectSize),
		BaselineSamples: int32(s.BaselineSamples),
		CanarySamples:   int32(s.CanarySamples),
	}
}

// scoreStatus converts a weighted multi-metric score into the API status representation.
func scoreStatus(s *analysis.ScoreResult, at metav1.Time) *rolloutv1alpha1.AnalysisScoreStatus {
	if s == nil {
		return nil
	}
	out := &rolloutv1alpha1.AnalysisScoreStatus{
		Score:           analysis.FormatScore(s.Score),
		Verdict:         s.Verdict,
		PassScore:       s.PassScore,
		MarginalScore:   s.MarginalScore,
		CriticalFailure: s.CriticalFailure,
		EvaluatedAt:     at,
		Metrics:         make([]rolloutv1alpha1.MetricScoreStatus, 0, len(s.Metrics)),
	}
	for _, m := range s.Metrics {
		out.Metrics = append(out.Metrics, rolloutv1alpha1.MetricScoreStatus{
			Name:         m.Name,
			Weight:       m.Weight,
			Critical:     m.Critical,
			Outcome:      m.Outcome,
			Contribution: m.Contribution,
			Message:      m.Message,
		})
	}
	return out
}

// recordAnalysisScore stores the weighted score of an evaluation in status and emits a
// Kubernetes event describing the aggregate verdict. Evaluations without scoring clear any
// previously recorded score.
func (r *CanaryRolloutReconciler) recordAnalysisScore(rollout *rolloutv1alpha1.CanaryRollout, result AnalysisResult) {
	if result.Pending {
		return
	}
	rollout.Status.LastAnalysisScore = scoreStatus(result.Score, metav1.NewTime(r.now()))
	s := result.Score
	if s == nil {
		return
	}
	eventType := corev1.EventTypeNormal
	if s.Verdict != rolloutv1alpha1.ScoreVerdictPass {
		eventType = corev1.EventTypeWarning
	}
	r.recordEvent(rollout, eventType, "AnalysisScore"+string(s.Verdict), s.Summary())
}
