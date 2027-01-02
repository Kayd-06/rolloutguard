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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
	"github.com/Kayd-06/rolloutguard/internal/metrics"
)

type scheduledAnalyzer interface {
	EvaluateScheduled(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, opts analysis.ScheduleOptions) (analysis.Result, bool, error)
}

// evaluateConfiguredAnalysis uses per-template intervals and failure limits when any
// referenced MetricTemplate sets them. Otherwise it preserves the original evaluation.
func (r *CanaryRolloutReconciler) evaluateConfiguredAnalysis(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, cfg *rolloutv1alpha1.AnalysisSpec, stage string) (AnalysisResult, error) {
	target := rollout
	if IsBlueGreen(rollout) {
		target = rollout.DeepCopy()
		target.Spec.Analysis = cfg
	}
	if sa, ok := r.analyzer().(scheduledAnalyzer); ok && cfg != nil && len(cfg.Templates) > 0 {
		scope := fmt.Sprintf("%s/%s/%d/%s", stage, rollout.Status.CanaryImage, rollout.Status.CurrentStepIndex, rollout.Annotations[analysis.RolloutStartedAtAnnotation])
		result, enabled, err := sa.EvaluateScheduled(ctx, target, analysis.ScheduleOptions{
			Scope:           scope,
			Now:             r.now(),
			DefaultInterval: r.analysisInterval(),
		})
		if err != nil {
			return AnalysisResult{}, err
		}
		if enabled {
			rollout.Status.MetricAnalysis = result.Schedule.State
			return result, nil
		}
	}
	rollout.Status.MetricAnalysis = nil
	return r.analyzer().Evaluate(ctx, target)
}

func (r *CanaryRolloutReconciler) nextAnalysisCheck(result AnalysisResult) time.Duration {
	if result.Schedule != nil && result.Schedule.Timed && result.Schedule.NextCheck > 0 {
		return result.Schedule.NextCheck
	}
	return r.analysisInterval()
}

func scheduledCount(result AnalysisResult) (failure, inconclusive bool) {
	s := result.Schedule
	if s == nil || s.Skipped {
		return false, false
	}
	return s.CountRolloutFailure, s.CountInconclusive
}

// applyScheduledFailure updates rollout-level counters for a failed scheduled evaluation.
// It returns true when the rollout must roll back, and the reason for the rollback.
func (r *CanaryRolloutReconciler) applyScheduledFailure(rollout *rolloutv1alpha1.CanaryRollout, result AnalysisResult, failureLimit, inconclusiveLimit int32, prefix string) (bool, string, string) {
	failure, inconclusive := scheduledCount(result)
	if prefix != "" {
		prefix += " "
	}
	if inconclusive {
		rollout.Status.InconclusiveChecks++
		r.recordEvent(rollout, corev1.EventTypeWarning, "AnalysisInconclusive",
			fmt.Sprintf("%scheck inconclusive (%d/%d): %s", prefix, rollout.Status.InconclusiveChecks, inconclusiveLimit, result.Message))
	}
	if failure {
		rollout.Status.FailedChecks++
		r.recordEvent(rollout, corev1.EventTypeWarning, "AnalysisFailed",
			fmt.Sprintf("%scheck failed (%d/%d): %s", prefix, rollout.Status.FailedChecks, failureLimit, result.Message))
	}
	s := result.Schedule
	if !failure && !inconclusive && !s.Skipped {
		r.recordEvent(rollout, corev1.EventTypeWarning, "AnalysisFailed", prefix+result.Message)
	}
	if s.MetricLimitExceeded {
		return true, "slo_breach", "Metric failure limit reached: " + result.Message
	}
	if failure && rollout.Status.FailedChecks >= failureLimit {
		return true, "slo_breach", fmt.Sprintf("Failure limit reached (%d/%d): %s", rollout.Status.FailedChecks, failureLimit, result.Message)
	}
	if inconclusive && inconclusiveLimit > 0 && rollout.Status.InconclusiveChecks >= inconclusiveLimit {
		return true, "inconclusive_limit", fmt.Sprintf("Inconclusive limit reached (%d/%d): %s", rollout.Status.InconclusiveChecks, inconclusiveLimit, result.Message)
	}
	return false, "", ""
}

// metricRollbackMessage describes a rollback caused by a metric-specific failure limit.
// It returns an empty string for other rollbacks.
func metricRollbackMessage(rollout *rolloutv1alpha1.CanaryRollout) string {
	if rollout.Status.MetricAnalysis != nil {
		for _, m := range rollout.Status.MetricAnalysis.Metrics {
			if m.FailureLimit > 0 && m.ConsecutiveFailures >= m.FailureLimit {
				return rollout.Status.LastAnalysisMessage
			}
		}
	}
	return ""
}

func (r *CanaryRolloutReconciler) reconcileScheduledCanaryFailure(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, result AnalysisResult) (ctrl.Result, error) {
	if result.Schedule.Skipped {
		return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
	}
	rollback, reason, message := r.applyScheduledFailure(rollout, result, FailureLimitFor(rollout), InconclusiveLimitFor(rollout), "SLO")
	rollout.Status.ObservedGeneration = rollout.Generation
	if rollback {
		clearManualGate(rollout, "RollbackTriggered", "Failure limit reached; rolling back")
		rollout.Status.Phase = rolloutv1alpha1.PhaseRollingBack
		metrics.RecordRollback(rollout.Namespace, rollout.Name, reason)
		setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "RollbackTriggered", message)
		r.recordEvent(rollout, corev1.EventTypeWarning, "RollbackTriggered", message+"; initiating automatic rollback")
		if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}
	if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
}
