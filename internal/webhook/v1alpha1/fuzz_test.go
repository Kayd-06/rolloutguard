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

package v1alpha1

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func FuzzCanaryRolloutWebhook(f *testing.F) {
	f.Add("demo-app", "demo:v2", int32(20), int32(100), int32(3), int32(2), false, false)
	f.Add("", "", int32(-5), int32(120), int32(-1), int32(-2), true, true)
	f.Add("orders", "orders:v3", int32(80), int32(20), int32(0), int32(0), false, true)

	f.Fuzz(func(t *testing.T, target, image string, w1, w2, failLimit, incLimit int32, paused, abort bool) {
		obj := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "fuzz-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: target},
				CanaryImage: image,
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: w1},
					{SetWeight: w2},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					Templates:         []rolloutv1alpha1.MetricTemplateRef{{Name: "slo"}},
					FailureLimit:      failLimit,
					InconclusiveLimit: incLimit,
				},
				Paused: paused,
				Abort:  abort,
			},
		}

		defaulter := &CanaryRolloutCustomDefaulter{}
		if err := defaulter.Default(context.Background(), obj); err != nil {
			t.Fatalf("Default returned unexpected error: %v", err)
		}

		validator := &CanaryRolloutCustomValidator{}
		_, _ = validator.ValidateCreate(context.Background(), obj)
	})
}

func FuzzMetricTemplateWebhook(f *testing.F) {
	f.Add("prometheus", "http://prometheus:9090", "up", "up_baseline", "", int32(200), "0.05", "0.0", "0.02", "1.25")
	f.Add("http", "", "", "", "http://{{.CanaryDeployment}}.{{.Namespace}}.svc/healthz", int32(200), "250", "", "", "")
	f.Add("unknown", "ftp://bad", "", "", "://invalid", int32(999), "NaN", "Inf", "-inf", "0")

	f.Fuzz(func(t *testing.T, provider, addr, query, baselineQuery, httpURL string, status int32, maxVal, minVal, maxDelta, maxRatio string) {
		obj := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "fuzz-mt", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProvider(provider),
				Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
					Address:       addr,
					Query:         query,
					BaselineQuery: baselineQuery,
				},
				HTTP: &rolloutv1alpha1.HTTPProviderSpec{
					URL:            httpURL,
					ExpectedStatus: status,
				},
				SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{},
			},
		}
		if maxVal != "" {
			obj.Spec.SuccessCondition.MaxValue = &maxVal
		}
		if minVal != "" {
			obj.Spec.SuccessCondition.MinValue = &minVal
		}
		if maxDelta != "" {
			obj.Spec.SuccessCondition.MaxDelta = &maxDelta
		}
		if maxRatio != "" {
			obj.Spec.SuccessCondition.MaxRatio = &maxRatio
		}

		defaulter := &MetricTemplateCustomDefaulter{}
		if err := defaulter.Default(context.Background(), obj); err != nil {
			t.Fatalf("Default returned unexpected error: %v", err)
		}

		validator := &MetricTemplateCustomValidator{}
		_, _ = validator.ValidateCreate(context.Background(), obj)
	})
}
