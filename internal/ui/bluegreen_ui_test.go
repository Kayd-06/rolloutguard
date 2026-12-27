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

package ui

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

func TestBlueGreenRolloutView(t *testing.T) {
	bg := rollout("default", "bg", rolloutv1beta1.PhaseAnalyzing, 0)
	bg.Spec.Steps = nil
	bg.Spec.BlueGreen = &rolloutv1beta1.BlueGreenSpec{PreviewService: "bg-preview"}
	bg.Spec.TrafficRouting = &rolloutv1beta1.TrafficRoutingSpec{HTTPRouteRef: &rolloutv1beta1.HTTPRouteRef{Name: "bg-route"}}
	bg.Status.WaitingForApproval = true
	bg.Status.BlueGreen = &rolloutv1beta1.BlueGreenStatus{
		State:          rolloutv1beta1.BlueGreenWaitingApproval,
		PreviewReady:   true,
		ActiveSelector: "blue",
	}
	canary := rollout("default", "web", rolloutv1beta1.PhaseProgressing, 20)
	s, _ := newTestServer(t, bg, canary)
	h := s.Handler()

	rec := do(t, h, http.MethodGet, "/api/rollouts/default/bg")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET bg = %d", rec.Code)
	}
	assertSecurityHeaders(t, rec.Header())
	var v RolloutView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Strategy != "BlueGreen" || v.BlueGreen == nil {
		t.Fatalf("strategy = %q blueGreen=%+v", v.Strategy, v.BlueGreen)
	}
	if v.BlueGreen.StateLabel != "Waiting Approval" || !v.BlueGreen.PreviewReady {
		t.Errorf("blueGreen view = %+v", v.BlueGreen)
	}
	if v.BlueGreen.ActiveService != "bg" || v.BlueGreen.PreviewService != "bg-preview" {
		t.Errorf("services = %q/%q, want bg/bg-preview", v.BlueGreen.ActiveService, v.BlueGreen.PreviewService)
	}
	if v.BlueGreen.ScaleDownSeconds != 30 {
		t.Errorf("scaleDownSeconds = %d, want 30", v.BlueGreen.ScaleDownSeconds)
	}

	rec = do(t, h, http.MethodGet, "/api/rollouts/default/web")
	var cv RolloutView
	if err := json.Unmarshal(rec.Body.Bytes(), &cv); err != nil {
		t.Fatal(err)
	}
	if cv.Strategy != "Canary" || cv.BlueGreen != nil {
		t.Errorf("canary view strategy = %q blueGreen=%+v", cv.Strategy, cv.BlueGreen)
	}

	js := do(t, h, http.MethodGet, "/app.js")
	for _, want := range []string{"Blue-Green", "renderBlueGreen", "preview lane"} {
		if !strings.Contains(js.Body.String(), want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	if strings.Contains(js.Body.String(), "innerHTML") {
		t.Error("app.js must not use innerHTML")
	}
}
