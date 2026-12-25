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

func strPtrWebhook(s string) *string { return &s }

func TestMetricTemplateBaselineValidation(t *testing.T) {
	t.Parallel()

	v := &MetricTemplateCustomValidator{}
	ctx := context.Background()

	validDelta := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "delta-ok", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address:       "http://prometheus.monitoring.svc:9090",
				Query:         "canary_errors",
				BaselineQuery: "stable_errors",
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{
				MaxDelta: strPtrWebhook("0.02"),
			},
		},
	}
	if _, err := v.ValidateCreate(ctx, validDelta); err != nil {
		t.Fatalf("expected valid baseline maxDelta template to pass, got: %v", err)
	}

	validRatio := validDelta.DeepCopy()
	validRatio.Spec.SuccessCondition = &rolloutv1alpha1.SuccessConditionSpec{
		MaxRatio: strPtrWebhook("1.25"),
	}
	if _, err := v.ValidateCreate(ctx, validRatio); err != nil {
		t.Fatalf("expected valid baseline maxRatio template to pass, got: %v", err)
	}

	tests := []struct {
		name    string
		mutate  func(*rolloutv1alpha1.MetricTemplate)
		wantSub string
	}{
		{
			name: "baselineQuery without maxDelta or maxRatio rejected",
			mutate: func(m *rolloutv1alpha1.MetricTemplate) {
				m.Spec.SuccessCondition = &rolloutv1alpha1.SuccessConditionSpec{MaxValue: strPtrWebhook("0.05")}
			},
			wantSub: "maxDelta or maxRatio is required",
		},
		{
			name: "maxDelta without baselineQuery rejected",
			mutate: func(m *rolloutv1alpha1.MetricTemplate) {
				m.Spec.Prometheus.BaselineQuery = ""
			},
			wantSub: "requires provider=prometheus with prometheus.baselineQuery",
		},
		{
			name: "maxRatio <= 0 rejected",
			mutate: func(m *rolloutv1alpha1.MetricTemplate) {
				m.Spec.SuccessCondition = &rolloutv1alpha1.SuccessConditionSpec{MaxRatio: strPtrWebhook("0")}
			},
			wantSub: "maxRatio must be greater than 0",
		},
		{
			name: "maxRatio on http provider rejected",
			mutate: func(m *rolloutv1alpha1.MetricTemplate) {
				m.Spec.Provider = rolloutv1alpha1.MetricProviderHTTP
				m.Spec.Prometheus = nil
				m.Spec.HTTP = &rolloutv1alpha1.HTTPProviderSpec{URL: "http://example.com/healthz"}
				m.Spec.SuccessCondition = &rolloutv1alpha1.SuccessConditionSpec{MaxRatio: strPtrWebhook("1.5")}
			},
			wantSub: "requires provider=prometheus with prometheus.baselineQuery",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := validDelta.DeepCopy()
			tc.mutate(m)
			_, err := v.ValidateCreate(ctx, m)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantSub, err)
			}
		})
	}
}

func TestCanaryRolloutInconclusiveLimitValidation(t *testing.T) {
	t.Parallel()

	v := &CanaryRolloutCustomValidator{}
	ctx := context.Background()

	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "app-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "app"},
			CanaryImage: "app:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 100}},
			Analysis: &rolloutv1alpha1.AnalysisSpec{
				FailureLimit:      2,
				InconclusiveLimit: 3,
			},
		},
	}
	if _, err := v.ValidateCreate(ctx, rollout); err != nil {
		t.Fatalf("expected valid inconclusiveLimit=3 to pass, got: %v", err)
	}

	rollout.Spec.Analysis.InconclusiveLimit = -1
	if _, err := v.ValidateCreate(ctx, rollout); err == nil || !strings.Contains(err.Error(), "inconclusiveLimit must be >= 0") {
		t.Fatalf("expected negative inconclusiveLimit rejection, got: %v", err)
	}
}
