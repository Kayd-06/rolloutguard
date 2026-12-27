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

func blueGreenCLIRollout() *rolloutv1alpha1.CanaryRollout {
	cr := sampleRollout("default", "bg-rollout")
	cr.Spec.Steps = nil
	cr.Spec.BlueGreen = &rolloutv1alpha1.BlueGreenSpec{PreviewService: "bg-preview"}
	cr.Status.Phase = rolloutv1alpha1.PhaseAnalyzing
	cr.Status.WaitingForApproval = true
	cr.Status.BlueGreen = &rolloutv1alpha1.BlueGreenStatus{
		State:          rolloutv1alpha1.BlueGreenWaitingApproval,
		PreviewReady:   true,
		ActiveSelector: "blue",
	}
	return cr
}

func TestBlueGreenListStatusAndDashboard(t *testing.T) {
	bg := blueGreenCLIRollout()
	canary := sampleRollout("default", "canary-rollout")
	list := &rolloutv1alpha1.CanaryRolloutList{Items: []rolloutv1alpha1.CanaryRollout{*bg, *canary}}

	var buf bytes.Buffer
	if err := formatRolloutList(&buf, list, "table", time.Now()); err != nil {
		t.Fatalf("formatRolloutList: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"STRATEGY", "BlueGreen", "Canary", "Waiting Approval"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}

	buf.Reset()
	if err := formatRolloutStatus(&buf, bg, "table"); err != nil {
		t.Fatalf("formatRolloutStatus: %v", err)
	}
	out = buf.String()
	for _, want := range []string{"Strategy:      BlueGreen", "Blue-Green:    Waiting Approval", "Live Traffic:  blue (active revision)", "preview=bg-preview", "Preview Ready: true"} {
		if !strings.Contains(out, want) {
			t.Errorf("status output missing %q:\n%s", want, out)
		}
	}

	cut := metav1.NewTime(time.Now().Add(-10 * time.Second))
	down := metav1.NewTime(time.Now().Add(20 * time.Second))
	bg.Status.WaitingForApproval = false
	bg.Status.BlueGreen.State = rolloutv1alpha1.BlueGreenScaleDownDelay
	bg.Status.BlueGreen.ActiveSelector = "green"
	bg.Status.BlueGreen.CutoverAt = &cut
	bg.Status.BlueGreen.ScaleDownAt = &down
	dash := renderDashboard(bg, nil, renderStyle{plain: true}, time.Now(), nil)
	for _, want := range []string{"Strategy:       BlueGreen", "Cutover (Scale-Down Delay", "live: green (preview revision)"} {
		if !strings.Contains(dash, want) {
			t.Errorf("dashboard missing %q:\n%s", want, dash)
		}
	}
}
