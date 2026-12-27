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
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func statisticalMatrix(vals []string) string {
	pairs := make([]string, 0, len(vals))
	for i, v := range vals {
		pairs = append(pairs, fmt.Sprintf("[%d,%q]", 1735123200+15*i, v))
	}
	return fmt.Sprintf("{\"status\":\"success\",\"data\":{\"resultType\":\"matrix\",\"result\":[{\"metric\":{},\"values\":[%s]}]}}", strings.Join(pairs, ","))
}

func TestStatisticalCanaryAnalysisEnvtest(t *testing.T) {
	k8sClient := startGatewayEnvTest(t)
	ctx := context.Background()

	baseline := []string{"100", "102", "98", "101", "99", "103", "97", "100", "101", "99", "102", "98", "100", "101", "99", "102", "98", "100", "101", "99"}
	healthy := []string{"101", "100", "99", "102", "98", "101", "100", "99", "103", "97", "100", "102", "99", "101", "100", "98", "102", "100", "99", "101"}
	regressed := []string{"140", "142", "138", "141", "139", "143", "137", "140", "141", "139", "142", "138", "140", "141", "139", "142", "138", "140", "141", "139"}

	newProm := func(t *testing.T, canary []string) *httptest.Server {
		t.Helper()
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path != "/api/v1/query_range" {
				t.Errorf("unexpected Prometheus path %s, want /api/v1/query_range", r.URL.Path)
			}
			for _, k := range []string{"start", "end", "step"} {
				if r.URL.Query().Get(k) == "" {
					t.Errorf("query_range request missing %s", k)
				}
			}
			if strings.Contains(r.URL.Query().Get("query"), "stable") {
				_, _ = fmt.Fprint(w, statisticalMatrix(baseline))
				return
			}
			_, _ = fmt.Fprint(w, statisticalMatrix(canary))
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	setup := func(t *testing.T, name string, prom *httptest.Server, method rolloutv1alpha1.StatisticalMethod) {
		t.Helper()
		createSampleDeployment(t, k8sClient, name, "app:v1", 2)
		tmpl := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-latency", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderPrometheus,
				Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
					Address:       prom.URL,
					Query:         "histogram_quantile(0.99, canary_latency)",
					BaselineQuery: "histogram_quantile(0.99, stable_latency)",
				},
				Statistical: &rolloutv1alpha1.StatisticalConfig{Method: method},
			},
		}
		if err := k8sClient.Create(ctx, tmpl); err != nil {
			t.Fatalf("create MetricTemplate: %v", err)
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
					Templates:         []rolloutv1alpha1.MetricTemplateRef{{Name: name + "-latency"}},
					FailureLimit:      1,
					InconclusiveLimit: 3,
				},
			},
		}
		if err := k8sClient.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}
	}

	get := func(name string) rolloutv1alpha1.CanaryRollout {
		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout %s: %v", name, err)
		}
		return cur
	}

	t.Run("healthy canary is promoted", func(t *testing.T) {
		setup(t, "stat-healthy", newProm(t, healthy), "")
		waitFor(t, 20*time.Second, "stat-healthy Succeeded", func() (bool, error) {
			return get("stat-healthy").Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
		})
		cur := get("stat-healthy")
		st := cur.Status.LastStatisticalAnalysis
		if st == nil || st.Verdict != "Pass" || st.Method != "mannWhitneyU" || st.BaselineSamples != 20 || st.CanarySamples != 20 {
			t.Fatalf("unexpected statistical status: %+v", st)
		}
		if st.Template != "stat-healthy-latency" || st.PValue == "" || st.EffectSize == "" {
			t.Fatalf("incomplete statistical status: %+v", st)
		}
	})

	t.Run("significant regression triggers automatic rollback", func(t *testing.T) {
		setup(t, "stat-regress", newProm(t, regressed), rolloutv1alpha1.StatisticalMethodWelchT)
		waitFor(t, 20*time.Second, "stat-regress Degraded", func() (bool, error) {
			return get("stat-regress").Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
		})
		cur := get("stat-regress")
		st := cur.Status.LastStatisticalAnalysis
		if st == nil || st.Verdict != "Fail" || st.Method != "welchT" {
			t.Fatalf("unexpected statistical status: %+v", st)
		}
		if !strings.Contains(cur.Status.LastAnalysisMessage, "regression detected") {
			t.Fatalf("LastAnalysisMessage = %q, want regression detected", cur.Status.LastAnalysisMessage)
		}
	})

	t.Run("insufficient samples are inconclusive", func(t *testing.T) {
		setup(t, "stat-sparse", newProm(t, regressed[:4]), "")
		waitFor(t, 20*time.Second, "stat-sparse inconclusive recorded", func() (bool, error) {
			cur := get("stat-sparse")
			return cur.Status.LastStatisticalAnalysis != nil && cur.Status.LastStatisticalAnalysis.Verdict == "Inconclusive", nil
		})
		cur := get("stat-sparse")
		if cur.Status.LastStatisticalAnalysis.CanarySamples != 4 || cur.Status.InconclusiveChecks == 0 {
			t.Fatalf("expected inconclusive check with 4 canary samples, got status %+v", cur.Status)
		}
		if cur.Status.FailedChecks != 0 {
			t.Fatalf("inconclusive result must not count as failure, failedChecks=%d", cur.Status.FailedChecks)
		}
	})
}
