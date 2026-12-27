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
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func TestRenderWeightBar(t *testing.T) {
	cases := []struct {
		weight int32
		plain  bool
		want   string
	}{
		{0, false, "[░░░░░░░░░░░░░░░░░░░░]"},
		{40, false, "[████████░░░░░░░░░░░░]"},
		{100, false, "[████████████████████]"},
		{-5, false, "[░░░░░░░░░░░░░░░░░░░░]"},
		{150, false, "[████████████████████]"},
		{40, true, "[########------------]"},
		{25, true, "[#####---------------]"},
	}
	for _, tc := range cases {
		if got := renderWeightBar(tc.weight, 20, tc.plain); got != tc.want {
			t.Errorf("renderWeightBar(%d, 20, plain=%v) = %q, want %q", tc.weight, tc.plain, got, tc.want)
		}
	}
}

func TestRenderPhaseBadge(t *testing.T) {
	plain := renderStyle{plain: true}
	if got := renderPhaseBadge(rolloutv1alpha1.PhaseAnalyzing, plain); got != "[ ANALYZING ]" {
		t.Errorf("plain badge = %q", got)
	}
	if got := renderPhaseBadge("", plain); got != "[ PENDING ]" {
		t.Errorf("empty phase badge = %q", got)
	}
	colored := renderPhaseBadge(rolloutv1alpha1.PhaseDegraded, renderStyle{color: true})
	if !strings.Contains(colored, ansiRed) || !strings.Contains(colored, "[ DEGRADED ]") || !strings.HasSuffix(colored, ansiReset) {
		t.Errorf("colored degraded badge = %q", colored)
	}
	colored = renderPhaseBadge(rolloutv1alpha1.PhaseSucceeded, renderStyle{color: true})
	if !strings.Contains(colored, ansiGreen) {
		t.Errorf("succeeded badge should be green: %q", colored)
	}
}

func TestResolveStyle(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	if s := resolveStyle(watchOptions{}, true); !s.color || s.plain {
		t.Errorf("tty default = %+v, want color", s)
	}
	if s := resolveStyle(watchOptions{}, false); s.color || !s.plain {
		t.Errorf("non-tty default = %+v, want plain", s)
	}
	if s := resolveStyle(watchOptions{plain: true, color: false}, true); s.color || !s.plain {
		t.Errorf("--plain on tty = %+v, want plain", s)
	}
	if s := resolveStyle(watchOptions{color: true}, false); !s.color || s.plain {
		t.Errorf("--color on non-tty = %+v, want color", s)
	}
	t.Setenv("NO_COLOR", "1")
	if s := resolveStyle(watchOptions{}, true); s.color {
		t.Errorf("NO_COLOR should disable color: %+v", s)
	}
	if s := resolveStyle(watchOptions{color: true}, true); !s.color {
		t.Errorf("--color should override NO_COLOR: %+v", s)
	}
}

func dashboardRollout() *rolloutv1alpha1.CanaryRollout {
	cr := sampleRollout("default", "web-rollout")
	cr.UID = "uid-web"
	cr.Status.CurrentWeight = 40
	cr.Status.CurrentStepIndex = 1
	cr.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 20}, {SetWeight: 40}, {SetWeight: 60}, {SetWeight: 100}}
	cr.Spec.Analysis = &rolloutv1alpha1.AnalysisSpec{
		Templates:         []rolloutv1alpha1.MetricTemplateRef{{Name: "errors"}},
		FailureLimit:      2,
		InconclusiveLimit: 3,
	}
	cr.Status.LastAnalysisMessage = "prometheus error-rate 0.004 <= 0.01"
	return cr
}

func TestRenderDashboardPlainAndColor(t *testing.T) {
	cr := dashboardRollout()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	events := []dashboardEvent{
		{Last: now.Add(-30 * time.Second), Type: "Normal", Reason: "StepWeightApplied", Message: "Shifted canary weight to 40% (step 2/4)", Count: 1},
		{Last: now.Add(-2 * time.Minute), Type: "Warning", Reason: "AnalysisFailed", Message: "error rate too high", Count: 2},
	}

	plain := renderDashboard(cr, events, renderStyle{plain: true}, now, nil)
	for _, want := range []string{
		"[ ANALYZING ]",
		"Rollout:        web-rollout",
		"Namespace:      default",
		"Stable Image:   web:v1",
		"Canary Image:   web:v2",
		"Canary Weight   [########------------] 40% (step 1/4)",
		"Analysis:       Failed: 0/2 | Inconclusive: 0/3",
		"Last Analysis:  prometheus error-rate 0.004 <= 0.01",
		"StepWeightApplied",
		"Shifted canary weight to 40% (step 2/4)",
		"AnalysisFailed",
		"30s",
		"2m",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("plain dashboard missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "\033[") {
		t.Errorf("plain dashboard contains ANSI escapes:\n%q", plain)
	}
	for _, glyph := range []string{"█", "░", "─"} {
		if strings.Contains(plain, glyph) {
			t.Errorf("plain dashboard contains unicode glyph %q:\n%s", glyph, plain)
		}
	}
	if strings.Index(plain, "StepWeightApplied") > strings.Index(plain, "AnalysisFailed") {
		t.Errorf("events not newest-first:\n%s", plain)
	}

	colored := renderDashboard(cr, events, renderStyle{color: true}, now, nil)
	if !strings.Contains(colored, ansiYellow) || !strings.Contains(colored, "[ ANALYZING ]") {
		t.Errorf("colored dashboard missing colored Analyzing badge:\n%q", colored)
	}
	if !strings.Contains(colored, "████████░░░░░░░░░░░░") {
		t.Errorf("colored dashboard missing unicode bar:\n%q", colored)
	}

	empty := renderDashboard(cr, nil, renderStyle{plain: true}, now, nil)
	if !strings.Contains(empty, "<no events>") {
		t.Errorf("expected <no events>:\n%s", empty)
	}
}

func mkEvent(name, kind, objName, uid, typ, reason, msg string, last time.Time, count int32) corev1.Event {
	return corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "default"},
		InvolvedObject: corev1.ObjectReference{Kind: kind, Name: objName, Namespace: "default", UID: types.UID(uid)},
		Type:           typ,
		Reason:         reason,
		Message:        msg,
		Count:          count,
		LastTimestamp:  metav1.NewTime(last),
	}
}

func TestSelectRolloutEventsDedupOrderAndBound(t *testing.T) {
	cr := dashboardRollout()
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	events := []corev1.Event{
		mkEvent("e1", "CanaryRollout", "web-rollout", "uid-web", "Normal", "AnalysisPassed", "ok", base.Add(-5*time.Minute), 1),
		mkEvent("e2", "CanaryRollout", "web-rollout", "uid-web", "Normal", "AnalysisPassed", "ok", base.Add(-1*time.Minute), 3),
		mkEvent("e3", "CanaryRollout", "web-rollout", "uid-web", "Normal", "StepWeightApplied", "Shifted canary weight to 40%", base.Add(-2*time.Minute), 1),
		mkEvent("e4", "CanaryRollout", "other-rollout", "", "Warning", "AnalysisFailed", "other", base, 1),
		mkEvent("e5", "Deployment", "web-rollout", "", "Normal", "ScalingReplicaSet", "dep", base, 1),
		mkEvent("e6", "CanaryRollout", "web-rollout", "old-uid", "Normal", "RolloutInitialized", "previous incarnation", base, 1),
		mkEvent("e7", "CanaryRollout", "web-rollout", "uid-web", "Warning", "AnalysisFailed", "bad", base.Add(-30*time.Second), 1),
		mkEvent("e8", "CanaryRollout", "web-rollout", "uid-web", "Normal", "RolloutPaused", "paused", base.Add(-10*time.Minute), 1),
	}

	got := selectRolloutEvents(events, cr, 8)
	if len(got) != 4 {
		t.Fatalf("got %d events, want 4 (deduplicated, filtered): %+v", len(got), got)
	}
	wantOrder := []string{"AnalysisFailed", "AnalysisPassed", "StepWeightApplied", "RolloutPaused"}
	for i, r := range wantOrder {
		if got[i].Reason != r {
			t.Errorf("event[%d].Reason = %s, want %s (all: %+v)", i, got[i].Reason, r, got)
		}
	}
	if got[1].Count != 4 {
		t.Errorf("deduplicated AnalysisPassed count = %d, want 4", got[1].Count)
	}
	if !got[1].Last.Equal(base.Add(-1 * time.Minute)) {
		t.Errorf("deduplicated AnalysisPassed should keep newest timestamp, got %s", got[1].Last)
	}

	bounded := selectRolloutEvents(events, cr, 2)
	if len(bounded) != 2 || bounded[0].Reason != "AnalysisFailed" || bounded[1].Reason != "AnalysisPassed" {
		t.Errorf("bounded events = %+v, want newest 2", bounded)
	}
	if none := selectRolloutEvents(events, cr, 0); len(none) != 0 {
		t.Errorf("limit 0 should return no events, got %+v", none)
	}
}

func newWatchTestCLI(t *testing.T, objs ...client.Object) (*Options, client.Client, *bytes.Buffer) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&rolloutv1alpha1.CanaryRollout{}).Build()
	var out bytes.Buffer
	opts := &Options{
		Namespace: "default",
		Out:       &out,
		ErrOut:    &out,
		ClientFactory: func(o *Options) (client.Client, string, error) {
			ns := o.Namespace
			if ns == "" {
				ns = "default"
			}
			return fc, ns, nil
		},
	}
	return opts, fc, &out
}

func TestWatchUntilCompletePrintsDashboardAndEvents(t *testing.T) {
	cr := dashboardRollout()
	base := time.Now()
	ev := mkEvent("ev1", "CanaryRollout", "web-rollout", "uid-web", "Normal", "StepWeightApplied", "Shifted canary weight to 40% (step 2/4)", base, 1)
	opts, fc, out := newWatchTestCLI(t, cr, &ev)

	done := make(chan error, 1)
	go func() {
		cmd := NewRootCmd(opts)
		cmd.SetArgs([]string{"watch", "web-rollout", "--until-complete", "--plain", "--interval", "20ms"})
		done <- cmd.Execute()
	}()

	// Let the dashboard render the Analyzing state at least once, then finish the rollout.
	time.Sleep(150 * time.Millisecond)
	var cur rolloutv1alpha1.CanaryRollout
	if err := fc.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "web-rollout"}, &cur); err != nil {
		t.Fatalf("get rollout: %v", err)
	}
	cur.Status.Phase = rolloutv1alpha1.PhaseSucceeded
	cur.Status.CurrentWeight = 0
	if err := fc.Status().Update(context.Background(), &cur); err != nil {
		t.Fatalf("update status: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watch returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch --until-complete did not exit after rollout Succeeded")
	}

	got := out.String()
	for _, want := range []string{"[ ANALYZING ]", "[ SUCCEEDED ]", "[########------------] 40% (step 1/4)", "StepWeightApplied", "Failed: 0/2 | Inconclusive: 0/3"} {
		if !strings.Contains(got, want) {
			t.Errorf("watch output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\033[") {
		t.Errorf("--plain watch output contains ANSI escapes:\n%q", got)
	}
}

func TestWatchAlreadyTerminalExitsImmediately(t *testing.T) {
	cr := dashboardRollout()
	cr.Status.Phase = rolloutv1alpha1.PhaseDegraded
	opts, _, out := newWatchTestCLI(t, cr)

	start := time.Now()
	cmd := NewRootCmd(opts)
	cmd.SetArgs([]string{"watch", "web-rollout", "--until-complete", "--interval", "10s"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("watch error: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("watch waited for the interval before exiting on a terminal phase")
	}
	if !strings.Contains(out.String(), "[ DEGRADED ]") {
		t.Errorf("expected Degraded badge:\n%s", out.String())
	}
}

func TestWatchStopsOnContextCancel(t *testing.T) {
	_, fc, out := newWatchTestCLI(t, dashboardRollout())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runDashboard(ctx, fc, types.NamespacedName{Namespace: "default", Name: "web-rollout"}, out, watchOptions{interval: 20 * time.Millisecond, maxEvents: 8, plain: true})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelled watch returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop after context cancellation (Ctrl+C)")
	}
	if !strings.Contains(out.String(), "Rollout:        web-rollout") {
		t.Errorf("watch rendered nothing before cancellation:\n%s", out.String())
	}
}

func TestWatchMissingRolloutReturnsError(t *testing.T) {
	opts, _, _ := newWatchTestCLI(t)
	cmd := NewRootCmd(opts)
	cmd.SetArgs([]string{"watch", "does-not-exist", "--until-complete"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "get CanaryRollout") {
		t.Fatalf("expected get error for missing rollout, got %v", err)
	}
}

func TestWatchFlagValidation(t *testing.T) {
	opts, _, _ := newWatchTestCLI(t, dashboardRollout())
	for _, args := range [][]string{
		{"watch", "web-rollout", "--color", "--plain"},
		{"watch", "web-rollout", "--interval", "0s"},
		{"watch", "web-rollout", "--events", "-1"},
		{"watch"},
		{"status", "web-rollout", "--dashboard", "-o", "json"},
	} {
		cmd := NewRootCmd(opts)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Errorf("expected error for %v", args)
		}
	}
}

func TestStatusDashboardAndBackwardCompatibleStatus(t *testing.T) {
	opts, _, out := newWatchTestCLI(t, dashboardRollout())

	cmd := NewRootCmd(opts)
	cmd.SetArgs([]string{"status", "web-rollout", "--dashboard", "--plain"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status --dashboard error: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "Canary Weight   [########------------] 40% (step 1/4)") || !strings.Contains(got, "Recent Events") {
		t.Errorf("unexpected status --dashboard output:\n%s", got)
	}

	// status --watch --dashboard --until-complete on a non-terminal rollout exits once it is terminal.
	out.Reset()
	cmd = NewRootCmd(opts)
	cmd.SetArgs([]string{"status", "web-rollout"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status error: %v", err)
	}
	want := "Name:          web-rollout\n" +
		"Namespace:     default\n" +
		"Strategy:      Canary\n" +
		"Phase:         Analyzing\n" +
		"Progress:      " + renderProgressBar(40, 20) + " 40% (step 1/4)\n" +
		"Target:        Deployment/web\n" +
		"Stable Image:  web:v1\n" +
		"Canary Image:  web:v2\n" +
		"Paused/Abort:  paused=false abort=false\n" +
		"Failed Checks: 0\n" +
		"Last Analysis: prometheus error-rate 0.004 <= 0.01\n"
	got := out.String()
	if !strings.HasPrefix(got, want) {
		t.Errorf("plain status output changed.\n got:\n%s\nwant prefix:\n%s", got, want)
	}
	if strings.Contains(got, "Recent Events") || strings.Contains(got, "\033[") {
		t.Errorf("plain status output must not include dashboard content:\n%s", got)
	}
}

func TestStatusDashboardWatchUntilComplete(t *testing.T) {
	cr := dashboardRollout()
	cr.Status.Phase = rolloutv1alpha1.PhaseSucceeded
	opts, _, out := newWatchTestCLI(t, cr)
	cmd := NewRootCmd(opts)
	cmd.SetArgs([]string{"status", "web-rollout", "-w", "--dashboard", "--until-complete", "--plain"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status -w --dashboard error: %v", err)
	}
	if !strings.Contains(out.String(), "[ SUCCEEDED ]") {
		t.Errorf("unexpected output:\n%s", out.String())
	}
}
