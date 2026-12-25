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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func strPtr(s string) *string { return &s }

func TestRenderTemplate(t *testing.T) {
	vars := TemplateVars{
		Namespace:        "prod",
		RolloutName:      "payments-rollout",
		TargetDeployment: "payments",
		CanaryDeployment: "payments-rollout-canary",
	}

	got, err := RenderTemplate(
		`rate(http_errors{namespace="{{.Namespace}}",deployment="{{.CanaryDeployment}}"}[2m])`,
		vars,
	)
	if err != nil {
		t.Fatalf("RenderTemplate error: %v", err)
	}
	want := `rate(http_errors{namespace="prod",deployment="payments-rollout-canary"}[2m])`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	if _, err := RenderTemplate("{{.UnknownField}}", vars); err == nil {
		t.Fatal("expected error for unknown template field")
	}
}

func TestCheckThresholds(t *testing.T) {
	ok, _, err := CheckThresholds(0.005, &rolloutv1alpha1.SuccessConditionSpec{MaxValue: strPtr("0.01")})
	if err != nil || !ok {
		t.Fatalf("0.005 <= 0.01: got (%v, %v), want (true, nil)", ok, err)
	}

	ok, msg, err := CheckThresholds(0.05, &rolloutv1alpha1.SuccessConditionSpec{MaxValue: strPtr("0.01")})
	if err != nil || ok || !strings.Contains(msg, "exceeds maxValue") {
		t.Fatalf("0.05 > 0.01: got (%v, %q, %v)", ok, msg, err)
	}

	ok, msg, err = CheckThresholds(0.95, &rolloutv1alpha1.SuccessConditionSpec{MinValue: strPtr("0.99")})
	if err != nil || ok || !strings.Contains(msg, "below minValue") {
		t.Fatalf("0.95 < 0.99: got (%v, %q, %v)", ok, msg, err)
	}

	if _, _, err = CheckThresholds(1.0, &rolloutv1alpha1.SuccessConditionSpec{MaxValue: strPtr("not-a-float")}); err == nil {
		t.Fatal("expected error for invalid maxValue")
	}
}

func TestTemplateAnalyzerPrometheusAndHTTP(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = rolloutv1alpha1.AddToScheme(scheme)

	var lastQuery string
	promValue := "0.004"
	promStatus := http.StatusOK
	promBodyOverride := ""

	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			http.NotFound(w, r)
			return
		}
		lastQuery = r.URL.Query().Get("query")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(promStatus)
		if promBodyOverride != "" {
			_, _ = w.Write([]byte(promBodyOverride))
			return
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1735123200,%q]}]}}`, promValue)
	}))
	defer promSrv.Close()

	httpStatus := http.StatusOK
	httpDelay := time.Duration(0)
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if httpDelay > 0 {
			time.Sleep(httpDelay)
		}
		w.WriteHeader(httpStatus)
	}))
	defer probeSrv.Close()

	promTmpl := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "err-rate", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address: promSrv.URL,
				Query:   `err_rate{ns="{{.Namespace}}",canary="{{.CanaryDeployment}}"}`,
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{MaxValue: strPtr("0.01")},
		},
	}

	httpTmpl := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "health-probe", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderHTTP,
			HTTP: &rolloutv1alpha1.HTTPProviderSpec{
				URL:            probeSrv.URL + "/healthz",
				Method:         http.MethodGet,
				ExpectedStatus: http.StatusOK,
				Timeout:        &metav1.Duration{Duration: 2 * time.Second},
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{MaxValue: strPtr("500")},
		},
	}

	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "shop"},
			CanaryImage: "shop:v2",
			Analysis: &rolloutv1alpha1.AnalysisSpec{
				Templates: []rolloutv1alpha1.MetricTemplateRef{
					{Name: "err-rate"},
					{Name: "health-probe"},
				},
			},
		},
	}

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(promTmpl, httpTmpl).Build()
	analyzer := NewTemplateAnalyzer(fc)

	t.Run("both templates pass and query variables render", func(t *testing.T) {
		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		if !res.Passed {
			t.Fatalf("expected pass, got fail: %s", res.Message)
		}
		wantQuery := `err_rate{ns="default",canary="shop-rollout-canary"}`
		if lastQuery != wantQuery {
			t.Fatalf("rendered query = %q, want %q", lastQuery, wantQuery)
		}
	})

	t.Run("prometheus scalar result passes", func(t *testing.T) {
		promBodyOverride = `{"status":"success","data":{"resultType":"scalar","result":[1735123200,"0.002"]}}`
		defer func() { promBodyOverride = "" }()

		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil || !res.Passed {
			t.Fatalf("scalar expected pass, got (%+v, %v)", res, err)
		}
	})

	t.Run("prometheus threshold breach fails", func(t *testing.T) {
		promValue = "0.08"
		defer func() { promValue = "0.004" }()

		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		if res.Passed {
			t.Fatalf("expected fail on 0.08 > 0.01, got pass: %s", res.Message)
		}
		if !strings.Contains(res.Message, "exceeds maxValue") {
			t.Fatalf("unexpected fail message: %s", res.Message)
		}
	})

	t.Run("prometheus empty vector fails cleanly", func(t *testing.T) {
		promBodyOverride = `{"status":"success","data":{"resultType":"vector","result":[]}}`
		defer func() { promBodyOverride = "" }()

		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		if res.Passed || !strings.Contains(res.Message, "empty vector") {
			t.Fatalf("expected empty vector failure, got: %+v", res)
		}
	})

	t.Run("http probe unexpected status fails", func(t *testing.T) {
		httpStatus = http.StatusServiceUnavailable
		defer func() { httpStatus = http.StatusOK }()

		res, err := analyzer.Evaluate(context.Background(), rollout)
		if err != nil {
			t.Fatalf("Evaluate error: %v", err)
		}
		if res.Passed || !strings.Contains(res.Message, "status 503") {
			t.Fatalf("expected status 503 failure, got: %+v", res)
		}
	})
}
