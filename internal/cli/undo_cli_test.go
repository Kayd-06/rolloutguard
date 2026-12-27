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
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func undoRollout(phase rolloutv1alpha1.RolloutPhase, image string, history ...rolloutv1alpha1.RolloutHistoryEntry) *rolloutv1alpha1.CanaryRollout {
	cr := sampleRollout("default", "web-rollout")
	cr.Spec.CanaryImage = image
	cr.Status.Phase = phase
	cr.Status.CanaryImage = image
	cr.Status.History = history
	return cr
}

func hist(rev int64, image, prev string, outcome rolloutv1alpha1.RolloutOutcome) rolloutv1alpha1.RolloutHistoryEntry {
	return rolloutv1alpha1.RolloutHistoryEntry{Revision: rev, Image: image, PreviousImage: prev, Outcome: outcome, FinishedAt: metav1.Now()}
}

func execCLI(opts *Options, args ...string) error {
	cmd := NewRootCmd(opts)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestUndoCommand(t *testing.T) {
	ctx := context.Background()
	completed := []rolloutv1alpha1.RolloutHistoryEntry{
		hist(1, "web:v1", "web:v0", rolloutv1alpha1.OutcomeCompleted),
		hist(2, "web:v2", "web:v1", rolloutv1alpha1.OutcomeCompleted),
		hist(3, "web:v3", "web:v2", rolloutv1alpha1.OutcomeCompleted),
	}

	t.Run("default target is most recent completed revision with a different image", func(t *testing.T) {
		cr := undoRollout(rolloutv1alpha1.PhaseSucceeded, "web:v3", completed...)
		cr.Spec.Paused = true
		opts, fc, out := newTestCLI(t, cr)
		if err := execCLI(opts, "undo", "web-rollout"); err != nil {
			t.Fatalf("undo: %v\n%s", err, out.String())
		}
		var got rolloutv1alpha1.CanaryRollout
		if err := fc.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-rollout"}, &got); err != nil {
			t.Fatal(err)
		}
		if got.Spec.CanaryImage != "web:v2" || got.Spec.Paused {
			t.Fatalf("after undo image=%q paused=%v, want web:v2 paused=false", got.Spec.CanaryImage, got.Spec.Paused)
		}
		if !strings.Contains(out.String(), "web:v3 -> web:v2") || !strings.Contains(out.String(), "revision 2") || !strings.Contains(out.String(), "cleared spec.paused") {
			t.Fatalf("unexpected output: %s", out.String())
		}
	})

	t.Run("falls back to latest previousImage when no other completed revision exists", func(t *testing.T) {
		cr := undoRollout(rolloutv1alpha1.PhaseDegraded, "web:v2",
			hist(1, "web:v2", "web:v1", rolloutv1alpha1.OutcomeRolledBack))
		cr.Spec.Abort = true
		opts, fc, out := newTestCLI(t, cr)
		if err := execCLI(opts, "undo", "web-rollout"); err != nil {
			t.Fatalf("undo: %v\n%s", err, out.String())
		}
		var got rolloutv1alpha1.CanaryRollout
		_ = fc.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-rollout"}, &got)
		if got.Spec.CanaryImage != "web:v1" || got.Spec.Abort {
			t.Fatalf("after undo image=%q abort=%v, want web:v1 abort=false", got.Spec.CanaryImage, got.Spec.Abort)
		}
		if !strings.Contains(out.String(), "previousImage of revision 1") {
			t.Fatalf("unexpected output: %s", out.String())
		}
	})

	t.Run("--to-revision selects that revision", func(t *testing.T) {
		opts, fc, out := newTestCLI(t, undoRollout(rolloutv1alpha1.PhaseSucceeded, "web:v3", completed...))
		if err := execCLI(opts, "undo", "web-rollout", "--to-revision", "1"); err != nil {
			t.Fatalf("undo: %v\n%s", err, out.String())
		}
		var got rolloutv1alpha1.CanaryRollout
		_ = fc.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-rollout"}, &got)
		if got.Spec.CanaryImage != "web:v1" {
			t.Fatalf("image = %q, want web:v1", got.Spec.CanaryImage)
		}
	})

	t.Run("--dry-run does not modify the cluster", func(t *testing.T) {
		opts, fc, out := newTestCLI(t, undoRollout(rolloutv1alpha1.PhaseSucceeded, "web:v3", completed...))
		if err := execCLI(opts, "undo", "web-rollout", "--dry-run"); err != nil {
			t.Fatalf("undo: %v\n%s", err, out.String())
		}
		var got rolloutv1alpha1.CanaryRollout
		_ = fc.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-rollout"}, &got)
		if got.Spec.CanaryImage != "web:v3" {
			t.Fatalf("dry run changed image to %q", got.Spec.CanaryImage)
		}
		if !strings.Contains(out.String(), "dry run") || !strings.Contains(out.String(), "web:v3 -> web:v2") {
			t.Fatalf("unexpected dry-run output: %s", out.String())
		}
	})

	failures := []struct {
		name string
		cr   *rolloutv1alpha1.CanaryRollout
		args []string
		want string
	}{
		{"missing revision", undoRollout(rolloutv1alpha1.PhaseSucceeded, "web:v3", completed...), []string{"undo", "web-rollout", "--to-revision", "9"}, "revision 9 not found"},
		{"empty history", undoRollout(rolloutv1alpha1.PhaseSucceeded, "web:v3"), []string{"undo", "web-rollout"}, "no revision history"},
		{"active rollout", undoRollout(rolloutv1alpha1.PhaseAnalyzing, "web:v3", completed...), []string{"undo", "web-rollout"}, "undo requires a terminal phase"},
		{"revision equals current image", undoRollout(rolloutv1alpha1.PhaseSucceeded, "web:v3", completed...), []string{"undo", "web-rollout", "--to-revision", "3"}, "nothing to undo"},
	}
	for _, tc := range failures {
		t.Run(tc.name+" returns an error", func(t *testing.T) {
			opts, fc, _ := newTestCLI(t, tc.cr)
			err := execCLI(opts, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
			if tc.name == "missing revision" && !strings.Contains(err.Error(), "available revisions: 1 (Completed, web:v1)") {
				t.Fatalf("missing revision error should list revisions: %v", err)
			}
			var got rolloutv1alpha1.CanaryRollout
			_ = fc.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-rollout"}, &got)
			if got.Spec.CanaryImage != tc.cr.Spec.CanaryImage {
				t.Fatalf("failed undo modified image to %q", got.Spec.CanaryImage)
			}
		})
	}
}

func TestStatusShowsCanaryScore(t *testing.T) {
	cr := sampleRollout("default", "web-rollout")
	cr.Status.LastAnalysisScore = &rolloutv1alpha1.AnalysisScoreStatus{
		Score: "70", Verdict: rolloutv1alpha1.ScoreVerdictMarginal, PassScore: 80, MarginalScore: 60,
		Metrics: []rolloutv1alpha1.MetricScoreStatus{
			{Name: "latency", Weight: 7, Outcome: "Pass", Contribution: 7},
			{Name: "errors", Weight: 3, Outcome: "Fail", Contribution: 0},
		},
	}
	opts, _, out := newTestCLI(t, cr)
	if err := execCLI(opts, "status", "web-rollout"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Canary Score:  70/100 MARGINAL (pass>=80, marginal>=60)", "latency: Pass, weight=7, contribution=7", "errors: Fail, weight=3, contribution=0"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status output missing %q:\n%s", want, out.String())
		}
	}
}
