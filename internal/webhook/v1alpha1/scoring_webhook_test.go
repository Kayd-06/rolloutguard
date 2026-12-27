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

func scoringRollout(name string, analysis *rolloutv1alpha1.AnalysisSpec) *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: name + "-app"},
			CanaryImage: "app:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 100}},
			Analysis:    analysis,
		},
	}
}

func TestScoringWebhookAndCELValidation(t *testing.T) {
	c := startWebhookEnvTest(t)
	ctx := context.Background()
	i := func(v int32) *int32 { return &v }

	t.Run("valid scoring with defaults is accepted", func(t *testing.T) {
		cr := scoringRollout("score-wh-ok", &rolloutv1alpha1.AnalysisSpec{
			Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "latency", Weight: i(3)}, {Name: "smoke", Critical: true}},
			Scoring:   &rolloutv1alpha1.ScoringSpec{},
		})
		if err := c.Create(ctx, cr); err != nil {
			t.Fatalf("create scored rollout: %v", err)
		}
		s := cr.Spec.Analysis.Scoring
		if s.PassScore == nil || *s.PassScore != 80 || s.MarginalScore == nil || *s.MarginalScore != 60 ||
			s.InconclusivePolicy != rolloutv1alpha1.InconclusivePolicyExclude {
			t.Fatalf("scoring defaults not applied: %+v", s)
		}
		if w := cr.Spec.Analysis.Templates[1].Weight; w == nil || *w != 1 {
			t.Fatalf("template weight default = %v, want 1", w)
		}
	})

	rejects := []struct {
		name     string
		analysis *rolloutv1alpha1.AnalysisSpec
		want     string
	}{
		{"marginal above pass", &rolloutv1alpha1.AnalysisSpec{Scoring: &rolloutv1alpha1.ScoringSpec{PassScore: i(60), MarginalScore: i(70)}}, "marginalScore"},
		{"marginal above default pass", &rolloutv1alpha1.AnalysisSpec{Scoring: &rolloutv1alpha1.ScoringSpec{MarginalScore: i(90)}}, "marginalScore"},
		{"pass above 100", &rolloutv1alpha1.AnalysisSpec{Scoring: &rolloutv1alpha1.ScoringSpec{PassScore: i(101)}}, "passScore"},
		{"negative marginal", &rolloutv1alpha1.AnalysisSpec{Scoring: &rolloutv1alpha1.ScoringSpec{MarginalScore: i(-1)}}, "marginalScore"},
		{"zero weight", &rolloutv1alpha1.AnalysisSpec{Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "a", Weight: i(0)}}, Scoring: &rolloutv1alpha1.ScoringSpec{}}, "weight"},
		{"weight above 100", &rolloutv1alpha1.AnalysisSpec{Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "a", Weight: i(101)}}}, "weight"},
	}
	for _, tc := range rejects {
		t.Run(tc.name+" is rejected", func(t *testing.T) {
			err := c.Create(ctx, scoringRollout("score-wh-"+strings.ReplaceAll(tc.name, " ", "-"), tc.analysis))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected rejection mentioning %q, got %v", tc.want, err)
			}
		})
	}

	t.Run("blue-green pre-promotion scoring is validated", func(t *testing.T) {
		cr := bgWebhookRollout("score-wh-bg", &rolloutv1alpha1.BlueGreenSpec{
			PrePromotionAnalysis: &rolloutv1alpha1.AnalysisSpec{Scoring: &rolloutv1alpha1.ScoringSpec{PassScore: i(50), MarginalScore: i(70)}},
		})
		err := c.Create(ctx, cr)
		if err == nil || !strings.Contains(err.Error(), "marginalScore") {
			t.Fatalf("expected blue-green scoring rejection, got %v", err)
		}
	})
}
