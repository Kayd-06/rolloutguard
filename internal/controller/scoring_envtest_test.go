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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func i32p(v int32) *int32 { return &v }

// scoredProm serves a fixed Prometheus vector value per metric name contained in the query.
func scoredProm(t *testing.T, values map[string]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		for name, v := range values {
			if strings.Contains(q, name) {
				w.Header().Set("Content-Type", "application/json")
				if v == "" {
					_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1735123200,%q]}]}}`, v)
				return
			}
		}
		http.Error(w, "unknown query "+q, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func createScoredTemplate(t *testing.T, c client.Client, name, promURL, metric, maxValue string) {
	t.Helper()
	mv := maxValue
	tmpl := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address: promURL,
				Query:   metric + `{namespace="{{.Namespace}}"}`,
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{MaxValue: &mv},
		},
	}
	if err := c.Create(context.Background(), tmpl); err != nil {
		t.Fatalf("create MetricTemplate %s: %v", name, err)
	}
}

func TestWeightedScoringEnvtest(t *testing.T) {
	k8sClient := startGatewayEnvTest(t)
	ctx := context.Background()

	get := func(name string) rolloutv1alpha1.CanaryRollout {
		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout %s: %v", name, err)
		}
		return cur
	}

	// metric values: "good" passes max 0.5, "bad" fails it.
	setup := func(t *testing.T, name string, values map[string]string, refs []rolloutv1alpha1.MetricTemplateRef, inconclusiveLimit int32) {
		t.Helper()
		prom := scoredProm(t, values)
		createSampleDeployment(t, k8sClient, name, "app:v1", 2)
		for _, ref := range refs {
			createScoredTemplate(t, k8sClient, ref.Name, prom.URL, strings.TrimPrefix(ref.Name, name+"-"), "0.5")
		}
		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: name},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 20, Pause: &metav1.Duration{Duration: 100 * time.Millisecond}},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					Templates:         refs,
					FailureLimit:      1,
					InconclusiveLimit: inconclusiveLimit,
					Scoring:           &rolloutv1alpha1.ScoringSpec{PassScore: i32p(80), MarginalScore: i32p(60)},
				},
			},
		}
		if err := k8sClient.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}
	}

	t.Run("low-weight failure still passes when aggregate score >= passScore", func(t *testing.T) {
		setup(t, "score-pass", map[string]string{"latency": "0.1", "errors": "0.1", "cpu": "0.9"}, []rolloutv1alpha1.MetricTemplateRef{
			{Name: "score-pass-latency", Weight: i32p(5)},
			{Name: "score-pass-errors", Weight: i32p(4)},
			{Name: "score-pass-cpu", Weight: i32p(1)},
		}, 0)
		waitFor(t, 20*time.Second, "score-pass Succeeded", func() (bool, error) {
			return get("score-pass").Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
		})
		st := get("score-pass").Status.LastAnalysisScore
		if st == nil || st.Score != "90" || st.Verdict != rolloutv1alpha1.ScoreVerdictPass || st.CriticalFailure {
			t.Fatalf("unexpected score status: %+v", st)
		}
		if len(st.Metrics) != 3 || st.Metrics[2].Outcome != "Fail" || st.Metrics[2].Contribution != 0 || st.Metrics[0].Contribution != 5 {
			t.Fatalf("unexpected metric breakdown: %+v", st.Metrics)
		}
	})

	t.Run("critical metric failure fails despite high score", func(t *testing.T) {
		setup(t, "score-critical", map[string]string{"latency": "0.1", "errors": "0.1", "smoke": "0.9"}, []rolloutv1alpha1.MetricTemplateRef{
			{Name: "score-critical-latency", Weight: i32p(50)},
			{Name: "score-critical-errors", Weight: i32p(49)},
			{Name: "score-critical-smoke", Weight: i32p(1), Critical: true},
		}, 0)
		waitFor(t, 20*time.Second, "score-critical Degraded", func() (bool, error) {
			return get("score-critical").Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
		})
		cur := get("score-critical")
		st := cur.Status.LastAnalysisScore
		if st == nil || st.Score != "99" || st.Verdict != rolloutv1alpha1.ScoreVerdictFail || !st.CriticalFailure {
			t.Fatalf("unexpected score status: %+v", st)
		}
		if cur.Status.StableImage != "app:v1" {
			t.Fatalf("stable image after rollback = %q, want app:v1", cur.Status.StableImage)
		}
	})

	t.Run("marginal verdict holds the step as an inconclusive check", func(t *testing.T) {
		setup(t, "score-marginal", map[string]string{"latency": "0.1", "errors": "0.9"}, []rolloutv1alpha1.MetricTemplateRef{
			{Name: "score-marginal-latency", Weight: i32p(7)},
			{Name: "score-marginal-errors", Weight: i32p(3)},
		}, 1000)
		waitFor(t, 20*time.Second, "score-marginal inconclusive checks recorded", func() (bool, error) {
			cur := get("score-marginal")
			return cur.Status.LastAnalysisScore != nil && cur.Status.InconclusiveChecks >= 2, nil
		})
		cur := get("score-marginal")
		st := cur.Status.LastAnalysisScore
		if st.Score != "70" || st.Verdict != rolloutv1alpha1.ScoreVerdictMarginal {
			t.Fatalf("unexpected score status: %+v", st)
		}
		if cur.Status.Phase != rolloutv1alpha1.PhaseAnalyzing || cur.Status.CurrentStepIndex != 0 || cur.Status.FailedChecks != 0 {
			t.Fatalf("marginal verdict should hold step 0 without failures: phase=%s step=%d failed=%d",
				cur.Status.Phase, cur.Status.CurrentStepIndex, cur.Status.FailedChecks)
		}
	})
}

func TestBlueGreenWeightedScoringEnvtest(t *testing.T) {
	k8sClient := startGatewayEnvTest(t)
	ctx := context.Background()
	simulateDeploymentReadiness(t, k8sClient)
	prom := scoredProm(t, map[string]string{"latency": "0.1", "smoke": "0.9"})
	createSampleDeployment(t, k8sClient, "bg-score", "app:v1", 2)
	createHTTPRoute(t, k8sClient, "bg-score-route", "bg-score", "bg-score-canary")
	createScoredTemplate(t, k8sClient, "bg-score-latency", prom.URL, "latency", "0.5")
	createScoredTemplate(t, k8sClient, "bg-score-smoke", prom.URL, "smoke", "0.5")
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "bg-score", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "bg-score"},
			CanaryImage: "app:v2",
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "bg-score-route"},
			},
			BlueGreen: &rolloutv1alpha1.BlueGreenSpec{
				AutoPromotionEnabled: true,
				PrePromotionAnalysis: &rolloutv1alpha1.AnalysisSpec{
					Templates: []rolloutv1alpha1.MetricTemplateRef{
						{Name: "bg-score-latency", Weight: i32p(99)},
						{Name: "bg-score-smoke", Weight: i32p(1), Critical: true},
					},
					FailureLimit: 1,
					Scoring:      &rolloutv1alpha1.ScoringSpec{},
				},
			},
		},
	}
	if err := k8sClient.Create(ctx, rollout); err != nil {
		t.Fatalf("create blue-green rollout: %v", err)
	}
	waitFor(t, 30*time.Second, "bg-score Degraded", func() (bool, error) {
		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "bg-score", Namespace: "default"}, &cur); err != nil {
			return false, err
		}
		return cur.Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
	})
	var cur rolloutv1alpha1.CanaryRollout
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "bg-score", Namespace: "default"}, &cur); err != nil {
		t.Fatal(err)
	}
	st := cur.Status.LastAnalysisScore
	if st == nil || st.Verdict != rolloutv1alpha1.ScoreVerdictFail || !st.CriticalFailure || st.PassScore != 80 || st.MarginalScore != 60 {
		t.Fatalf("unexpected blue-green score status: %+v", st)
	}
	if cur.Status.BlueGreen != nil && cur.Status.BlueGreen.CutoverAt != nil {
		t.Fatalf("critical pre-promotion failure must not cut over: %+v", cur.Status.BlueGreen)
	}
}
