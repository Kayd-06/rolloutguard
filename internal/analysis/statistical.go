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
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis/stats"
)

// Defaults for statistical canary analysis when the MetricTemplate leaves fields unset.
const (
	defaultStatisticalRangeWindow = 5 * time.Minute
	defaultStatisticalRangeStep   = 15 * time.Second
	maxRangePoints                = 11000 // Prometheus caps query_range at 11,000 points per series.
)

// maxRangeResponseBodyBytes bounds query_range responses, which are larger than instant queries.
const maxRangeResponseBodyBytes = 16 << 20 // 16 MiB

// StatisticalResult carries statistical canary analysis details for one MetricTemplate evaluation.
type StatisticalResult struct {
	Template        string
	Method          string
	Direction       string
	Verdict         string
	PValue          float64
	EffectSize      float64
	BaselineSamples int
	CanarySamples   int
}

// Summary formats the result as "mannWhitneyU Pass: p=0.0012, effect=0.84, n=20/20".
func (s *StatisticalResult) Summary() string {
	if s == nil {
		return ""
	}
	return fmt.Sprintf("%s %s: p=%s, effect=%s, n=%d/%d",
		s.Method, s.Verdict, FormatStat(s.PValue), FormatStat(s.EffectSize), s.BaselineSamples, s.CanarySamples)
}

// FormatStat formats a p-value or effect size compactly with up to 4 significant digits.
func FormatStat(v float64) string {
	return strconv.FormatFloat(v, 'g', 4, 64)
}

type prometheusMatrixSeries struct {
	Metric map[string]string `json:"metric"`
	Values [][]any           `json:"values"`
}

// queryPrometheusRange runs /api/v1/query_range over [end-window, end] and returns every finite
// sample value across all returned series.
func (a *TemplateAnalyzer) queryPrometheusRange(
	ctx context.Context,
	address, rawQuery string,
	vars TemplateVars,
	window, step time.Duration,
	end time.Time,
) ([]float64, error) {
	renderedQuery, err := RenderTemplate(rawQuery, vars)
	if err != nil {
		return nil, fmt.Errorf("render query template: %w", err)
	}
	if step <= 0 || window <= 0 {
		return nil, fmt.Errorf("rangeWindow and rangeStep must be positive")
	}
	if window/step > maxRangePoints {
		return nil, fmt.Errorf("rangeWindow %s with rangeStep %s exceeds %d points per series", window, step, maxRangePoints)
	}

	baseAddr := strings.TrimRight(address, "/")
	endpoint, err := url.Parse(baseAddr + "/api/v1/query_range")
	if err != nil {
		return nil, fmt.Errorf("invalid prometheus address %q: %w", baseAddr, err)
	}
	q := endpoint.Query()
	q.Set("query", strings.TrimSpace(renderedQuery))
	q.Set("start", formatPrometheusTime(end.Add(-window)))
	q.Set("end", formatPrometheusTime(end))
	q.Set("step", strconv.FormatFloat(step.Seconds(), 'f', -1, 64))
	endpoint.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build prometheus request: %w", err)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("prometheus request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRangeResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("read prometheus response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("prometheus returned HTTP %d", resp.StatusCode)
	}
	return parsePrometheusMatrix(body)
}

func formatPrometheusTime(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixNano())/1e9, 'f', 3, 64)
}

// parsePrometheusMatrix extracts all finite float samples from a query_range matrix response.
// Non-finite values (NaN, +/-Inf) are dropped.
func parsePrometheusMatrix(body []byte) ([]float64, error) {
	var parsed prometheusQueryResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode prometheus JSON: %w", err)
	}
	if parsed.Status != "success" {
		return nil, fmt.Errorf("prometheus query error (%s): %s", parsed.ErrorType, parsed.Error)
	}
	if parsed.Data.ResultType != "matrix" {
		return nil, fmt.Errorf("unsupported prometheus resultType %q for query_range", parsed.Data.ResultType)
	}
	var series []prometheusMatrixSeries
	if err := json.Unmarshal(parsed.Data.Result, &series); err != nil {
		return nil, fmt.Errorf("decode matrix result: %w", err)
	}
	out := make([]float64, 0)
	for _, s := range series {
		for _, pair := range s.Values {
			if len(pair) < 2 {
				return nil, fmt.Errorf("malformed prometheus sample value")
			}
			raw, ok := pair[1].(string)
			if !ok {
				return nil, fmt.Errorf("unexpected prometheus value type %T", pair[1])
			}
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return nil, fmt.Errorf("parse prometheus float %q: %w", raw, err)
			}
			if math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			out = append(out, v)
		}
	}
	return out, nil
}

func parsePositiveDuration(raw, fallback string, field string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		raw = fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", field, raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("invalid %s %q: must be positive", field, raw)
	}
	return d, nil
}

func statisticalConfig(cfg *rolloutv1alpha1.StatisticalConfig) (stats.Config, time.Duration, time.Duration, error) {
	out := stats.Config{
		Method:    stats.Method(cfg.Method),
		Direction: stats.Direction(cfg.Direction),
	}
	if cfg.Alpha != nil && strings.TrimSpace(*cfg.Alpha) != "" {
		v, err := parseFiniteFloat(*cfg.Alpha, "statistical.alpha")
		if err != nil {
			return out, 0, 0, err
		}
		out.Alpha = v
	}
	if cfg.MinSamples < 0 {
		return out, 0, 0, fmt.Errorf("invalid statistical.minSamples %d", cfg.MinSamples)
	}
	out.MinSamples = int(cfg.MinSamples)
	if cfg.MinEffectSize != nil && strings.TrimSpace(*cfg.MinEffectSize) != "" {
		v, err := parseFiniteFloat(*cfg.MinEffectSize, "statistical.minEffectSize")
		if err != nil {
			return out, 0, 0, err
		}
		out.MinEffectSize = v
	}
	window, err := parsePositiveDuration(cfg.RangeWindow, defaultStatisticalRangeWindow.String(), "statistical.rangeWindow")
	if err != nil {
		return out, 0, 0, err
	}
	step, err := parsePositiveDuration(cfg.RangeStep, defaultStatisticalRangeStep.String(), "statistical.rangeStep")
	if err != nil {
		return out, 0, 0, err
	}
	return out, window, step, nil
}

// evaluatePrometheusStatistical compares query_range distributions of the canary and baseline queries.
func (a *TemplateAnalyzer) evaluatePrometheusStatistical(
	ctx context.Context,
	tmpl *rolloutv1alpha1.MetricTemplate,
	vars TemplateVars,
) (Result, string) {
	prom := tmpl.Spec.Prometheus
	if strings.TrimSpace(prom.BaselineQuery) == "" {
		return Result{Passed: false, Message: "statistical analysis requires prometheus.baselineQuery"}, "error"
	}
	cfg, window, step, err := statisticalConfig(tmpl.Spec.Statistical)
	if err != nil {
		return Result{Passed: false, Message: err.Error()}, "error"
	}

	end := time.Now()
	canary, err := a.queryPrometheusRange(ctx, prom.Address, prom.Query, vars, window, step, end)
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("canary query_range: %v", err)}, "error"
	}
	baseline, err := a.queryPrometheusRange(ctx, prom.Address, prom.BaselineQuery, vars, window, step, end)
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("baseline query_range: %v", err)}, "error"
	}

	sr, err := stats.Evaluate(baseline, canary, cfg)
	if err != nil {
		return Result{Passed: false, Message: err.Error()}, "error"
	}
	detail := &StatisticalResult{
		Template:        tmpl.Name,
		Method:          string(sr.Method),
		Direction:       string(sr.Direction),
		Verdict:         string(sr.Verdict),
		PValue:          sr.PValue,
		EffectSize:      sr.EffectSize,
		BaselineSamples: sr.BaselineSamples,
		CanarySamples:   sr.CanarySamples,
	}
	msg := "statistical " + sr.Reason
	switch sr.Verdict {
	case stats.VerdictInconclusive:
		return Result{Passed: false, Inconclusive: true, Message: msg, Statistical: detail}, "inconclusive"
	case stats.VerdictFail:
		return Result{Passed: false, Message: msg, Statistical: detail}, "failed"
	default:
		return Result{Passed: true, Message: msg, Statistical: detail}, "passed"
	}
}
