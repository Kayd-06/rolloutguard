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

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func TestStatusShowsStatisticalAnalysis(t *testing.T) {
	cr := sampleRollout("default", "stats-rollout")
	cr.Status.LastStatisticalAnalysis = &rolloutv1alpha1.StatisticalAnalysisResult{
		Template: "latency", Method: "mannWhitneyU", Direction: "lowerIsBetter", Verdict: "Fail",
		PValue: "0.0012", EffectSize: "0.84", BaselineSamples: 20, CanarySamples: 20,
	}
	opts, _, out := newTestCLI(t, cr)
	cmd := NewRootCmd(opts)
	cmd.SetArgs([]string{"status", "stats-rollout"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status error: %v", err)
	}
	if want := "Statistical:   latency (mannWhitneyU Fail): p=0.0012, effect=0.84, n=20/20"; !strings.Contains(out.String(), want) {
		t.Fatalf("status output missing %q:\n%s", want, out.String())
	}

	plain := sampleRollout("default", "plain-rollout")
	opts, _, out = newTestCLI(t, plain)
	cmd = NewRootCmd(opts)
	cmd.SetArgs([]string{"status", "plain-rollout"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status error: %v", err)
	}
	if strings.Contains(out.String(), "Statistical:") {
		t.Fatalf("status without statistical analysis should not print Statistical line:\n%s", out.String())
	}
}

func TestFormatStatisticalStatus(t *testing.T) {
	got := formatStatisticalStatus(&rolloutv1alpha1.StatisticalAnalysisResult{Method: "welchT", Verdict: "Inconclusive", BaselineSamples: 12, CanarySamples: 4})
	if got != "welchT Inconclusive: p=n/a, effect=n/a, n=12/4" {
		t.Fatalf("unexpected format: %q", got)
	}
}
