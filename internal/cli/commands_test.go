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
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/controller"
)

func newTestCLI(t *testing.T, objs ...client.Object) (*Options, client.Client, *bytes.Buffer) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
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

func sampleRollout(ns, name string) *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         ns,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-5 * time.Minute)),
		},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "web"},
			CanaryImage: "web:v2",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 25},
				{SetWeight: 100},
			},
		},
		Status: rolloutv1alpha1.CanaryRolloutStatus{
			Phase:               rolloutv1alpha1.PhaseAnalyzing,
			CurrentStepIndex:    0,
			CurrentWeight:       25,
			StableImage:         "web:v1",
			CanaryImage:         "web:v2",
			LastAnalysisMessage: "all 1 templates passed",
			Conditions: []metav1.Condition{
				{
					Type:    controller.ConditionProgressing,
					Status:  metav1.ConditionTrue,
					Reason:  "StepWeightApplied",
					Message: "Applied step 0",
				},
			},
		},
	}
}

func TestListAndStatusFormatting(t *testing.T) {
	opts, _, out := newTestCLI(t, sampleRollout("default", "web-rollout"), sampleRollout("prod", "api-rollout"))

	t.Run("list table default namespace", func(t *testing.T) {
		out.Reset()
		cmd := NewRootCmd(opts)
		cmd.SetArgs([]string{"list"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("list error: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "web-rollout") || strings.Contains(got, "api-rollout") {
			t.Fatalf("unexpected list output:\n%s", got)
		}
	})

	t.Run("list all namespaces json", func(t *testing.T) {
		out.Reset()
		cmd := NewRootCmd(opts)
		cmd.SetArgs([]string{"list", "-A", "-o", "json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("list -A -o json error: %v", err)
		}
		var parsed rolloutv1alpha1.CanaryRolloutList
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("unmarshal json: %v", err)
		}
		if len(parsed.Items) != 2 {
			t.Fatalf("got %d items, want 2", len(parsed.Items))
		}
	})

	t.Run("status table and yaml", func(t *testing.T) {
		out.Reset()
		cmd := NewRootCmd(opts)
		cmd.SetArgs([]string{"status", "web-rollout"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("status error: %v", err)
		}
		got := out.String()
		for _, want := range []string{"web-rollout", "Analyzing", "25%", "all 1 templates passed", "Progressing"} {
			if !strings.Contains(got, want) {
				t.Fatalf("status output missing %q:\n%s", want, got)
			}
		}

		out.Reset()
		cmd = NewRootCmd(opts)
		cmd.SetArgs([]string{"status", "web-rollout", "-o", "yaml"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("status yaml error: %v", err)
		}
		if !strings.Contains(out.String(), "canaryImage: web:v2") {
			t.Fatalf("unexpected yaml output:\n%s", out.String())
		}
	})

	t.Run("invalid output format rejected", func(t *testing.T) {
		cmd := NewRootCmd(opts)
		cmd.SetArgs([]string{"list", "-o", "xml"})
		if err := cmd.Execute(); err == nil {
			t.Fatal("expected error for invalid output format")
		}
	})

	t.Run("version command", func(t *testing.T) {
		out.Reset()
		cmd := NewRootCmd(opts)
		cmd.SetArgs([]string{"version"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("version error: %v", err)
		}
		if !strings.Contains(out.String(), "kubectl-rolloutguard version") {
			t.Fatalf("unexpected version output: %s", out.String())
		}
	})
}

func TestPauseResumePromoteAbortCommands(t *testing.T) {
	opts, fc, out := newTestCLI(t, sampleRollout("default", "web-rollout"))
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "default", Name: "web-rollout"}

	run := func(args ...string) {
		t.Helper()
		out.Reset()
		cmd := NewRootCmd(opts)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("cmd %v failed: %v", args, err)
		}
	}

	run("pause", "web-rollout")
	var cr rolloutv1alpha1.CanaryRollout
	_ = fc.Get(ctx, key, &cr)
	if !cr.Spec.Paused {
		t.Fatal("expected Spec.Paused=true after pause")
	}

	run("resume", "web-rollout")
	_ = fc.Get(ctx, key, &cr)
	if cr.Spec.Paused {
		t.Fatal("expected Spec.Paused=false after resume")
	}

	run("pause", "web-rollout")
	run("promote", "web-rollout")
	_ = fc.Get(ctx, key, &cr)
	if cr.Annotations[controller.PromoteAnnotation] != controller.PromoteModeStep || cr.Spec.Paused {
		t.Fatalf("after step promote: annotations=%v paused=%v", cr.Annotations, cr.Spec.Paused)
	}

	run("promote", "web-rollout", "--full")
	_ = fc.Get(ctx, key, &cr)
	if cr.Annotations[controller.PromoteAnnotation] != controller.PromoteModeFull {
		t.Fatalf("after full promote: annotations=%v", cr.Annotations)
	}

	run("pause", "web-rollout")
	run("abort", "web-rollout")
	_ = fc.Get(ctx, key, &cr)
	if !cr.Spec.Abort || cr.Spec.Paused {
		t.Fatalf("after abort on paused rollout: abort=%v paused=%v, want abort=true paused=false", cr.Spec.Abort, cr.Spec.Paused)
	}
}
