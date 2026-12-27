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
