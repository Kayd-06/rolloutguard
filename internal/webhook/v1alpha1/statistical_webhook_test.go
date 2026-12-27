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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func TestMetricTemplateStatisticalValidation(t *testing.T) {
	t.Parallel()
	v := &MetricTemplateCustomValidator{}
	ctx := context.Background()

	base := func() *rolloutv1alpha1.MetricTemplate {
		return &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "latency-stats", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderPrometheus,
				Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
					Address: "http://prometheus.monitoring.svc:9090", Query: "canary_latency", BaselineQuery: "stable_latency",
				},
				Statistical: &rolloutv1alpha1.StatisticalConfig{Method: rolloutv1alpha1.StatisticalMethodWelchT},
			},
		}
	}
	if _, err := v.ValidateCreate(ctx, base()); err != nil {
		t.Fatalf("statistical template with baselineQuery and no maxDelta/maxRatio should pass, got: %v", err)
	}

	tests := []struct {
		name    string
		mutate  func(*rolloutv1alpha1.MetricTemplate)
		wantSub string
	}{
		{"missing baseline", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Prometheus.BaselineQuery = "" }, "statistical requires"},
		{"alpha too large", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Statistical.Alpha = strPtrWebhook("0.75") }, "alpha must be in (0, 0.5]"},
		{"negative effect", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Statistical.MinEffectSize = strPtrWebhook("-1") }, "minEffectSize must be >= 0"},
		{"bad window", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Statistical.RangeWindow = "five minutes" }, "positive Go duration"},
		{"bad direction", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Statistical.Direction = "sideways" }, "direction"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := base()
			tc.mutate(m)
			_, err := v.ValidateCreate(ctx, m)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSub, err)
			}
		})
	}
}
