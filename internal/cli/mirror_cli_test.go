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

package cli

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func TestDashboard_Mirror(t *testing.T) {
	percent := int32(40)
	cr := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", Namespace: "prod"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "payments"},
			CanaryImage: "payments:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 0, ManualGate: true}, {SetWeight: 100}},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "payments-route"},
				Mirror:       &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true, Percent: &percent},
			},
		},
		Status: rolloutv1alpha1.CanaryRolloutStatus{Phase: rolloutv1alpha1.PhaseAnalyzing},
	}
	out := renderDashboard(cr, nil, renderStyle{plain: true}, time.Now(), nil)
	if !strings.Contains(out, "Mirror:         40% of requests -> Service/payments-canary") {
		t.Fatalf("expected mirror line, got:\n%s", out)
	}

	cr.Spec.TrafficRouting.Mirror.Percent = nil
	out = renderDashboard(cr, nil, renderStyle{plain: true}, time.Now(), nil)
	if !strings.Contains(out, "Mirror:         100% of requests -> Service/payments-canary") {
		t.Fatalf("expected default 100%% mirror line, got:\n%s", out)
	}

	cr.Spec.TrafficRouting.Mirror.Enabled = false
	out = renderDashboard(cr, nil, renderStyle{plain: true}, time.Now(), nil)
	if strings.Contains(out, "Mirror:") {
		t.Fatalf("did not expect mirror line when disabled, got:\n%s", out)
	}
	cr.Spec.TrafficRouting.Mirror = nil
	out = renderDashboard(cr, nil, renderStyle{plain: true}, time.Now(), nil)
	if strings.Contains(out, "Mirror:") {
		t.Fatalf("did not expect mirror line when unset, got:\n%s", out)
	}
}
