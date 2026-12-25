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
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigsyaml "sigs.k8s.io/yaml"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func rolloutWithHistory() *rolloutv1alpha1.CanaryRollout {
	cr := sampleRollout("default", "web-rollout")
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	s1 := metav1.NewTime(t0)
	s2 := metav1.NewTime(t0.Add(time.Hour))
	cr.Status.History = []rolloutv1alpha1.RolloutHistoryEntry{
		{
			Revision: 1, Image: "web:v2", PreviousImage: "web:v1", Outcome: rolloutv1alpha1.OutcomeCompleted,
			StartedAt: &s1, FinishedAt: metav1.NewTime(t0.Add(90 * time.Second)), FinalStepIndex: 2,
			Reason: "RolloutSucceeded", Message: "Promoted Deployment web to web:v2",
		},
		{
			Revision: 2, Image: "web:v3", PreviousImage: "web:v2", Outcome: rolloutv1alpha1.OutcomeRolledBack,
			StartedAt: &s2, FinishedAt: metav1.NewTime(t0.Add(time.Hour + 45*time.Second)), FinalStepIndex: 0,
			Reason: "AnalysisFailed", Message: "Rolled back to stable image web:v2",
		},
	}
	return cr
}

func runCLI(t *testing.T, opts *Options, args ...string) error {
	t.Helper()
	cmd := NewRootCmd(opts)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestHistoryCommand_Table(t *testing.T) {
	opts, _, out := newTestCLI(t, rolloutWithHistory())
	if err := runCLI(t, opts, "history", "web-rollout"); err != nil {
		t.Fatalf("history error: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"REVISION", "OUTCOME", "IMAGE TRANSITION", "DURATION", "FINISHED", "REASON",
		"Completed", "web:v1 -> web:v2", "1m30s", "2026-12-20T10:01:30Z", "RolloutSucceeded",
		"RolledBack", "web:v2 -> web:v3", "45s", "AnalysisFailed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("expected table output to contain %q, got:\n%s", want, got)
		}
	}
}

func TestHistoryCommand_JSONAndYAML(t *testing.T) {
	opts, _, out := newTestCLI(t, rolloutWithHistory())
	if err := runCLI(t, opts, "history", "web-rollout", "-o", "json"); err != nil {
		t.Fatalf("history -o json error: %v", err)
	}
	var entries []rolloutv1alpha1.RolloutHistoryEntry
	if err := json.Unmarshal(out.Bytes(), &entries); err != nil {
		t.Fatalf("json output invalid: %v\n%s", err, out.String())
	}
	if len(entries) != 2 || entries[0].Revision != 1 || entries[1].Outcome != rolloutv1alpha1.OutcomeRolledBack {
		t.Fatalf("unexpected json history: %+v", entries)
	}

	opts, _, out = newTestCLI(t, rolloutWithHistory())
	if err := runCLI(t, opts, "history", "web-rollout", "-o", "yaml"); err != nil {
		t.Fatalf("history -o yaml error: %v", err)
	}
	entries = nil
	if err := sigsyaml.Unmarshal(out.Bytes(), &entries); err != nil {
		t.Fatalf("yaml output invalid: %v\n%s", err, out.String())
	}
	if len(entries) != 2 || entries[1].Revision != 2 || entries[1].PreviousImage != "web:v2" {
		t.Fatalf("unexpected yaml history: %+v", entries)
	}

	opts, _, _ = newTestCLI(t, rolloutWithHistory())
	if err := runCLI(t, opts, "history", "web-rollout", "-o", "xml"); err == nil {
		t.Fatalf("expected error for unsupported output format")
	}
}

func TestHistoryCommand_EmptyStateAndNamespace(t *testing.T) {
	opts, _, out := newTestCLI(t, sampleRollout("default", "web-rollout"), sampleRollout("prod", "api-rollout"))
	if err := runCLI(t, opts, "history", "web-rollout"); err != nil {
		t.Fatalf("history error: %v", err)
	}
	if !strings.Contains(out.String(), "No rollout history recorded for web-rollout yet.") {
		t.Fatalf("expected empty-state message, got:\n%s", out.String())
	}

	opts, _, out = newTestCLI(t, sampleRollout("prod", "api-rollout"))
	if err := runCLI(t, opts, "history", "api-rollout", "-n", "prod", "-o", "json"); err != nil {
		t.Fatalf("history -n prod error: %v", err)
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("expected empty JSON array, got %q", out.String())
	}

	opts, _, _ = newTestCLI(t, sampleRollout("prod", "api-rollout"))
	if err := runCLI(t, opts, "history", "api-rollout"); err == nil {
		t.Fatalf("expected not found error when namespace defaults to default")
	}

	opts, _, _ = newTestCLI(t)
	if err := runCLI(t, opts, "history"); err == nil {
		t.Fatalf("expected error when name argument is missing")
	}
}
