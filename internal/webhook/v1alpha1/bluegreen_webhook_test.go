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

func bgWebhookRollout(name string, bg *rolloutv1alpha1.BlueGreenSpec, steps ...rolloutv1alpha1.CanaryStep) *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: name + "-app"},
			CanaryImage: "app:v2",
			Steps:       steps,
			BlueGreen:   bg,
		},
	}
}

func TestBlueGreenWebhookValidationAndDefaults(t *testing.T) {
	c := startWebhookEnvTest(t)
	ctx := context.Background()

	t.Run("blue-green without steps is accepted and defaulted", func(t *testing.T) {
		cr := bgWebhookRollout("bg-wh-ok", &rolloutv1alpha1.BlueGreenSpec{
			PrePromotionAnalysis: &rolloutv1alpha1.AnalysisSpec{Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "smoke"}}},
		})
		if err := c.Create(ctx, cr); err != nil {
			t.Fatalf("create blue-green rollout: %v", err)
		}
		if cr.Spec.BlueGreen.ScaleDownDelaySeconds == nil || *cr.Spec.BlueGreen.ScaleDownDelaySeconds != 30 {
			t.Fatalf("scaleDownDelaySeconds default = %v, want 30", cr.Spec.BlueGreen.ScaleDownDelaySeconds)
		}
		if cr.Spec.BlueGreen.PrePromotionAnalysis.FailureLimit != 3 {
			t.Fatalf("prePromotionAnalysis failureLimit default = %d, want 3", cr.Spec.BlueGreen.PrePromotionAnalysis.FailureLimit)
		}
	})

	t.Run("blue-green with canary steps is rejected", func(t *testing.T) {
		cr := bgWebhookRollout("bg-wh-steps", &rolloutv1alpha1.BlueGreenSpec{}, rolloutv1alpha1.CanaryStep{SetWeight: 100})
		err := c.Create(ctx, cr)
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutual exclusion rejection, got %v", err)
		}
	})

	t.Run("canary without steps is rejected", func(t *testing.T) {
		cr := bgWebhookRollout("bg-wh-nosteps", nil)
		err := c.Create(ctx, cr)
		if err == nil || !strings.Contains(err.Error(), "steps") {
			t.Fatalf("expected missing steps rejection, got %v", err)
		}
	})

	t.Run("autoPromotionSeconds without autoPromotionEnabled is rejected", func(t *testing.T) {
		secs := int32(10)
		cr := bgWebhookRollout("bg-wh-auto", &rolloutv1alpha1.BlueGreenSpec{AutoPromotionSeconds: &secs})
		err := c.Create(ctx, cr)
		if err == nil || !strings.Contains(err.Error(), "autoPromotionSeconds requires autoPromotionEnabled") {
			t.Fatalf("expected autoPromotionSeconds rejection, got %v", err)
		}
	})
}
