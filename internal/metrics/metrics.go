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

// Package metrics registers and updates RolloutGuard's custom Prometheus controller metrics.
package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

var allPhases = []rolloutv1alpha1.RolloutPhase{
	rolloutv1alpha1.PhaseInitializing,
	rolloutv1alpha1.PhaseProgressing,
	rolloutv1alpha1.PhaseAnalyzing,
	rolloutv1alpha1.PhasePromoting,
	rolloutv1alpha1.PhaseRollingBack,
	rolloutv1alpha1.PhaseSucceeded,
	rolloutv1alpha1.PhaseDegraded,
}

var (
	// RolloutPhase reports 1 for the active phase of each CanaryRollout and 0 for inactive phases.
	RolloutPhase = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "rolloutguard_rollout_phase",
			Help: "Current lifecycle phase of a CanaryRollout (1 for active phase, 0 otherwise).",
		},
		[]string{"namespace", "name", "phase"},
	)

	// StepPromotionsTotal counts the number of canary steps promoted to the next stage.
	StepPromotionsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "rolloutguard_step_promotions_total",
			Help: "Total number of canary rollout step promotions.",
		},
		[]string{"namespace", "rollout"},
	)

	// RollbacksTotal counts rollbacks triggered by SLO breaches or manual aborts.
	RollbacksTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "rolloutguard_rollbacks_total",
			Help: "Total number of canary rollouts rolled back, labeled by reason.",
		},
		[]string{"namespace", "rollout", "reason"},
	)

	// AnalysisEvaluationsTotal counts SLO metric template evaluations by provider and outcome.
	AnalysisEvaluationsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "rolloutguard_analysis_evaluations_total",
			Help: "Total number of SLO analysis evaluations by provider and result.",
		},
		[]string{"provider", "result"},
	)

	// AnalysisDurationSeconds observes latency of SLO metric template evaluations by provider.
	AnalysisDurationSeconds = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "rolloutguard_analysis_duration_seconds",
			Help:    "Duration in seconds of SLO analysis evaluations by provider.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"provider"},
	)

	// AnalysisScore reports the most recent weighted multi-metric analysis score (0-100) of a CanaryRollout.
	AnalysisScore = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "rolloutguard_analysis_score",
			Help: "Most recent weighted multi-metric analysis score (0-100) of a CanaryRollout.",
		},
		[]string{"namespace", "rollout"},
	)

	// AnalysisScoreVerdictsTotal counts weighted multi-metric evaluations by aggregate verdict.
	AnalysisScoreVerdictsTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "rolloutguard_analysis_score_verdicts_total",
			Help: "Total number of weighted multi-metric analysis evaluations by verdict (Pass, Marginal, or Fail).",
		},
		[]string{"namespace", "rollout", "verdict"},
	)

	// WebhookDeliveriesTotal counts notification webhook deliveries by lifecycle event and result.
	WebhookDeliveriesTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "rolloutguard_webhook_deliveries_total",
			Help: "Total number of notification webhook deliveries by event and result (success or error).",
		},
		[]string{"event", "result"},
	)
)

func init() {
	ctrlmetrics.Registry.MustRegister(
		RolloutPhase,
		StepPromotionsTotal,
		RollbacksTotal,
		AnalysisEvaluationsTotal,
		AnalysisDurationSeconds,
		WebhookDeliveriesTotal,
		AnalysisScore,
		AnalysisScoreVerdictsTotal,
	)
}

// SetRolloutPhase marks activePhase as 1 and all other phases as 0 for the given rollout.
func SetRolloutPhase(namespace, name string, activePhase rolloutv1alpha1.RolloutPhase) {
	for _, p := range allPhases {
		val := 0.0
		if p == activePhase {
			val = 1.0
		}
		RolloutPhase.WithLabelValues(namespace, name, string(p)).Set(val)
	}
}

// ClearRolloutPhase deletes all phase gauge series for a deleted CanaryRollout.
func ClearRolloutPhase(namespace, name string) {
	for _, p := range allPhases {
		RolloutPhase.DeleteLabelValues(namespace, name, string(p))
	}
}

// RecordStepPromotion increments the step promotion counter for a rollout.
func RecordStepPromotion(namespace, rollout string) {
	StepPromotionsTotal.WithLabelValues(namespace, rollout).Inc()
}

// RecordRollback increments the rollback counter for a rollout and reason ("slo_breach", "inconclusive_limit", or "abort").
func RecordRollback(namespace, rollout, reason string) {
	RollbacksTotal.WithLabelValues(namespace, rollout, reason).Inc()
}

// RecordAnalysis records an SLO evaluation outcome ("passed", "failed", "inconclusive", or "error") and its duration.
func RecordAnalysis(provider, result string, duration time.Duration) {
	AnalysisEvaluationsTotal.WithLabelValues(provider, result).Inc()
	AnalysisDurationSeconds.WithLabelValues(provider).Observe(duration.Seconds())
}

// Webhook delivery result labels for WebhookDeliveriesTotal.
const (
	WebhookDeliverySuccess = "success"
	WebhookDeliveryError   = "error"
)

// RecordWebhookDelivery increments the webhook delivery counter for an event and result ("success" or "error").
func RecordWebhookDelivery(event, result string) {
	WebhookDeliveriesTotal.WithLabelValues(event, result).Inc()
}

// RecordAnalysisScore records the latest weighted analysis score and increments the verdict counter.
func RecordAnalysisScore(namespace, rollout string, score float64, verdict string) {
	AnalysisScore.WithLabelValues(namespace, rollout).Set(score)
	AnalysisScoreVerdictsTotal.WithLabelValues(namespace, rollout, verdict).Inc()
}
