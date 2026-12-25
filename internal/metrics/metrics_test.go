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

package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func TestRolloutPhaseMetrics(t *testing.T) {
	SetRolloutPhase("metrics-ns", "demo", rolloutv1alpha1.PhaseAnalyzing)

	if got := testutil.ToFloat64(RolloutPhase.WithLabelValues("metrics-ns", "demo", "Analyzing")); got != 1 {
		t.Fatalf("Analyzing gauge = %v, want 1", got)
	}
	if got := testutil.ToFloat64(RolloutPhase.WithLabelValues("metrics-ns", "demo", "Progressing")); got != 0 {
		t.Fatalf("Progressing gauge = %v, want 0", got)
	}

	SetRolloutPhase("metrics-ns", "demo", rolloutv1alpha1.PhaseSucceeded)
	if got := testutil.ToFloat64(RolloutPhase.WithLabelValues("metrics-ns", "demo", "Analyzing")); got != 0 {
		t.Fatalf("Analyzing gauge after transition = %v, want 0", got)
	}
	if got := testutil.ToFloat64(RolloutPhase.WithLabelValues("metrics-ns", "demo", "Succeeded")); got != 1 {
		t.Fatalf("Succeeded gauge = %v, want 1", got)
	}

	ClearRolloutPhase("metrics-ns", "demo")
}

func TestCounterAndHistogramMetrics(t *testing.T) {
	beforePromo := testutil.ToFloat64(StepPromotionsTotal.WithLabelValues("metrics-ns", "promo-test"))
	RecordStepPromotion("metrics-ns", "promo-test")
	if got := testutil.ToFloat64(StepPromotionsTotal.WithLabelValues("metrics-ns", "promo-test")); got != beforePromo+1 {
		t.Fatalf("StepPromotionsTotal = %v, want %v", got, beforePromo+1)
	}

	beforeRollback := testutil.ToFloat64(RollbacksTotal.WithLabelValues("metrics-ns", "rb-test", "slo_breach"))
	RecordRollback("metrics-ns", "rb-test", "slo_breach")
	if got := testutil.ToFloat64(RollbacksTotal.WithLabelValues("metrics-ns", "rb-test", "slo_breach")); got != beforeRollback+1 {
		t.Fatalf("RollbacksTotal = %v, want %v", got, beforeRollback+1)
	}

	beforeEval := testutil.ToFloat64(AnalysisEvaluationsTotal.WithLabelValues("prometheus", "passed"))
	RecordAnalysis("prometheus", "passed", 25*time.Millisecond)
	if got := testutil.ToFloat64(AnalysisEvaluationsTotal.WithLabelValues("prometheus", "passed")); got != beforeEval+1 {
		t.Fatalf("AnalysisEvaluationsTotal = %v, want %v", got, beforeEval+1)
	}
}
