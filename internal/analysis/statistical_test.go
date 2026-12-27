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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

// matrixJSON renders a Prometheus query_range matrix response with one series per slice.
func matrixJSON(series ...[]string) string {
	parts := make([]string, 0, len(series))
	for _, vals := range series {
		pairs := make([]string, 0, len(vals))
		for i, v := range vals {
			pairs = append(pairs, fmt.Sprintf("[%d,%q]", 1700000000+15*i, v))
		}
		parts = append(parts, fmt.Sprintf("{\"metric\":{},\"values\":[%s]}", strings.Join(pairs, ",")))
	}
	return fmt.Sprintf("{\"status\":\"success\",\"data\":{\"resultType\":\"matrix\",\"result\":[%s]}}", strings.Join(parts, ","))
}

func TestParsePrometheusMatrix(t *testing.T) {
	got, err := parsePrometheusMatrix([]byte(matrixJSON([]string{"1", "NaN", "2.5"}, []string{"+Inf", "3"})))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[1 2.5 3]" {
		t.Fatalf("samples = %v, want [1 2.5 3]", got)
	}
	if _, err := parsePrometheusMatrix([]byte("{\"status\":\"success\",\"data\":{\"resultType\":\"vector\",\"result\":[]}}")); err == nil {
		t.Fatal("expected error for non-matrix result")
	}
	if _, err := parsePrometheusMatrix([]byte("{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"boom\"}")); err == nil {
		t.Fatal("expected error for prometheus error status")
	}
}

func TestTemplateAnalyzerStatistical(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	var mu sync.Mutex
	var canarySeries, baselineSeries []string
	var rangeCalls, instantCalls int
	var lastParams map[string]string
	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/query_range" {
			instantCalls++
			_, _ = fmt.Fprint(w, "{\"status\":\"success\",\"data\":{\"resultType\":\"vector\",\"result\":[]}}")
			return
		}
		rangeCalls++
		lastParams = map[string]string{}
		for _, k := range []string{"start", "end", "step", "query"} {
			lastParams[k] = r.URL.Query().Get(k)
		}
		if strings.Contains(r.URL.Query().Get("query"), "baseline") {
			_, _ = fmt.Fprint(w, matrixJSON(baselineSeries))
			return
		}
		_, _ = fmt.Fprint(w, matrixJSON(canarySeries))
	}))
	defer promSrv.Close()

	tmpl := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "latency-stats", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address:       promSrv.URL,
				Query:         "canary_latency",
				BaselineQuery: "baseline_latency",
			},
			Statistical: &rolloutv1alpha1.StatisticalConfig{RangeWindow: "5m", RangeStep: "15s"},
		},
	}
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "orders"},
			CanaryImage: "orders:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 100}},
			Analysis:    &rolloutv1alpha1.AnalysisSpec{Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "latency-stats"}}},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tmpl).Build()
	analyzer := NewTemplateAnalyzer(fakeClient)

	healthy := []string{"100", "102", "98", "101", "99", "103", "97", "100", "101", "99", "102", "98"}
	regressed := []string{"120", "122", "118", "121", "119", "123", "117", "120", "121", "119", "122", "118"}

	t.Run("healthy canary passes", func(t *testing.T) {
		mu.Lock()
		canarySeries, baselineSeries = healthy, healthy
		mu.Unlock()
		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Passed || res.Statistical == nil || res.Statistical.Verdict != "Pass" {
			t.Fatalf("expected statistical pass, got %+v (stats %+v)", res, res.Statistical)
		}
		mu.Lock()
		defer mu.Unlock()
		if instantCalls != 0 || rangeCalls == 0 {
			t.Fatalf("expected only query_range calls, got instant=%d range=%d", instantCalls, rangeCalls)
		}
		if lastParams["step"] != "15" {
			t.Fatalf("step = %q, want 15", lastParams["step"])
		}
		start, _ := strconv.ParseFloat(lastParams["start"], 64)
		end, _ := strconv.ParseFloat(lastParams["end"], 64)
		if d := end - start; d < 299.9 || d > 300.1 {
			t.Fatalf("end-start = %v, want 300s", d)
		}
	})

	t.Run("regressed canary fails", func(t *testing.T) {
		mu.Lock()
		canarySeries, baselineSeries = regressed, healthy
		mu.Unlock()
		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatal(err)
		}
		if res.Passed || res.Inconclusive || res.Statistical == nil || res.Statistical.Verdict != "Fail" {
			t.Fatalf("expected statistical failure, got %+v", res)
		}
		if res.Statistical.EffectSize != 1 || res.Statistical.BaselineSamples != 12 || res.Statistical.CanarySamples != 12 {
			t.Fatalf("unexpected stats: %+v", res.Statistical)
		}
		if !strings.Contains(res.Message, "p=") || !strings.Contains(res.Message, "n=12/12") {
			t.Fatalf("message lacks statistical details: %s", res.Message)
		}
	})

	t.Run("improved canary passes lowerIsBetter", func(t *testing.T) {
		mu.Lock()
		canarySeries, baselineSeries = healthy, regressed
		mu.Unlock()
		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Passed {
			t.Fatalf("expected pass for improvement, got %+v", res)
		}
	})

	t.Run("sparse samples are inconclusive", func(t *testing.T) {
		mu.Lock()
		canarySeries, baselineSeries = regressed[:3], healthy
		mu.Unlock()
		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatal(err)
		}
		if res.Passed || !res.Inconclusive || res.Statistical == nil || res.Statistical.Verdict != "Inconclusive" {
			t.Fatalf("expected inconclusive, got %+v", res)
		}
		if res.Statistical.CanarySamples != 3 {
			t.Fatalf("canary samples = %d, want 3", res.Statistical.CanarySamples)
		}
	})
}

func TestStatisticalResultJSONShape(t *testing.T) {
	// Guard against accidental encoding changes of the status details consumed by the CLI.
	b, err := json.Marshal(rolloutv1alpha1.StatisticalAnalysisResult{Method: "welchT", PValue: "0.01"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\"pValue\":\"0.01\"") {
		t.Fatalf("unexpected JSON: %s", b)
	}
}
