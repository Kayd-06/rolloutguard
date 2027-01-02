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
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/metrics"
)

// ScheduleOptions controls a per-metric scheduled evaluation.
type ScheduleOptions struct {
	// Scope identifies the rollout cycle, step, and analysis stage.
	Scope string
	Now   time.Time
	// DefaultInterval applies to templates that do not set spec.interval.
	DefaultInterval time.Duration
}

// ScheduleResult describes per-metric scheduling and failure accounting.
type ScheduleResult struct {
	State     *rolloutv1alpha1.MetricAnalysisStatus
	NextCheck time.Duration
	// Timed is true when at least one template sets an explicit interval.
	Timed bool
	// Skipped is true when no metric was due.
	Skipped bool
	// MetricLimitExceeded is true when a metric reached its own failureLimit.
	MetricLimitExceeded bool
	// CountRolloutFailure means this evaluation adds one failure to the rollout-level counter.
	CountRolloutFailure bool
	// CountInconclusive means this evaluation adds one inconclusive check to the rollout-level counter.
	CountInconclusive bool
}

func customInterval(t *rolloutv1alpha1.MetricTemplate) time.Duration {
	if t.Spec.Interval != nil && t.Spec.Interval.Duration > 0 {
		return t.Spec.Interval.Duration
	}
	return 0
}

func cacheStatistical(s *StatisticalResult) *rolloutv1alpha1.StatisticalAnalysisResult {
	if s == nil {
		return nil
	}
	return &rolloutv1alpha1.StatisticalAnalysisResult{
		Template: s.Template, Method: s.Method, Direction: s.Direction, Verdict: s.Verdict,
		PValue: FormatStat(s.PValue), EffectSize: FormatStat(s.EffectSize),
		BaselineSamples: int32(s.BaselineSamples), CanarySamples: int32(s.CanarySamples),
	}
}

func restoreStatistical(s *rolloutv1alpha1.StatisticalAnalysisResult) *StatisticalResult {
	if s == nil {
		return nil
	}
	p, _ := strconv.ParseFloat(s.PValue, 64)
	e, _ := strconv.ParseFloat(s.EffectSize, 64)
	return &StatisticalResult{
		Template: s.Template, Method: s.Method, Direction: s.Direction, Verdict: s.Verdict,
		PValue: p, EffectSize: e, BaselineSamples: int(s.BaselineSamples), CanarySamples: int(s.CanarySamples),
	}
}

// EvaluateScheduled evaluates each MetricTemplate at its own interval and tracks per-metric
// consecutive failures. enabled is false when no referenced template sets interval or
// failureLimit; the caller then uses Evaluate.
func (a *TemplateAnalyzer) EvaluateScheduled(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, opts ScheduleOptions) (out Result, enabled bool, err error) {
	if rollout == nil || rollout.Spec.Analysis == nil || len(rollout.Spec.Analysis.Templates) == 0 {
		return Result{}, false, nil
	}
	cfg := rollout.Spec.Analysis
	templates := make([]rolloutv1alpha1.MetricTemplate, len(cfg.Templates))
	custom, timed := false, false
	for i, ref := range cfg.Templates {
		ns := ref.Namespace
		if ns == "" {
			ns = rollout.Namespace
		}
		key := types.NamespacedName{Namespace: ns, Name: ref.Name}
		if err := a.Client.Get(ctx, key, &templates[i]); err != nil {
			return Result{}, false, fmt.Errorf("get MetricTemplate %s: %w", key.String(), err)
		}
		if customInterval(&templates[i]) > 0 {
			custom, timed = true, true
		}
		if templates[i].Spec.FailureLimit > 0 {
			custom = true
		}
	}
	if !custom {
		return Result{}, false, nil
	}

	ctx, span := tracer.Start(ctx, "analysis.Evaluate", trace.WithAttributes(
		attribute.String("rollout.namespace", rollout.Namespace),
		attribute.String("rollout.name", rollout.Name),
		attribute.Int("analysis.template_count", len(cfg.Templates)),
	))
	defer func() {
		span.SetAttributes(attribute.String("analysis.result", resultLabel(out)))
		span.End()
	}()

	prev := rollout.Status.MetricAnalysis
	if prev != nil && prev.Scope != opts.Scope {
		prev = nil
	}
	state := &rolloutv1alpha1.MetricAnalysisStatus{Scope: opts.Scope, Metrics: make([]rolloutv1alpha1.MetricCheckStatus, len(cfg.Templates))}
	vars := BuildTemplateVars(rollout)
	fresh := make([]bool, len(cfg.Templates))
	independent := make([]bool, len(cfg.Templates))
	anyFresh := false
	var next time.Duration

	for i, ref := range cfg.Templates {
		t := &templates[i]
		ns := ref.Namespace
		if ns == "" {
			ns = rollout.Namespace
		}
		interval := customInterval(t)
		effective := interval
		if effective == 0 {
			effective = opts.DefaultInterval
		}
		independent[i] = t.Spec.FailureLimit > 0 && (cfg.Scoring == nil || ref.Critical)

		var check rolloutv1alpha1.MetricCheckStatus
		due := true
		if prev != nil && i < len(prev.Metrics) {
			p := prev.Metrics[i]
			if p.Name == t.Name && p.Namespace == ns && p.TemplateUID == string(t.UID) && p.TemplateGeneration == t.Generation {
				check = *p.DeepCopy()
				elapsed := opts.Now.Sub(p.LastEvaluatedAt.Time)
				if timed && elapsed >= 0 && elapsed < effective {
					due = false
				}
			}
		}

		if due {
			res := a.evaluateTemplate(ctx, t, jobTemplateVars(vars, rollout))
			failures := check.ConsecutiveFailures
			outcome := MetricOutcomePass
			switch {
			case res.Pending:
				outcome = MetricOutcomePending
			case res.Inconclusive:
				outcome = MetricOutcomeInconclusive
				if independent[i] && cfg.InconclusiveLimit <= 0 {
					failures++
				}
			case res.Passed:
				failures = 0
			default:
				outcome = MetricOutcomeFail
				if independent[i] {
					failures++
				}
			}
			if !independent[i] {
				failures = 0
			}
			check = rolloutv1alpha1.MetricCheckStatus{
				Name:                t.Name,
				Namespace:           ns,
				TemplateUID:         string(t.UID),
				TemplateGeneration:  t.Generation,
				LastEvaluatedAt:     metav1.NewMicroTime(opts.Now.UTC().Truncate(time.Microsecond)),
				Outcome:             outcome,
				Message:             res.Message,
				ConsecutiveFailures: failures,
				Statistical:         cacheStatistical(res.Statistical),
			}
			fresh[i] = true
			anyFresh = true
		}
		check.FailureLimit = 0
		if independent[i] {
			check.FailureLimit = t.Spec.FailureLimit
		}
		state.Metrics[i] = check

		remaining := check.LastEvaluatedAt.Add(effective).Sub(opts.Now)
		if remaining <= 0 {
			remaining = effective
		}
		if next == 0 || remaining < next {
			next = remaining
		}
	}

	sched := &ScheduleResult{State: state, NextCheck: next, Timed: timed, Skipped: !anyFresh}
	exceeded := ""
	for i, m := range state.Metrics {
		if independent[i] && m.ConsecutiveFailures >= m.FailureLimit {
			exceeded = fmt.Sprintf("template %s (%s) reached its failureLimit (%d/%d): %s", m.Name, templates[i].Spec.Provider, m.ConsecutiveFailures, m.FailureLimit, m.Message)
			sched.MetricLimitExceeded = true
			break
		}
	}

	describe := func(i int) string {
		m := state.Metrics[i]
		s := fmt.Sprintf("template %s (%s): %s", m.Name, templates[i].Spec.Provider, m.Message)
		if independent[i] && (m.Outcome == MetricOutcomeFail || (m.Outcome == MetricOutcomeInconclusive && cfg.InconclusiveLimit <= 0)) {
			s += fmt.Sprintf(" (metric failures %d/%d)", m.ConsecutiveFailures, m.FailureLimit)
		}
		return s
	}

	var statistical *StatisticalResult
	if cfg.Scoring != nil {
		breakdown := make([]MetricScore, 0, len(state.Metrics))
		var pending []string
		for i, m := range state.Metrics {
			breakdown = append(breakdown, MetricScore{
				Name: m.Name, Weight: MetricWeight(cfg.Templates[i]), Critical: cfg.Templates[i].Critical,
				Outcome: m.Outcome, Message: m.Message,
			})
			if m.Outcome == MetricOutcomePending {
				pending = append(pending, m.Name)
			}
			if m.Statistical != nil {
				statistical = restoreStatistical(m.Statistical)
			}
		}
		if len(pending) > 0 {
			out = Result{Pending: true, Message: fmt.Sprintf("weighted scoring pending: %s still running", strings.Join(pending, ", ")), Statistical: statistical}
		} else {
			score := ComputeScore(cfg.Scoring, breakdown)
			out = Result{Message: score.Summary(), Statistical: statistical, Score: &score}
			if anyFresh {
				span := trace.SpanFromContext(ctx)
				span.SetAttributes(
					attribute.Float64("rollout.analysis.score", score.Score),
					attribute.String("rollout.analysis.verdict", string(score.Verdict)),
					attribute.Bool("rollout.analysis.critical_failure", score.CriticalFailure),
				)
				metrics.RecordAnalysisScore(rollout.Namespace, rollout.Name, score.Score, string(score.Verdict))
			}
			switch score.Verdict {
			case rolloutv1alpha1.ScoreVerdictPass:
				out.Passed = true
			case rolloutv1alpha1.ScoreVerdictMarginal:
				out.Inconclusive = true
				for i, m := range state.Metrics {
					if fresh[i] && m.Outcome != MetricOutcomePass {
						if cfg.InconclusiveLimit > 0 {
							sched.CountInconclusive = true
						} else {
							sched.CountRolloutFailure = true
						}
					}
				}
			default:
				for i, m := range state.Metrics {
					if !fresh[i] || independent[i] {
						continue
					}
					if m.Outcome == MetricOutcomeFail || (m.Outcome == MetricOutcomeInconclusive && cfg.InconclusiveLimit <= 0) {
						sched.CountRolloutFailure = true
					}
				}
				if !sched.CountRolloutFailure {
					for i, m := range state.Metrics {
						if fresh[i] && m.Outcome == MetricOutcomeInconclusive && cfg.InconclusiveLimit > 0 {
							sched.CountInconclusive = true
						}
					}
				}
			}
		}
	} else {
		firstBad := -1
		var pending, summaries []string
		for i, m := range state.Metrics {
			if m.Statistical != nil && (m.Outcome == MetricOutcomePass || firstBad == i) {
				statistical = restoreStatistical(m.Statistical)
			}
			switch m.Outcome {
			case MetricOutcomePending:
				pending = append(pending, describe(i))
			case MetricOutcomePass:
				summaries = append(summaries, fmt.Sprintf("%s=%s", m.Name, m.Message))
			default:
				if firstBad == -1 {
					firstBad = i
					if m.Statistical != nil {
						statistical = restoreStatistical(m.Statistical)
					}
				}
				if !fresh[i] {
					continue
				}
				if m.Outcome == MetricOutcomeInconclusive && cfg.InconclusiveLimit > 0 {
					sched.CountInconclusive = true
				} else if !independent[i] {
					sched.CountRolloutFailure = true
				}
			}
		}
		switch {
		case firstBad >= 0:
			out = Result{Message: describe(firstBad), Inconclusive: state.Metrics[firstBad].Outcome == MetricOutcomeInconclusive, Statistical: statistical}
		case len(pending) > 0:
			out = Result{Pending: true, Message: strings.Join(pending, "; "), Statistical: statistical}
		default:
			out = Result{Passed: true, Message: fmt.Sprintf("all %d templates passed (%s)", len(summaries), strings.Join(summaries, "; ")), Statistical: statistical}
		}
	}

	if exceeded != "" {
		out.Passed = false
		out.Pending = false
		out.Inconclusive = false
		out.Message = exceeded
	}
	out.Schedule = sched
	return out, true, nil
}
