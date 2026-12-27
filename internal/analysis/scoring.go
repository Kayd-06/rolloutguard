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
	"context"
	"fmt"
	"math"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Kayd-06/rolloutguard/internal/metrics"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

// Defaults for weighted multi-metric scoring.
const (
	DefaultPassScore     int32 = 80
	DefaultMarginalScore int32 = 60
	DefaultMetricWeight  int32 = 1
)

// Metric outcomes recorded in a weighted score breakdown.
const (
	MetricOutcomePass         = "Pass"
	MetricOutcomeFail         = "Fail"
	MetricOutcomeInconclusive = "Inconclusive"
	MetricOutcomePending      = "Pending"
)

// MetricScore is one metric's outcome and contribution to a weighted score.
type MetricScore struct {
	Name         string
	Weight       int32
	Critical     bool
	Outcome      string
	Contribution int32
	Message      string
}

// ScoreResult is the aggregate Kayenta-style weighted score of one analysis evaluation.
type ScoreResult struct {
	// Score is the weighted score in [0, 100], rounded to two decimals.
	Score float64
	// Verdict is Pass, Marginal, or Fail.
	Verdict rolloutv1alpha1.ScoreVerdict
	// PassScore and MarginalScore are the effective thresholds used.
	PassScore     int32
	MarginalScore int32
	// CriticalFailure is true when a critical metric failed.
	CriticalFailure bool
	// AllInconclusive is true when no metric produced a conclusive Pass or Fail.
	AllInconclusive bool
	// Metrics lists each metric in spec order.
	Metrics []MetricScore
}

// MetricWeight returns the effective weight of a template reference (default 1, clamped to 1..100).
func MetricWeight(ref rolloutv1alpha1.MetricTemplateRef) int32 {
	if ref.Weight == nil {
		return DefaultMetricWeight
	}
	w := *ref.Weight
	if w < 1 {
		return DefaultMetricWeight
	}
	if w > 100 {
		return 100
	}
	return w
}

// ScoringThresholds returns the effective pass and marginal scores (defaults 80 and 60).
func ScoringThresholds(cfg *rolloutv1alpha1.ScoringSpec) (pass, marginal int32) {
	pass, marginal = DefaultPassScore, DefaultMarginalScore
	if cfg == nil {
		return pass, marginal
	}
	if cfg.PassScore != nil {
		pass = *cfg.PassScore
	}
	if cfg.MarginalScore != nil {
		marginal = *cfg.MarginalScore
	}
	return pass, marginal
}

// ComputeScore aggregates per-metric outcomes into a weighted score and verdict.
//
// score = 100 * sum(weight of passing metrics) / sum(weight of scored metrics).
// Inconclusive metrics are excluded from the denominator when the policy is Exclude (default)
// and kept in the denominator with zero contribution when the policy is CountAsZero.
// Pending metrics are always excluded. When no metric is conclusive, the
// verdict is Marginal and AllInconclusive is set. A failed critical metric forces Fail.
func ComputeScore(cfg *rolloutv1alpha1.ScoringSpec, metrics []MetricScore) ScoreResult {
	pass, marginal := ScoringThresholds(cfg)
	countAsZero := cfg != nil && cfg.InconclusivePolicy == rolloutv1alpha1.InconclusivePolicyCountAsZero

	var numerator, denominator int64
	var conclusive int
	criticalFailure := false
	out := make([]MetricScore, len(metrics))
	copy(out, metrics)
	for i := range out {
		m := &out[i]
		if m.Weight < 1 {
			m.Weight = DefaultMetricWeight
		}
		m.Contribution = 0
		switch m.Outcome {
		case MetricOutcomePass:
			conclusive++
			numerator += int64(m.Weight)
			denominator += int64(m.Weight)
			m.Contribution = m.Weight
		case MetricOutcomeFail:
			conclusive++
			denominator += int64(m.Weight)
			if m.Critical {
				criticalFailure = true
			}
		case MetricOutcomeInconclusive:
			if countAsZero {
				denominator += int64(m.Weight)
			}
		}
	}

	res := ScoreResult{
		PassScore:       pass,
		MarginalScore:   marginal,
		CriticalFailure: criticalFailure,
		Metrics:         out,
	}
	if denominator > 0 {
		res.Score = math.Round(float64(numerator)/float64(denominator)*10000) / 100
	}

	switch {
	case criticalFailure:
		res.Verdict = rolloutv1alpha1.ScoreVerdictFail
	case conclusive == 0:
		res.Verdict = rolloutv1alpha1.ScoreVerdictMarginal
		res.AllInconclusive = true
	case res.Score >= float64(pass):
		res.Verdict = rolloutv1alpha1.ScoreVerdictPass
	case res.Score >= float64(marginal):
		res.Verdict = rolloutv1alpha1.ScoreVerdictMarginal
	default:
		res.Verdict = rolloutv1alpha1.ScoreVerdictFail
	}
	return res
}

// FormatScore renders a score with up to two decimals and no trailing zeros.
func FormatScore(score float64) string {
	s := fmt.Sprintf("%.2f", score)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// Summary renders a concise human-readable description of a weighted score.
func (s ScoreResult) Summary() string {
	parts := make([]string, 0, len(s.Metrics))
	for _, m := range s.Metrics {
		p := fmt.Sprintf("%s=%s(w=%d", m.Name, m.Outcome, m.Weight)
		if m.Critical {
			p += ", critical"
		}
		p += ")"
		parts = append(parts, p)
	}
	msg := fmt.Sprintf("weighted score %s (%s; pass>=%d, marginal>=%d)",
		FormatScore(s.Score), s.Verdict, s.PassScore, s.MarginalScore)
	if s.CriticalFailure {
		msg += "; critical metric failed"
	}
	if s.AllInconclusive {
		msg += "; all metrics inconclusive"
	}
	if len(parts) > 0 {
		msg += ": " + strings.Join(parts, ", ")
	}
	return msg
}

// evaluateScored evaluates every referenced MetricTemplate and aggregates the outcomes with
// Kayenta-style weighted scoring. Unlike the default all-must-pass evaluation it never stops
// at the first failing metric, so the score reflects every metric.
func (a *TemplateAnalyzer) evaluateScored(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) (Result, error) {
	cfg := rollout.Spec.Analysis.Scoring
	vars := BuildTemplateVars(rollout)
	breakdown := make([]MetricScore, 0, len(rollout.Spec.Analysis.Templates))
	var statistical *StatisticalResult
	pending := false

	for _, ref := range rollout.Spec.Analysis.Templates {
		ns := ref.Namespace
		if ns == "" {
			ns = rollout.Namespace
		}
		var tmpl rolloutv1alpha1.MetricTemplate
		key := types.NamespacedName{Namespace: ns, Name: ref.Name}
		if err := a.Client.Get(ctx, key, &tmpl); err != nil {
			return Result{}, fmt.Errorf("get MetricTemplate %s: %w", key.String(), err)
		}
		res := a.evaluateTemplate(ctx, &tmpl, jobTemplateVars(vars, rollout))
		m := MetricScore{
			Name:     tmpl.Name,
			Weight:   MetricWeight(ref),
			Critical: ref.Critical,
			Message:  res.Message,
		}
		switch {
		case res.Pending:
			m.Outcome = MetricOutcomePending
			pending = true
		case res.Inconclusive:
			m.Outcome = MetricOutcomeInconclusive
		case res.Passed:
			m.Outcome = MetricOutcomePass
		default:
			m.Outcome = MetricOutcomeFail
		}
		if res.Statistical != nil {
			statistical = res.Statistical
		}
		breakdown = append(breakdown, m)
	}

	if pending {
		names := make([]string, 0)
		for _, m := range breakdown {
			if m.Outcome == MetricOutcomePending {
				names = append(names, m.Name)
			}
		}
		return Result{
			Pending:     true,
			Message:     fmt.Sprintf("weighted scoring pending: %s still running", strings.Join(names, ", ")),
			Statistical: statistical,
		}, nil
	}

	score := ComputeScore(cfg, breakdown)
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		attribute.Float64("rollout.analysis.score", score.Score),
		attribute.String("rollout.analysis.verdict", string(score.Verdict)),
		attribute.Bool("rollout.analysis.critical_failure", score.CriticalFailure),
	)
	metrics.RecordAnalysisScore(rollout.Namespace, rollout.Name, score.Score, string(score.Verdict))

	out := Result{Message: score.Summary(), Statistical: statistical, Score: &score}
	switch score.Verdict {
	case rolloutv1alpha1.ScoreVerdictPass:
		out.Passed = true
	case rolloutv1alpha1.ScoreVerdictMarginal:
		out.Inconclusive = true
	default:
		// Fail: neither passed nor inconclusive.
	}
	return out, nil
}
