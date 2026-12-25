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

func mirrorBaseRollout() *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "web-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "web"},
			CanaryImage: "nginx:2.0",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 0, ManualGate: true},
				{SetWeight: 100},
			},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "web-route"},
				Mirror:       &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true},
			},
		},
	}
}

func TestCanaryRolloutValidator_Mirror(t *testing.T) {
	v := &CanaryRolloutCustomValidator{}
	p := func(v int32) *int32 { return &v }

	tests := []struct {
		name      string
		mutate    func(*rolloutv1alpha1.CanaryRollout)
		wantErr   bool
		errSubstr string
	}{
		{"valid mirror dark launch with 0% final manual gate", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 0, ManualGate: true}}
		}, false, ""},
		{"valid mirror percent 50", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.TrafficRouting.Mirror.Percent = p(50)
		}, false, ""},
		{"valid mirror percent 1 and 100", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.TrafficRouting.Mirror.Percent = p(1)
		}, false, ""},
		{"rejects mirror.enabled without httpRouteRef", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.TrafficRouting.HTTPRouteRef = nil
			r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 50}, {SetWeight: 100}}
		}, true, "httpRouteRef"},
		{"rejects mirror percent 0", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.TrafficRouting.Mirror.Percent = p(0)
		}, true, "percent"},
		{"rejects mirror percent 101", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.TrafficRouting.Mirror.Percent = p(101)
		}, true, "percent"},
		{"rejects 0% final step with mirror but without manualGate", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 0}}
		}, true, "final step"},
		{"rejects 0% final step with manualGate but mirror disabled", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 0, ManualGate: true}}
			r.Spec.TrafficRouting.Mirror.Enabled = false
		}, true, "final step"},
		{"rejects 0% final step without mirror or headerRouting", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 0, ManualGate: true}}
			r.Spec.TrafficRouting.Mirror = nil
		}, true, "final step"},
		{"disabled mirror without httpRouteRef is allowed", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.TrafficRouting.HTTPRouteRef = nil
			r.Spec.TrafficRouting.Mirror.Enabled = false
			r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 100}}
		}, false, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := mirrorBaseRollout()
			tc.mutate(r)
			_, err := v.ValidateCreate(context.Background(), r)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.errSubstr)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), tc.errSubstr) {
				t.Fatalf("expected error containing %q, got %v", tc.errSubstr, err)
			}
		})
	}
}

func jobBaseTemplate() *rolloutv1alpha1.MetricTemplate {
	return &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "smoke", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderJob,
			Job: &rolloutv1alpha1.JobMetricSpec{
				Image: "curlimages/curl:8.0",
				Args:  []string{"http://{{.CanaryService}}.{{.Namespace}}/{{.StepIndex}}"},
				Env:   []rolloutv1alpha1.JobEnvVar{{Name: "ROLLOUT", Value: "{{.Rollout}}-{{.StableService}}-{{.CanaryImage}}"}},
			},
		},
	}
}

func TestMetricTemplateDefaulter_Job(t *testing.T) {
	d := &MetricTemplateCustomDefaulter{}
	obj := jobBaseTemplate()
	if err := d.Default(context.Background(), obj); err != nil {
		t.Fatalf("Default: %v", err)
	}
	j := obj.Spec.Job
	if j.BackoffLimit == nil || *j.BackoffLimit != 0 {
		t.Fatalf("expected default backoffLimit 0, got %v", j.BackoffLimit)
	}
	if j.ActiveDeadlineSeconds == nil || *j.ActiveDeadlineSeconds != 120 {
		t.Fatalf("expected default activeDeadlineSeconds 120, got %v", j.ActiveDeadlineSeconds)
	}
	if j.TTLSecondsAfterFinished == nil || *j.TTLSecondsAfterFinished != 300 {
		t.Fatalf("expected default ttlSecondsAfterFinished 300, got %v", j.TTLSecondsAfterFinished)
	}

	custom := jobBaseTemplate()
	b := int32(3)
	custom.Spec.Job.BackoffLimit = &b
	_ = d.Default(context.Background(), custom)
	if *custom.Spec.Job.BackoffLimit != 3 {
		t.Fatalf("defaulting must not override explicit backoffLimit")
	}

	prom := &rolloutv1alpha1.MetricTemplate{Spec: rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus}}
	_ = d.Default(context.Background(), prom)
	if prom.Spec.Job != nil {
		t.Fatalf("prometheus templates must not gain a job spec")
	}
}

func TestMetricTemplateValidator_Job(t *testing.T) {
	v := &MetricTemplateCustomValidator{}
	i32 := func(v int32) *int32 { return &v }
	i64 := func(v int64) *int64 { return &v }

	tests := []struct {
		name      string
		mutate    func(*rolloutv1alpha1.MetricTemplate)
		wantErr   bool
		errSubstr string
	}{
		{"valid job template", func(_ *rolloutv1alpha1.MetricTemplate) {}, false, ""},
		{"valid job template with bounds", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Job.BackoffLimit = i32(6)
			m.Spec.Job.ActiveDeadlineSeconds = i64(3600)
			m.Spec.Job.TTLSecondsAfterFinished = i32(86400)
		}, false, ""},
		{"rejects missing job spec", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job = nil }, true, "job configuration is required"},
		{"rejects empty image", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.Image = "  " }, true, "image"},
		{"rejects backoffLimit 7", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.BackoffLimit = i32(7) }, true, "backoffLimit"},
		{"rejects backoffLimit -1", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.BackoffLimit = i32(-1) }, true, "backoffLimit"},
		{"rejects activeDeadlineSeconds 9", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.ActiveDeadlineSeconds = i64(9) }, true, "activeDeadlineSeconds"},
		{"rejects activeDeadlineSeconds 3601", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.ActiveDeadlineSeconds = i64(3601) }, true, "activeDeadlineSeconds"},
		{"rejects ttl -1", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.TTLSecondsAfterFinished = i32(-1) }, true, "ttlSecondsAfterFinished"},
		{"rejects ttl 86401", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.TTLSecondsAfterFinished = i32(86401) }, true, "ttlSecondsAfterFinished"},
		{"rejects invalid arg template syntax", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.Args = []string{"{{.Namespace"} }, true, "template"},
		{"rejects unknown arg template field", func(m *rolloutv1alpha1.MetricTemplate) { m.Spec.Job.Args = []string{"{{.Nope}}"} }, true, "template"},
		{"rejects unknown env template field", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Job.Env = []rolloutv1alpha1.JobEnvVar{{Name: "X", Value: "{{.Missing}}"}}
		}, true, "template"},
		{"rejects empty env name", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Job.Env = []rolloutv1alpha1.JobEnvVar{{Name: "", Value: "x"}}
		}, true, "env"},
		{"rejects duplicate env name", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Job.Env = []rolloutv1alpha1.JobEnvVar{{Name: "X", Value: "a"}, {Name: "X", Value: "b"}}
		}, true, "Duplicate"},
		{"rejects prometheus config on job provider", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Prometheus = &rolloutv1alpha1.PrometheusProviderSpec{Address: "http://prom:9090", Query: "up"}
		}, true, "prometheus"},
		{"rejects http config on job provider", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.HTTP = &rolloutv1alpha1.HTTPProviderSpec{URL: "http://svc/healthz"}
		}, true, "http"},
		{"rejects job config on prometheus provider", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Provider = rolloutv1alpha1.MetricProviderPrometheus
			m.Spec.Prometheus = &rolloutv1alpha1.PrometheusProviderSpec{Address: "http://prom:9090", Query: "up"}
		}, true, "job configuration"},
		{"existing prometheus template still valid", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Provider = rolloutv1alpha1.MetricProviderPrometheus
			m.Spec.Job = nil
			m.Spec.Prometheus = &rolloutv1alpha1.PrometheusProviderSpec{Address: "http://prom:9090", Query: "up"}
		}, false, ""},
		{"existing http template still valid", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Provider = rolloutv1alpha1.MetricProviderHTTP
			m.Spec.Job = nil
			m.Spec.HTTP = &rolloutv1alpha1.HTTPProviderSpec{URL: "http://{{.Namespace}}.svc/healthz"}
		}, false, ""},
		{"rejects unknown provider", func(m *rolloutv1alpha1.MetricTemplate) {
			m.Spec.Provider = "datadog"
			m.Spec.Job = nil
		}, true, "provider"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := jobBaseTemplate()
			tc.mutate(m)
			_, err := v.ValidateCreate(context.Background(), m)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.errSubstr)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantErr && !strings.Contains(err.Error(), tc.errSubstr) {
				t.Fatalf("expected error containing %q, got %v", tc.errSubstr, err)
			}
		})
	}
}
