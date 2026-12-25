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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func TestCheckBaselineComparison(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		canary   float64
		baseline float64
		cond     *rolloutv1alpha1.SuccessConditionSpec
		wantOK   bool
		wantErr  bool
		wantSub  string
	}{
		{
			name:     "delta within bound passes",
			canary:   0.025,
			baseline: 0.01,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxDelta: strPtr("0.02")},
			wantOK:   true,
			wantSub:  "canary=0.025 baseline=0.01",
		},
		{
			name:     "delta exceeds bound fails",
			canary:   0.06,
			baseline: 0.01,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxDelta: strPtr("0.02")},
			wantOK:   false,
			wantSub:  "exceeds maxDelta",
		},
		{
			name:     "ratio within bound passes",
			canary:   120,
			baseline: 100,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxRatio: strPtr("1.25")},
			wantOK:   true,
			wantSub:  "canary=120 baseline=100",
		},
		{
			name:     "ratio exceeds bound fails",
			canary:   140,
			baseline: 100,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxRatio: strPtr("1.25")},
			wantOK:   false,
			wantSub:  "exceeds maxRatio",
		},
		{
			name:     "zero baseline with zero canary passes ratio",
			canary:   0,
			baseline: 0,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxRatio: strPtr("1.25")},
			wantOK:   true,
		},
		{
			name:     "zero baseline with positive canary fails ratio",
			canary:   0.01,
			baseline: 0,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxRatio: strPtr("1.25")},
			wantOK:   false,
			wantSub:  "exceeds maxRatio",
		},
		{
			name:     "negative baseline errors on maxRatio",
			canary:   1,
			baseline: -2,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxRatio: strPtr("1.5")},
			wantErr:  true,
		},
		{
			name:     "non-positive maxRatio errors",
			canary:   1,
			baseline: 1,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxRatio: strPtr("0")},
			wantErr:  true,
		},
		{
			name:     "NaN canary errors",
			canary:   math.NaN(),
			baseline: 1,
			cond:     &rolloutv1alpha1.SuccessConditionSpec{MaxDelta: strPtr("0.5")},
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ok, msg, err := CheckBaselineComparison(tc.canary, tc.baseline, tc.cond)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got ok=%v msg=%q", ok, msg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (msg=%q)", ok, tc.wantOK, msg)
			}
			if tc.wantSub != "" && !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("msg %q does not contain %q", msg, tc.wantSub)
			}
		})
	}
}

func TestTemplateAnalyzerBaselineAndInconclusive(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	var canaryResp, baselineResp string
	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(q, "baseline") {
			_, _ = fmt.Fprint(w, baselineResp)
			return
		}
		_, _ = fmt.Fprint(w, canaryResp)
	}))
	defer promSrv.Close()

	tmpl := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "relative-errors", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address:       promSrv.URL,
				Query:         `canary_err{app="{{.CanaryDeployment}}"}`,
				BaselineQuery: `baseline_err{app="{{.TargetDeployment}}"}`,
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{
				MaxDelta: strPtr("0.02"),
				MaxRatio: strPtr("2.0"),
			},
		},
	}

	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "orders"},
			CanaryImage: "orders:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 100}},
			Analysis: &rolloutv1alpha1.AnalysisSpec{
				Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "relative-errors"}},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tmpl).Build()
	analyzer := NewTemplateAnalyzer(fakeClient)

	t.Run("baseline comparison passes", func(t *testing.T) {
		canaryResp = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.02"]}]}}`
		baselineResp = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.015"]}]}}`

		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		if !res.Passed || res.Inconclusive {
			t.Fatalf("expected pass, got: %+v", res)
		}
		if !strings.Contains(res.Message, "baseline=0.015") {
			t.Fatalf("unexpected message: %s", res.Message)
		}
	})

	t.Run("baseline delta breach fails", func(t *testing.T) {
		canaryResp = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.05"]}]}}`
		baselineResp = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.01"]}]}}`

		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		if res.Passed || res.Inconclusive || !strings.Contains(res.Message, "exceeds maxDelta") {
			t.Fatalf("expected maxDelta breach, got: %+v", res)
		}
	})

	t.Run("canary empty vector returns inconclusive", func(t *testing.T) {
		canaryResp = `{"status":"success","data":{"resultType":"vector","result":[]}}`
		baselineResp = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.01"]}]}}`

		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		if res.Passed || !res.Inconclusive {
			t.Fatalf("expected inconclusive result, got: %+v", res)
		}
	})

	t.Run("baseline empty vector returns inconclusive", func(t *testing.T) {
		canaryResp = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.01"]}]}}`
		baselineResp = `{"status":"success","data":{"resultType":"vector","result":[]}}`

		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		if res.Passed || !res.Inconclusive || !strings.Contains(res.Message, "baseline") {
			t.Fatalf("expected baseline inconclusive result, got: %+v", res)
		}
	})
}
