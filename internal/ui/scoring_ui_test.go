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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

func TestAnalysisScoreRolloutView(t *testing.T) {
	scored := rollout("default", "scored", rolloutv1beta1.PhaseAnalyzing, 20)
	scored.Status.LastAnalysisScore = &rolloutv1beta1.AnalysisScoreStatus{
		Score: "70", Verdict: rolloutv1beta1.ScoreVerdictMarginal, PassScore: 80, MarginalScore: 60,
		EvaluatedAt: metav1.Now(),
		Metrics: []rolloutv1beta1.MetricScoreStatus{
			{Name: "latency", Weight: 7, Outcome: "Pass", Contribution: 7},
			{Name: "smoke", Weight: 3, Critical: true, Outcome: "Fail", Contribution: 0, Message: "probe failed"},
		},
	}
	plain := rollout("default", "plain", rolloutv1beta1.PhaseAnalyzing, 20)
	s, _ := newTestServer(t, scored, plain)
	h := s.Handler()

	rec := do(t, h, http.MethodGet, "/api/rollouts/default/scored")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET scored = %d", rec.Code)
	}
	assertSecurityHeaders(t, rec.Header())
	var v RolloutView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	sc := v.LastAnalysisScore
	if sc == nil || sc.Score != "70" || sc.Verdict != "Marginal" || sc.PassScore != 80 || sc.MarginalScore != 60 || sc.EvaluatedAt == nil {
		t.Fatalf("lastAnalysisScore = %+v", sc)
	}
	if len(sc.Metrics) != 2 || sc.Metrics[0].Contribution != 7 || !sc.Metrics[1].Critical || sc.Metrics[1].Message != "probe failed" {
		t.Fatalf("metrics = %+v", sc.Metrics)
	}

	rec = do(t, h, http.MethodGet, "/api/rollouts/default/plain")
	var pv RolloutView
	if err := json.Unmarshal(rec.Body.Bytes(), &pv); err != nil {
		t.Fatal(err)
	}
	if pv.LastAnalysisScore != nil || strings.Contains(rec.Body.String(), "lastAnalysisScore") {
		t.Errorf("unscored rollout should omit lastAnalysisScore: %s", rec.Body.String())
	}

	js := do(t, h, http.MethodGet, "/app.js").Body.String()
	for _, want := range []string{"renderScore", "Canary Score", "score-marker", "lastAnalysisScore", "kubectl rolloutguard undo "} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	if strings.Contains(js, "innerHTML") {
		t.Error("app.js must not use innerHTML")
	}
	css := do(t, h, http.MethodGet, "/style.css").Body.String()
	if !strings.Contains(css, ".score-bar") || !strings.Contains(css, ".verdict-Marginal") {
		t.Error("style.css missing score card styles")
	}
}
