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
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/template"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/metrics"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

// tracer emits SLO analysis spans. It is a no-op unless the manager configures OpenTelemetry.
var tracer = otel.Tracer("github.com/Kayd-06/rolloutguard/internal/analysis")

func resultLabel(res Result) string {
	switch {
	case res.Pending:
		return "pending"
	case res.Inconclusive:
		return "inconclusive"
	case res.Passed:
		return "passed"
	default:
		return "failed"
	}
}

const (
	defaultHTTPTimeout       = 5 * time.Second
	defaultPrometheusTimeout = 10 * time.Second
	maxResponseBodyBytes     = 1 << 20 // 1 MiB
)

var errEmptyPrometheusVector = errors.New("prometheus query returned empty vector")

// Result represents the outcome of evaluating SLO gates for a CanaryRollout step.
type Result struct {
	Passed       bool
	Inconclusive bool
	// Pending is true when an asynchronous check (for example a Kubernetes Job analysis) is still
	// running. A pending result is neither a pass nor a failure and must not count against
	// failure or inconclusive limits.
	Pending bool
	Message string
	// JobName is the analysis Job evaluated by the job provider (empty for other providers).
	JobName string
	// Statistical holds statistical canary analysis details when the evaluated MetricTemplate
	// sets spec.statistical (nil otherwise).
	Statistical *StatisticalResult
	// Score holds the weighted multi-metric score when the evaluated analysis configuration
	// sets scoring (nil otherwise).
	Score *ScoreResult
	// Schedule is set when the evaluation uses per-metric intervals or failure limits.
	Schedule *ScheduleResult
}

// TemplateVars holds values substituted into MetricTemplate queries and URLs.
type TemplateVars struct {
	Namespace        string
	RolloutName      string
	TargetDeployment string
	CanaryDeployment string
	StableImage      string
	CanaryImage      string

	// Rollout is an alias of RolloutName, available as {{.Rollout}} in Job analysis args and env.
	Rollout string
	// CanaryService is the canary backend Service name ({{.CanaryService}}).
	CanaryService string
	// StableService is the stable backend Service name ({{.StableService}}).
	StableService string
	// StepIndex is the zero-based index of the rollout step being analyzed ({{.StepIndex}}).
	StepIndex int32

	// rollout carries the CanaryRollout being evaluated for providers that create Kubernetes objects.
	rollout *rolloutv1alpha1.CanaryRollout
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
func (a *TemplateAnalyzer) Evaluate(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) (res Result, err error) {
	if rollout == nil || rollout.Spec.Analysis == nil || len(rollout.Spec.Analysis.Templates) == 0 {
		return Result{
			Passed:  true,
			Message: "no analysis templates configured",
		}, nil
	}

	ctx, span := tracer.Start(ctx, "analysis.Evaluate", trace.WithAttributes(
		attribute.String("rollout.namespace", rollout.Namespace),
		attribute.String("rollout.name", rollout.Name),
		attribute.Int("analysis.template_count", len(rollout.Spec.Analysis.Templates)),
	))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			span.SetAttributes(attribute.String("analysis.result", "error"))
		} else {
			span.SetAttributes(attribute.String("analysis.result", resultLabel(res)))
		}
		span.End()
	}()

	if rollout.Spec.Analysis.Scoring != nil {
		return a.evaluateScored(ctx, rollout)
	}

	vars := BuildTemplateVars(rollout)
	summaries := make([]string, 0, len(rollout.Spec.Analysis.Templates))
	pending := make([]string, 0)
	var statistical *StatisticalResult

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

		res := a.evaluateTemplate(ctx, &tmpl, jobTemplateVars(vars, rollout))
		if res.Pending {
			pending = append(pending, fmt.Sprintf("template %s (%s): %s", tmpl.Name, tmpl.Spec.Provider, res.Message))
			continue
		}
		if !res.Passed {
			return Result{
				Passed:       false,
				Inconclusive: res.Inconclusive,
				Message:      fmt.Sprintf("template %s (%s): %s", tmpl.Name, tmpl.Spec.Provider, res.Message),
				Statistical:  res.Statistical,
			}, nil
		}
		if res.Statistical != nil {
			statistical = res.Statistical
		}
		summaries = append(summaries, fmt.Sprintf("%s=%s", tmpl.Name, res.Message))
	}

	if len(pending) > 0 {
		return Result{
			Pending:     true,
			Message:     strings.Join(pending, "; "),
			Statistical: statistical,
		}, nil
	}

	return Result{
		Passed:      true,
		Message:     fmt.Sprintf("all %d templates passed (%s)", len(summaries), strings.Join(summaries, "; ")),
		Statistical: statistical,
	}, nil
}

func (a *TemplateAnalyzer) evaluateTemplate(
	ctx context.Context,
	tmpl *rolloutv1alpha1.MetricTemplate,
	vars TemplateVars,
) Result {
	start := time.Now()
	provider := string(tmpl.Spec.Provider)
	ctx, span := tracer.Start(ctx, "analysis.EvaluateTemplate", trace.WithAttributes(
		attribute.String("analysis.template", tmpl.Name),
		attribute.String("analysis.provider", provider),
	))
	defer span.End()

	var res Result
	var metricResult string

	switch tmpl.Spec.Provider {
	case rolloutv1alpha1.MetricProviderPrometheus:
		res, metricResult = a.evaluatePrometheus(ctx, tmpl, vars)
	case rolloutv1alpha1.MetricProviderHTTP:
		res, metricResult = a.evaluateHTTP(ctx, tmpl, vars)
	case rolloutv1alpha1.MetricProviderJob:
		res, metricResult = a.evaluateJob(ctx, tmpl, vars)
		if res.JobName != "" {
			span.SetAttributes(attribute.String("analysis.job_name", res.JobName))
		}
	default:
		res = Result{Passed: false, Message: fmt.Sprintf("unsupported provider %q", tmpl.Spec.Provider)}
		metricResult = "error"
	}

	metrics.RecordAnalysis(provider, metricResult, time.Since(start))
	span.SetAttributes(attribute.String("analysis.result", metricResult))
	if metricResult == "error" {
		span.SetStatus(codes.Error, res.Message)
	}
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
	if tmpl.Spec.Statistical != nil {
		return a.evaluatePrometheusStatistical(ctx, tmpl, vars)
	}

	canaryVal, err := a.queryPrometheus(ctx, tmpl.Spec.Prometheus.Address, tmpl.Spec.Prometheus.Query, vars)
	if err != nil {
		if errors.Is(err, errEmptyPrometheusVector) {
			return Result{Passed: false, Inconclusive: true, Message: err.Error()}, "inconclusive"
		}
		return Result{Passed: false, Message: err.Error()}, "error"
	}

	ok, msg, err := CheckThresholds(canaryVal, tmpl.Spec.SuccessCondition)
	if err != nil {
		return Result{Passed: false, Message: err.Error()}, "error"
	}
	if !ok {
		return Result{Passed: false, Message: msg}, "failed"
	}

	if strings.TrimSpace(tmpl.Spec.Prometheus.BaselineQuery) != "" {
		baselineVal, err := a.queryPrometheus(ctx, tmpl.Spec.Prometheus.Address, tmpl.Spec.Prometheus.BaselineQuery, vars)
		if err != nil {
			if errors.Is(err, errEmptyPrometheusVector) {
				return Result{Passed: false, Inconclusive: true, Message: fmt.Sprintf("baseline %s", err.Error())}, "inconclusive"
			}
			return Result{Passed: false, Message: fmt.Sprintf("baseline query: %v", err)}, "error"
		}

		baseOK, baseMsg, err := CheckBaselineComparison(canaryVal, baselineVal, tmpl.Spec.SuccessCondition)
		if err != nil {
			return Result{Passed: false, Message: err.Error()}, "error"
		}
		if !baseOK {
			return Result{Passed: false, Message: baseMsg}, "failed"
		}
		return Result{Passed: true, Message: baseMsg}, "passed"
	}

	return Result{Passed: true, Message: msg}, "passed"
}

func (a *TemplateAnalyzer) queryPrometheus(
	ctx context.Context,
	address string,
	rawQuery string,
	vars TemplateVars,
) (float64, error) {
	renderedQuery, err := RenderTemplate(rawQuery, vars)
	if err != nil {
		return 0, fmt.Errorf("render query template: %w", err)
	}

	baseAddr := strings.TrimRight(address, "/")
	endpoint, err := url.Parse(baseAddr + "/api/v1/query")
	if err != nil {
		return 0, fmt.Errorf("invalid prometheus address %q: %w", baseAddr, err)
	}
	q := endpoint.Query()
	q.Set("query", strings.TrimSpace(renderedQuery))
	endpoint.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return 0, fmt.Errorf("build prometheus request: %w", err)
	}

	resp, err := a.httpClient().Do(req)
	if err != nil {
		return 0, fmt.Errorf("prometheus request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return 0, fmt.Errorf("read prometheus response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("prometheus returned HTTP %d", resp.StatusCode)
	}

	return parsePrometheusValue(body)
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
			return 0, errEmptyPrometheusVector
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
	stableSvc, canarySvc := traffic.ResolveServiceNames(rollout)
	return TemplateVars{
		Namespace:        rollout.Namespace,
		RolloutName:      rollout.Name,
		Rollout:          rollout.Name,
		StableService:    stableSvc,
		CanaryService:    canarySvc,
		StepIndex:        rollout.Status.CurrentStepIndex,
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
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return false, "", fmt.Errorf("metric value must be finite")
	}
	if cond == nil {
		return true, fmt.Sprintf("value=%.4g", val), nil
	}
	if cond.MaxValue != nil {
		maxVal, err := parseFiniteFloat(*cond.MaxValue, "maxValue")
		if err != nil {
			return false, "", err
		}
		if val > maxVal {
			return false, fmt.Sprintf("value %.4g exceeds maxValue %.4g", val, maxVal), nil
		}
	}
	if cond.MinValue != nil {
		minVal, err := parseFiniteFloat(*cond.MinValue, "minValue")
		if err != nil {
			return false, "", err
		}
		if val < minVal {
			return false, fmt.Sprintf("value %.4g below minValue %.4g", val, minVal), nil
		}
	}
	return true, fmt.Sprintf("value=%.4g", val), nil
}

// CheckBaselineComparison validates canaryVal relative to baselineVal using optional MaxDelta and MaxRatio bounds.
func CheckBaselineComparison(canaryVal, baselineVal float64, cond *rolloutv1alpha1.SuccessConditionSpec) (bool, string, error) {
	if math.IsNaN(canaryVal) || math.IsInf(canaryVal, 0) || math.IsNaN(baselineVal) || math.IsInf(baselineVal, 0) {
		return false, "", fmt.Errorf("canary and baseline values must be finite")
	}
	delta := canaryVal - baselineVal
	if cond == nil {
		return true, fmt.Sprintf("canary=%.4g baseline=%.4g delta=%.4g", canaryVal, baselineVal, delta), nil
	}
	if cond.MaxDelta != nil {
		maxDelta, err := parseFiniteFloat(*cond.MaxDelta, "maxDelta")
		if err != nil {
			return false, "", err
		}
		if delta > maxDelta {
			return false, fmt.Sprintf("canary %.4g vs baseline %.4g: delta %.4g exceeds maxDelta %.4g",
				canaryVal, baselineVal, delta, maxDelta), nil
		}
	}
	if cond.MaxRatio != nil {
		maxRatio, err := parseFiniteFloat(*cond.MaxRatio, "maxRatio")
		if err != nil {
			return false, "", err
		}
		if maxRatio <= 0 {
			return false, "", fmt.Errorf("invalid maxRatio %q: must be greater than 0", *cond.MaxRatio)
		}
		if baselineVal < 0 {
			return false, "", fmt.Errorf("cannot evaluate maxRatio with negative baseline value %.4g", baselineVal)
		}
		limit := baselineVal * maxRatio
		if canaryVal > limit {
			return false, fmt.Sprintf("canary %.4g vs baseline %.4g: exceeds maxRatio %.4g (limit %.4g)",
				canaryVal, baselineVal, maxRatio, limit), nil
		}
	}
	return true, fmt.Sprintf("canary=%.4g baseline=%.4g delta=%.4g", canaryVal, baselineVal, delta), nil
}

func parseFiniteFloat(raw, fieldName string) (float64, error) {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", fieldName, raw, err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("invalid %s %q: must be finite", fieldName, raw)
	}
	return v, nil
}

func (a *TemplateAnalyzer) httpClient() *http.Client {
	if a.HTTPClient != nil {
		return a.HTTPClient
	}
	return &http.Client{Timeout: defaultPrometheusTimeout}
}
