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
	"bytes"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func TestStatusAndWatch_ManualGateAndHeaderRouting(t *testing.T) {
	cr := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", Namespace: "prod"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "payments"},
			CanaryImage: "payments:v2",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 0, ManualGate: true},
				{SetWeight: 100},
			},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "payments-route"},
				HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{
					HeaderName:  "X-Canary",
					HeaderValue: "always",
				},
			},
		},
		Status: rolloutv1alpha1.CanaryRolloutStatus{
			Phase:              rolloutv1alpha1.PhaseAnalyzing,
			StableImage:        "payments:v1",
			CanaryImage:        "payments:v2",
			CurrentStepIndex:   0,
			CurrentWeight:      0,
			WaitingForApproval: true,
		},
	}

	var statusBuf bytes.Buffer
	if err := formatRolloutStatus(&statusBuf, cr, "table"); err != nil {
		t.Fatalf("formatRolloutStatus error: %v", err)
	}
	statusOut := statusBuf.String()
	if !strings.Contains(statusOut, "WAITING FOR APPROVAL") || !strings.Contains(statusOut, "kubectl rolloutguard promote payments") {
		t.Fatalf("expected status output to show manual approval prompt, got:\n%s", statusOut)
	}

	dashOut := renderDashboard(cr, nil, renderStyle{plain: true}, time.Now(), nil)
	for _, want := range []string{
		"[WAITING FOR APPROVAL]",
		"Header Route:   X-Canary=always (Exact)",
		"Manual Gate:    Waiting for approval (run: kubectl rolloutguard promote payments)",
	} {
		if !strings.Contains(dashOut, want) {
			t.Fatalf("expected dashboard to contain %q, got:\n%s", want, dashOut)
		}
	}

	// Verify signature changes when WaitingForApproval toggles.
	sigWaiting := rolloutSignature(cr)
	cr.Status.WaitingForApproval = false
	sigCleared := rolloutSignature(cr)
	if sigWaiting == sigCleared {
		t.Fatalf("expected rolloutSignature to change when WaitingForApproval flips")
	}

	// Verify status and dashboard omit manual gate lines when WaitingForApproval is false.
	statusBuf.Reset()
	if err := formatRolloutStatus(&statusBuf, cr, "table"); err != nil {
		t.Fatalf("formatRolloutStatus(false) error: %v", err)
	}
	if strings.Contains(statusBuf.String(), "WAITING FOR APPROVAL") {
		t.Fatalf("did not expect WAITING FOR APPROVAL when WaitingForApproval=false")
	}
}
