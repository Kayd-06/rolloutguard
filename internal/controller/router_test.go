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

package controller

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func TestCalculateReplicaSplit(t *testing.T) {
	tests := []struct {
		name       string
		total      int32
		weight     int32
		wantStable int32
		wantCanary int32
	}{
		{name: "zero total replicas", total: 0, weight: 50, wantStable: 0, wantCanary: 0},
		{name: "negative total replicas", total: -2, weight: 50, wantStable: 0, wantCanary: 0},
		{name: "zero weight", total: 4, weight: 0, wantStable: 4, wantCanary: 0},
		{name: "negative weight clamped", total: 4, weight: -10, wantStable: 4, wantCanary: 0},
		{name: "100 percent weight", total: 4, weight: 100, wantStable: 0, wantCanary: 4},
		{name: "over 100 percent weight clamped", total: 4, weight: 150, wantStable: 0, wantCanary: 4},
		{name: "10 percent of 10", total: 10, weight: 10, wantStable: 9, wantCanary: 1},
		{name: "25 percent of 4", total: 4, weight: 25, wantStable: 3, wantCanary: 1},
		{name: "50 percent of 4", total: 4, weight: 50, wantStable: 2, wantCanary: 2},
		{name: "10 percent of 4 ensures at least 1 canary", total: 4, weight: 10, wantStable: 3, wantCanary: 1},
		{name: "95 percent of 4 preserves at least 1 stable", total: 4, weight: 95, wantStable: 1, wantCanary: 3},
		{name: "50 percent of 1 gives canary 1", total: 1, weight: 50, wantStable: 0, wantCanary: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotStable, gotCanary := CalculateReplicaSplit(tc.total, tc.weight)
			if gotStable != tc.wantStable || gotCanary != tc.wantCanary {
				t.Fatalf("CalculateReplicaSplit(%d, %d) = (%d, %d), want (%d, %d)",
					tc.total, tc.weight, gotStable, gotCanary, tc.wantStable, tc.wantCanary)
			}
		})
	}
}

func TestBaselineReplicas(t *testing.T) {
	four := int32(4)
	stable := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: &four}}

	t.Run("prefers valid annotation", func(t *testing.T) {
		r := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{BaselineReplicasAnnotation: "6"},
			},
		}
		if got := BaselineReplicas(r, stable); got != 6 {
			t.Fatalf("got %d, want 6", got)
		}
	})

	t.Run("falls back to stable replicas on invalid annotation", func(t *testing.T) {
		r := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{
				Annotations: map[string]string{BaselineReplicasAnnotation: "not-a-number"},
			},
		}
		if got := BaselineReplicas(r, stable); got != 4 {
			t.Fatalf("got %d, want 4", got)
		}
	})

	t.Run("defaults to 1 when both missing", func(t *testing.T) {
		if got := BaselineReplicas(nil, &appsv1.Deployment{}); got != 1 {
			t.Fatalf("got %d, want 1", got)
		}
	})
}

func TestShouldStartNewRollout(t *testing.T) {
	tests := []struct {
		name    string
		rollout *rolloutv1alpha1.CanaryRollout
		want    bool
	}{
		{
			name:    "nil rollout",
			rollout: nil,
			want:    false,
		},
		{
			name: "succeeded with new image",
			rollout: &rolloutv1alpha1.CanaryRollout{
				Spec:   rolloutv1alpha1.CanaryRolloutSpec{CanaryImage: "app:v3"},
				Status: rolloutv1alpha1.CanaryRolloutStatus{Phase: rolloutv1alpha1.PhaseSucceeded, CanaryImage: "app:v2"},
			},
			want: true,
		},
		{
			name: "degraded with new image",
			rollout: &rolloutv1alpha1.CanaryRollout{
				Spec:   rolloutv1alpha1.CanaryRolloutSpec{CanaryImage: "app:v3"},
				Status: rolloutv1alpha1.CanaryRolloutStatus{Phase: rolloutv1alpha1.PhaseDegraded, CanaryImage: "app:v2"},
			},
			want: true,
		},
		{
			name: "degraded with new image but abort still set",
			rollout: &rolloutv1alpha1.CanaryRollout{
				Spec:   rolloutv1alpha1.CanaryRolloutSpec{CanaryImage: "app:v3", Abort: true},
				Status: rolloutv1alpha1.CanaryRolloutStatus{Phase: rolloutv1alpha1.PhaseDegraded, CanaryImage: "app:v2"},
			},
			want: false,
		},
		{
			name: "succeeded with same image",
			rollout: &rolloutv1alpha1.CanaryRollout{
				Spec:   rolloutv1alpha1.CanaryRolloutSpec{CanaryImage: "app:v2"},
				Status: rolloutv1alpha1.CanaryRolloutStatus{Phase: rolloutv1alpha1.PhaseSucceeded, CanaryImage: "app:v2"},
			},
			want: false,
		},
		{
			name: "progressing does not reset",
			rollout: &rolloutv1alpha1.CanaryRollout{
				Spec:   rolloutv1alpha1.CanaryRolloutSpec{CanaryImage: "app:v3"},
				Status: rolloutv1alpha1.CanaryRolloutStatus{Phase: rolloutv1alpha1.PhaseProgressing, CanaryImage: "app:v2"},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldStartNewRollout(tc.rollout); got != tc.want {
				t.Fatalf("ShouldStartNewRollout() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFailureLimitFor(t *testing.T) {
	if got := FailureLimitFor(nil); got != 1 {
		t.Fatalf("nil rollout: got %d, want 1", got)
	}
	if got := FailureLimitFor(&rolloutv1alpha1.CanaryRollout{}); got != 1 {
		t.Fatalf("empty analysis: got %d, want 1", got)
	}
	r := &rolloutv1alpha1.CanaryRollout{
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			Analysis: &rolloutv1alpha1.AnalysisSpec{FailureLimit: 3},
		},
	}
	if got := FailureLimitFor(r); got != 3 {
		t.Fatalf("custom limit: got %d, want 3", got)
	}
}

func TestContainerImageHelpers(t *testing.T) {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "app", Image: "app:v1"},
						{Name: "sidecar", Image: "envoy:v1"},
					},
				},
			},
		},
	}

	img, err := getContainerImage(dep, "")
	if err != nil || img != "app:v1" {
		t.Fatalf("default container = (%q, %v), want (app:v1, nil)", img, err)
	}

	img, err = getContainerImage(dep, "sidecar")
	if err != nil || img != "envoy:v1" {
		t.Fatalf("named container = (%q, %v), want (envoy:v1, nil)", img, err)
	}

	if _, err = getContainerImage(dep, "missing"); err == nil {
		t.Fatal("expected error for missing container")
	}

	if err = setContainerImage(dep, "sidecar", "envoy:v2"); err != nil {
		t.Fatalf("setContainerImage error: %v", err)
	}
	if dep.Spec.Template.Spec.Containers[1].Image != "envoy:v2" {
		t.Fatalf("sidecar image = %q, want envoy:v2", dep.Spec.Template.Spec.Containers[1].Image)
	}
}
