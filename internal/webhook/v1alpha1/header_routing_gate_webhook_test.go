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

func TestCanaryRolloutDefaulter_HeaderRoutingAndManualGate(t *testing.T) {
	d := &CanaryRolloutCustomDefaulter{}
	obj := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "dark-launch", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "web"},
			CanaryImage: "nginx:2.0",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 0, ManualGate: true},
				{SetWeight: 50},
				{SetWeight: 100},
			},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "web-route"},
				HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{
					HeaderName:  "X-Canary",
					HeaderValue: "always",
				},
			},
		},
	}

	if err := d.Default(context.Background(), obj); err != nil {
		t.Fatalf("Default() error: %v", err)
	}
	if obj.Spec.TrafficRouting.HeaderRouting.MatchType != rolloutv1alpha1.HeaderMatchExact {
		t.Fatalf("expected default matchType=Exact, got %q", obj.Spec.TrafficRouting.HeaderRouting.MatchType)
	}
	if obj.Spec.Steps[0].Pause != nil {
		t.Fatalf("expected manualGate step 0 pause to remain nil, got %v", obj.Spec.Steps[0].Pause)
	}
	if obj.Spec.Steps[1].Pause == nil || obj.Spec.Steps[1].Pause.Duration != defaultStepPauseDuration {
		t.Fatalf("expected non-gate intermediate step 1 to receive default pause, got %v", obj.Spec.Steps[1].Pause)
	}
}

func TestCanaryRolloutValidator_HeaderRoutingAndManualGate(t *testing.T) {
	v := &CanaryRolloutCustomValidator{}

	baseRollout := func() *rolloutv1alpha1.CanaryRollout {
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
					HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{
						HeaderName:  "X-Canary",
						HeaderValue: "always",
						MatchType:   rolloutv1alpha1.HeaderMatchExact,
					},
				},
			},
		}
	}

	tests := []struct {
		name      string
		mutate    func(*rolloutv1alpha1.CanaryRollout)
		wantErr   bool
		errSubstr string
	}{
		{
			name:    "valid exact header routing with dark launch manual gate",
			mutate:  func(_ *rolloutv1alpha1.CanaryRollout) {},
			wantErr: false,
		},
		{
			name: "valid regular expression header routing",
			mutate: func(r *rolloutv1alpha1.CanaryRollout) {
				r.Spec.TrafficRouting.HeaderRouting.MatchType = rolloutv1alpha1.HeaderMatchRegularExpression
				r.Spec.TrafficRouting.HeaderRouting.HeaderValue = "^(qa|canary)-[0-9]+$"
			},
			wantErr: false,
		},
		{
			name: "valid single-step 0% dark launch with headerRouting + manualGate",
			mutate: func(r *rolloutv1alpha1.CanaryRollout) {
				r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 0, ManualGate: true}}
			},
			wantErr: false,
		},
		{
			name: "rejects headerRouting without httpRouteRef",
			mutate: func(r *rolloutv1alpha1.CanaryRollout) {
				r.Spec.TrafficRouting.HTTPRouteRef = nil
			},
			wantErr:   true,
			errSubstr: "httpRouteRef",
		},
		{
			name: "rejects empty headerName",
			mutate: func(r *rolloutv1alpha1.CanaryRollout) {
				r.Spec.TrafficRouting.HeaderRouting.HeaderName = "   "
			},
			wantErr:   true,
			errSubstr: "headerName",
		},
		{
			name: "rejects empty headerValue",
			mutate: func(r *rolloutv1alpha1.CanaryRollout) {
				r.Spec.TrafficRouting.HeaderRouting.HeaderValue = ""
			},
			wantErr:   true,
			errSubstr: "headerValue",
		},
		{
			name: "rejects unsupported matchType",
			mutate: func(r *rolloutv1alpha1.CanaryRollout) {
				r.Spec.TrafficRouting.HeaderRouting.MatchType = "Prefix"
			},
			wantErr:   true,
			errSubstr: "matchType",
		},
		{
			name: "rejects invalid regex when matchType is RegularExpression",
			mutate: func(r *rolloutv1alpha1.CanaryRollout) {
				r.Spec.TrafficRouting.HeaderRouting.MatchType = rolloutv1alpha1.HeaderMatchRegularExpression
				r.Spec.TrafficRouting.HeaderRouting.HeaderValue = "[unclosed"
			},
			wantErr:   true,
			errSubstr: "invalid regular expression",
		},
		{
			name: "rejects 0% final step when manualGate is false",
			mutate: func(r *rolloutv1alpha1.CanaryRollout) {
				r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 0, ManualGate: false}}
			},
			wantErr:   true,
			errSubstr: "final step setWeight must be greater than 0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := baseRollout()
			tc.mutate(r)
			_, err := v.ValidateCreate(context.Background(), r)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.errSubstr)
				}
				if tc.errSubstr != "" && !strings.Contains(err.Error(), tc.errSubstr) {
					t.Fatalf("expected error containing %q, got %v", tc.errSubstr, err)
				}
			} else if err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}
