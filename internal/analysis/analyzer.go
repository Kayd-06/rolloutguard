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

// Package analysis evaluates MetricTemplate SLO gates against Prometheus and HTTP endpoints.
package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/template"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/metrics"
)

const (
	defaultHTTPTimeout       = 5 * time.Second
	defaultPrometheusTimeout = 10 * time.Second
	maxResponseBodyBytes     = 1 << 20 // 1 MiB
)

// Result represents the outcome of evaluating SLO gates for a CanaryRollout step.
type Result struct {
	Passed  bool
	Message string
}

// TemplateVars holds values substituted into MetricTemplate queries and URLs.
type TemplateVars struct {
	Namespace        string
	RolloutName      string
	TargetDeployment string
	CanaryDeployment string
	StableImage      string
	CanaryImage      string
}

// TemplateAnalyzer evaluates MetricTemplate resources referenced by a CanaryRollout.
type TemplateAnalyzer struct {
	Client     client.Client
	HTTPClient *http.Client
}

// NewTemplateAnalyzer constructs a TemplateAnalyzer using the given Kubernetes client.
func NewTemplateAnalyzer(c client.Client) *TemplateAnalyzer {
	return &TemplateAnalyzer{
		Client:     c,
		HTTPClient: &http.Client{Timeout: defaultPrometheusTimeout},
	}
}

// Evaluate loads and evaluates every MetricTemplate referenced by rollout.Spec.Analysis.Templates.
// When no templates are configured, it passes immediately.
func (a *TemplateAnalyzer) Evaluate(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) (Result, error) {
	if rollout == nil || rollout.Spec.Analysis == nil || len(rollout.Spec.Analysis.Templates) == 0 {
		return Result{
			Passed:  true,
			Message: "no analysis templates configured",
		}, nil
	}

	vars := BuildTemplateVars(rollout)
	summaries := make([]string, 0, len(rollout.Spec.Analysis.Templates))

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

		res := a.evaluateTemplate(ctx, &tmpl, vars)
		if !res.Passed {
			return Result{
				Passed:  false,
				Message: fmt.Sprintf("template %s (%s): %s", tmpl.Name, tmpl.Spec.Provider, res.Message),
			}, nil
		}
		summaries = append(summaries, fmt.Sprintf("%s=%s", tmpl.Name, res.Message))
	}

	return Result{
		Passed:  true,
		Message: fmt.Sprintf("all %d templates passed (%s)", len(summaries), strings.Join(summaries, "; ")),
	}, nil
}

func (a *TemplateAnalyzer) evaluateTemplate(
	ctx context.Context,
	tmpl *rolloutv1alpha1.MetricTemplate,
	vars TemplateVars,
) Result {
	start := time.Now()
	provider := string(tmpl.Spec.Provider)

	var res Result
	var metricResult string

	switch tmpl.Spec.Provider {
	case rolloutv1alpha1.MetricProviderPrometheus:
		res, metricResult = a.evaluatePrometheus(ctx, tmpl, vars)
	case rolloutv1alpha1.MetricProviderHTTP:
		res, metricResult = a.evaluateHTTP(ctx, tmpl, vars)
	default:
		res = Result{Passed: false, Message: fmt.Sprintf("unsupported provider %q", tmpl.Spec.Provider)}
		metricResult = "error"
	}

	metrics.RecordAnalysis(provider, metricResult, time.Since(start))
	return res
}

type prometheusQueryResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType,omitempty"`
	Error     string `json:"error,omitempty"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

type prometheusVectorSample struct {
	Metric map[string]string `json:"metric"`
	Value  []any             `json:"value"`
}

func (a *TemplateAnalyzer) evaluatePrometheus(
	ctx context.Context,
	tmpl *rolloutv1alpha1.MetricTemplate,
	vars TemplateVars,
) (Result, string) {
	if tmpl.Spec.Prometheus == nil {
		return Result{Passed: false, Message: "prometheus provider spec is nil"}, "error"
	}

	renderedQuery, err := RenderTemplate(tmpl.Spec.Prometheus.Query, vars)
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("render query template: %v", err)}, "error"
	}

	baseAddr := strings.TrimRight(tmpl.Spec.Prometheus.Address, "/")
	endpoint, err := url.Parse(baseAddr + "/api/v1/query")
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("invalid prometheus address %q: %v", baseAddr, err)}, "error"
	}
	q := endpoint.Query()
	q.Set("query", strings.TrimSpace(renderedQuery))
	endpoint.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("build prometheus request: %v", err)}, "error"
	}

	resp, err := a.httpClient().Do(req)
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("prometheus request failed: %v", err)}, "error"
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("read prometheus response: %v", err)}, "error"
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Result{Passed: false, Message: fmt.Sprintf("prometheus returned HTTP %d", resp.StatusCode)}, "error"
	}

	val, err := parsePrometheusValue(body)
	if err != nil {
		return Result{Passed: false, Message: err.Error()}, "error"
	}

	ok, msg, err := CheckThresholds(val, tmpl.Spec.SuccessCondition)
	if err != nil {
		return Result{Passed: false, Message: err.Error()}, "error"
	}
	if !ok {
		return Result{Passed: false, Message: msg}, "failed"
	}
	return Result{Passed: true, Message: msg}, "passed"
}

func parsePrometheusValue(body []byte) (float64, error) {
	var parsed prometheusQueryResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return 0, fmt.Errorf("decode prometheus JSON: %w", err)
	}
	if parsed.Status != "success" {
		return 0, fmt.Errorf("prometheus query error (%s): %s", parsed.ErrorType, parsed.Error)
	}

	switch parsed.Data.ResultType {
	case "scalar":
		var pair []any
		if err := json.Unmarshal(parsed.Data.Result, &pair); err != nil {
			return 0, fmt.Errorf("decode scalar result: %w", err)
		}
		return extractPrometheusFloat(pair)
	case "vector":
		var samples []prometheusVectorSample
		if err := json.Unmarshal(parsed.Data.Result, &samples); err != nil {
			return 0, fmt.Errorf("decode vector result: %w", err)
		}
		if len(samples) == 0 {
			return 0, fmt.Errorf("prometheus query returned empty vector")
		}
		return extractPrometheusFloat(samples[0].Value)
	default:
		return 0, fmt.Errorf("unsupported prometheus resultType %q", parsed.Data.ResultType)
	}
}

func extractPrometheusFloat(pair []any) (float64, error) {
	if len(pair) < 2 {
		return 0, fmt.Errorf("malformed prometheus sample value")
	}
	raw, ok := pair[1].(string)
	if !ok {
		return 0, fmt.Errorf("unexpected prometheus value type %T", pair[1])
	}
	val, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("parse prometheus float %q: %w", raw, err)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("prometheus returned non-finite value %q", raw)
	}
	return val, nil
}

func (a *TemplateAnalyzer) evaluateHTTP(
	ctx context.Context,
	tmpl *rolloutv1alpha1.MetricTemplate,
	vars TemplateVars,
) (Result, string) {
	if tmpl.Spec.HTTP == nil {
		return Result{Passed: false, Message: "http provider spec is nil"}, "error"
	}

	renderedURL, err := RenderTemplate(tmpl.Spec.HTTP.URL, vars)
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("render URL template: %v", err)}, "error"
	}

	method := tmpl.Spec.HTTP.Method
	if method == "" {
		method = http.MethodGet
	}
	expectedStatus := tmpl.Spec.HTTP.ExpectedStatus
	if expectedStatus == 0 {
		expectedStatus = http.StatusOK
	}
	timeout := defaultHTTPTimeout
	if tmpl.Spec.HTTP.Timeout != nil && tmpl.Spec.HTTP.Timeout.Duration > 0 {
		timeout = tmpl.Spec.HTTP.Timeout.Duration
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, renderedURL, nil)
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("build HTTP request: %v", err)}, "error"
	}

	start := time.Now()
	resp, err := a.httpClient().Do(req)
	latencyMs := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("HTTP probe failed: %v", err)}, "error"
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != int(expectedStatus) {
		return Result{
			Passed:  false,
			Message: fmt.Sprintf("HTTP %s returned status %d, want %d", method, resp.StatusCode, expectedStatus),
		}, "failed"
	}

	if tmpl.Spec.SuccessCondition != nil {
		ok, msg, err := CheckThresholds(latencyMs, tmpl.Spec.SuccessCondition)
		if err != nil {
			return Result{Passed: false, Message: err.Error()}, "error"
		}
		if !ok {
			return Result{Passed: false, Message: fmt.Sprintf("latency_ms %s", msg)}, "failed"
		}
		return Result{Passed: true, Message: fmt.Sprintf("status=%d latency_ms=%.2f", resp.StatusCode, latencyMs)}, "passed"
	}

	return Result{Passed: true, Message: fmt.Sprintf("status=%d latency_ms=%.2f", resp.StatusCode, latencyMs)}, "passed"
}

// BuildTemplateVars constructs template substitution variables from a CanaryRollout.
func BuildTemplateVars(rollout *rolloutv1alpha1.CanaryRollout) TemplateVars {
	return TemplateVars{
		Namespace:        rollout.Namespace,
		RolloutName:      rollout.Name,
		TargetDeployment: rollout.Spec.TargetRef.Name,
		CanaryDeployment: rollout.Name + "-canary",
		StableImage:      rollout.Status.StableImage,
		CanaryImage:      rollout.Spec.CanaryImage,
	}
}

// RenderTemplate renders a Go text/template string with TemplateVars using strict missing-key checking.
func RenderTemplate(raw string, vars TemplateVars) (string, error) {
	t, err := template.New("metric").Option("missingkey=error").Parse(raw)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, vars); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// CheckThresholds validates val against optional inclusive MinValue and MaxValue bounds.
func CheckThresholds(val float64, cond *rolloutv1alpha1.SuccessConditionSpec) (bool, string, error) {
	if cond == nil {
		return true, fmt.Sprintf("value=%.4g", val), nil
	}
	if cond.MaxValue != nil {
		maxVal, err := strconv.ParseFloat(*cond.MaxValue, 64)
		if err != nil {
			return false, "", fmt.Errorf("invalid maxValue %q: %w", *cond.MaxValue, err)
		}
		if val > maxVal {
			return false, fmt.Sprintf("value %.4g exceeds maxValue %.4g", val, maxVal), nil
		}
	}
	if cond.MinValue != nil {
		minVal, err := strconv.ParseFloat(*cond.MinValue, 64)
		if err != nil {
			return false, "", fmt.Errorf("invalid minValue %q: %w", *cond.MinValue, err)
		}
		if val < minVal {
			return false, fmt.Sprintf("value %.4g below minValue %.4g", val, minVal), nil
		}
	}
	return true, fmt.Sprintf("value=%.4g", val), nil
}

func (a *TemplateAnalyzer) httpClient() *http.Client {
	if a.HTTPClient != nil {
		return a.HTTPClient
	}
	return &http.Client{Timeout: defaultPrometheusTimeout}
}
