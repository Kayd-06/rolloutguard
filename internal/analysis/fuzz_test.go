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
	"math"
	"testing"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func FuzzRenderTemplate(f *testing.F) {
	f.Add(`sum(rate(http_requests_total{namespace="{{.Namespace}}",deployment="{{.CanaryDeployment}}"}[1m]))`, "default", "demo-canary")
	f.Add(`http://{{.CanaryDeployment}}.{{.Namespace}}.svc/healthz`, "prod", "api-canary")
	f.Add(`{{.MissingField}}`, "ns", "dep")
	f.Add(`{{if .Namespace}}ok{{end}}`, "", "")
	f.Add(`{{{{broken`, "ns", "dep")

	f.Fuzz(func(_ *testing.T, raw, ns, canaryDep string) {
		vars := TemplateVars{
			Namespace:        ns,
			RolloutName:      "rollout",
			TargetDeployment: "stable",
			CanaryDeployment: canaryDep,
			StableImage:      "app:v1",
			CanaryImage:      "app:v2",
		}
		_, _ = RenderTemplate(raw, vars)
	})
}

func FuzzParsePrometheusValue(f *testing.F) {
	f.Add([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.042"]}]}}`))
	f.Add([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1700000000,"1.5"]}}`))
	f.Add([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	f.Add([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"value":[1700000000,"NaN"]}]}}`))
	f.Add([]byte(`{"status":"error","errorType":"bad_data","error":"parse error"}`))
	f.Add([]byte(`not-json`))

	f.Fuzz(func(t *testing.T, body []byte) {
		val, err := parsePrometheusValue(body)
		if err == nil && (math.IsNaN(val) || math.IsInf(val, 0)) {
			t.Fatalf("parsePrometheusValue returned non-finite value %v without error", val)
		}
	})
}

func FuzzCheckThresholdsAndBaseline(f *testing.F) {
	f.Add(0.02, 0.01, "0.05", "0.0", "0.02", "1.25")
	f.Add(150.0, 100.0, "200", "", "50", "1.5")
	f.Add(0.0, 0.0, "", "", "0", "1.0")
	f.Add(-1.0, -2.0, "NaN", "Inf", "bad", "-1")

	f.Fuzz(func(_ *testing.T, canary, baseline float64, maxVal, minVal, maxDelta, maxRatio string) {
		cond := &rolloutv1alpha1.SuccessConditionSpec{}
		if maxVal != "" {
			cond.MaxValue = &maxVal
		}
		if minVal != "" {
			cond.MinValue = &minVal
		}
		if maxDelta != "" {
			cond.MaxDelta = &maxDelta
		}
		if maxRatio != "" {
			cond.MaxRatio = &maxRatio
		}
		_, _, _ = CheckThresholds(canary, cond)
		_, _, _ = CheckBaselineComparison(canary, baseline, cond)
	})
}
