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

package controller

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

func TestBlueGreenCELValidationWithoutWebhooks(t *testing.T) {
	c, dyn := startCELEnv(t)
	ctx := context.Background()

	rejected := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil {
			t.Fatalf("expected rejection containing %q, got nil", want)
		}
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected Invalid error containing %q, got: %v", want, err)
		}
	}

	bg := baseRollout("cel-bg-valid")
	bg.Spec.Steps = nil
	bg.Spec.BlueGreen = &rolloutv1alpha1.BlueGreenSpec{PreviewService: "cel-bg-preview"}
	if err := c.Create(ctx, bg); err != nil {
		t.Fatalf("create valid blue-green rollout: %v", err)
	}
	if bg.Spec.BlueGreen.ScaleDownDelaySeconds == nil || *bg.Spec.BlueGreen.ScaleDownDelaySeconds != 30 {
		t.Fatalf("CRD default scaleDownDelaySeconds = %v, want 30", bg.Spec.BlueGreen.ScaleDownDelaySeconds)
	}

	both := baseRollout("cel-bg-both")
	both.Spec.BlueGreen = &rolloutv1alpha1.BlueGreenSpec{}
	rejected(t, c.Create(ctx, both), "spec.blueGreen and spec.steps are mutually exclusive")

	none := baseRollout("cel-bg-none")
	none.Spec.Steps = nil
	rejected(t, c.Create(ctx, none), "steps is required unless spec.blueGreen is set")

	secs := int32(5)
	auto := baseRollout("cel-bg-auto")
	auto.Spec.Steps = nil
	auto.Spec.BlueGreen = &rolloutv1alpha1.BlueGreenSpec{AutoPromotionSeconds: &secs}
	rejected(t, c.Create(ctx, auto), "autoPromotionSeconds requires autoPromotionEnabled")

	// Existing canary manifests without spec.blueGreen remain valid.
	if err := c.Create(ctx, baseRollout("cel-bg-canary")); err != nil {
		t.Fatalf("create plain canary rollout: %v", err)
	}

	// v1beta1 carries the same rules.
	betaRes := dyn.Resource(schema.GroupVersionResource{Group: "rollout.kayd.dev", Version: "v1beta1", Resource: "canaryrollouts"}).Namespace("default")
	_, err := betaRes.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "rollout.kayd.dev/v1beta1",
		"kind":       "CanaryRollout",
		"metadata":   map[string]any{"name": "cel-bg-beta-both"},
		"spec": map[string]any{
			"targetRef":   map[string]any{"name": "x"},
			"canaryImage": "app:v2",
			"steps":       []any{map[string]any{"setWeight": int64(100)}},
			"blueGreen":   map[string]any{},
		},
	}}, metav1.CreateOptions{})
	rejected(t, err, "spec.blueGreen and spec.steps are mutually exclusive")

	// Round trip the blue-green object through v1beta1 and back to v1alpha1.
	var beta rolloutv1beta1.CanaryRollout
	if err := c.Get(ctx, types.NamespacedName{Name: "cel-bg-valid", Namespace: "default"}, &beta); err != nil {
		t.Fatalf("get as v1beta1: %v", err)
	}
	if beta.Spec.BlueGreen == nil || beta.Spec.BlueGreen.PreviewService != "cel-bg-preview" {
		t.Fatalf("v1beta1 read lost blueGreen: %+v", beta.Spec.BlueGreen)
	}
	var alpha rolloutv1alpha1.CanaryRollout
	if err := c.Get(ctx, types.NamespacedName{Name: "cel-bg-valid", Namespace: "default"}, &alpha); err != nil {
		t.Fatalf("get as v1alpha1: %v", err)
	}
	if alpha.Spec.BlueGreen == nil || alpha.Spec.BlueGreen.PreviewService != "cel-bg-preview" || len(alpha.Spec.Steps) != 0 {
		t.Fatalf("v1alpha1 read lost blueGreen: %+v steps=%v", alpha.Spec.BlueGreen, alpha.Spec.Steps)
	}
}
