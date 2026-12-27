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
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

// simulateDeploymentReadiness mimics the Deployment controller, which envtest does not run:
// every Deployment is reported fully rolled out and available at its desired replica count.
func simulateDeploymentReadiness(t *testing.T, c client.Client) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			var list appsv1.DeploymentList
			if err := c.List(ctx, &list, client.InNamespace("default")); err != nil {
				continue
			}
			for i := range list.Items {
				dep := &list.Items[i]
				want := int32(1)
				if dep.Spec.Replicas != nil {
					want = *dep.Spec.Replicas
				}
				st := dep.Status
				if st.ObservedGeneration == dep.Generation && st.Replicas == want && st.UpdatedReplicas == want && st.AvailableReplicas == want && st.ReadyReplicas == want {
					continue
				}
				dep.Status.ObservedGeneration = dep.Generation
				dep.Status.Replicas = want
				dep.Status.UpdatedReplicas = want
				dep.Status.AvailableReplicas = want
				dep.Status.ReadyReplicas = want
				_ = c.Status().Update(ctx, dep)
			}
		}
	}()
}

func int32PtrBG(v int32) *int32 { return &v }

func newBlueGreenRollout(name, target, route string, bg *rolloutv1alpha1.BlueGreenSpec) *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: target},
			CanaryImage: "app:v2",
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: route},
			},
			BlueGreen: bg,
		},
	}
}

func getRolloutBG(t *testing.T, c client.Client, name string) rolloutv1alpha1.CanaryRollout {
	t.Helper()
	var cur rolloutv1alpha1.CanaryRollout
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &cur); err != nil {
		t.Fatalf("get rollout %s: %v", name, err)
	}
	return cur
}

func bgStateOfTest(cur rolloutv1alpha1.CanaryRollout) rolloutv1alpha1.BlueGreenState {
	if cur.Status.BlueGreen == nil {
		return ""
	}
	return cur.Status.BlueGreen.State
}

func deploymentImageAndReplicas(t *testing.T, c client.Client, name string) (string, int32) {
	t.Helper()
	var dep appsv1.Deployment
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &dep); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return "", -1
		}
		t.Fatalf("get deployment %s: %v", name, err)
	}
	reps := int32(1)
	if dep.Spec.Replicas != nil {
		reps = *dep.Spec.Replicas
	}
	return dep.Spec.Template.Spec.Containers[0].Image, reps
}

func promoteBG(t *testing.T, c client.Client, name string) {
	t.Helper()
	cur := getRolloutBG(t, c, name)
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	cur.Annotations[PromoteAnnotation] = PromoteModeFull
	if err := c.Update(context.Background(), &cur); err != nil {
		t.Fatalf("annotate promote: %v", err)
	}
}

func TestBlueGreenEnvtest(t *testing.T) {
	c := startGatewayEnvTest(t)
	simulateDeploymentReadiness(t, c)
	ctx := context.Background()

	t.Run("manual promotion happy path keeps blue warm then scales it down", func(t *testing.T) {
		createSampleDeployment(t, c, "bg-app", "app:v1", 3)
		createHTTPRoute(t, c, "bg-route", "bg-app", "bg-rollout-canary")
		ro := newBlueGreenRollout("bg-rollout", "bg-app", "bg-route", &rolloutv1alpha1.BlueGreenSpec{
			ScaleDownDelaySeconds: int32PtrBG(4),
		})
		if err := c.Create(ctx, ro); err != nil {
			t.Fatalf("create: %v", err)
		}

		waitFor(t, 20*time.Second, "waiting for manual approval", func() (bool, error) {
			cur := getRolloutBG(t, c, "bg-rollout")
			return bgStateOfTest(cur) == rolloutv1alpha1.BlueGreenWaitingApproval && cur.Status.WaitingForApproval, nil
		})
		cur := getRolloutBG(t, c, "bg-rollout")
		if !cur.Status.BlueGreen.PreviewReady {
			t.Fatal("previewReady = false while waiting for approval")
		}
		if sw, cw := getRouteWeights(t, c, "bg-route"); sw != 100 || cw != 0 {
			t.Fatalf("weights before cutover = (%d, %d), want (100, 0)", sw, cw)
		}
		if img, reps := deploymentImageAndReplicas(t, c, "bg-rollout-canary"); img != "app:v2" || reps != 3 {
			t.Fatalf("preview deployment = (%s, %d), want (app:v2, 3)", img, reps)
		}
		if img, _ := deploymentImageAndReplicas(t, c, "bg-app"); img != "app:v1" {
			t.Fatalf("stable image before cutover = %s, want app:v1", img)
		}
		// Give the controller time to prove it does not auto-promote.
		time.Sleep(1500 * time.Millisecond)
		if cur := getRolloutBG(t, c, "bg-rollout"); bgStateOfTest(cur) != rolloutv1alpha1.BlueGreenWaitingApproval {
			t.Fatalf("state changed without promotion: %s", bgStateOfTest(cur))
		}

		promoteBG(t, c, "bg-rollout")
		waitFor(t, 20*time.Second, "cutover to green", func() (bool, error) {
			cur := getRolloutBG(t, c, "bg-rollout")
			return bgStateOfTest(cur) == rolloutv1alpha1.BlueGreenScaleDownDelay, nil
		})
		if sw, cw := getRouteWeights(t, c, "bg-route"); sw != 0 || cw != 100 {
			t.Fatalf("weights after cutover = (%d, %d), want (0, 100)", sw, cw)
		}
		cur = getRolloutBG(t, c, "bg-rollout")
		if cur.Status.BlueGreen.CutoverAt == nil || cur.Status.BlueGreen.ScaleDownAt == nil {
			t.Fatal("cutoverAt/scaleDownAt not recorded")
		}
		if cur.Status.CurrentWeight != 100 {
			t.Fatalf("currentWeight after cutover = %d, want 100", cur.Status.CurrentWeight)
		}
		if img, reps := deploymentImageAndReplicas(t, c, "bg-app"); img != "app:v1" || reps != 3 {
			t.Fatalf("previous revision during scale-down delay = (%s, %d), want warm (app:v1, 3)", img, reps)
		}

		waitFor(t, 25*time.Second, "Succeeded", func() (bool, error) {
			return getRolloutBG(t, c, "bg-rollout").Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
		})
		cur = getRolloutBG(t, c, "bg-rollout")
		if bgStateOfTest(cur) != rolloutv1alpha1.BlueGreenCompleted {
			t.Fatalf("final state = %s, want Completed", bgStateOfTest(cur))
		}
		if d := cur.Status.BlueGreen.ScaleDownAt.Sub(cur.Status.BlueGreen.CutoverAt.Time); d < 4*time.Second {
			t.Fatalf("scaleDownAt - cutoverAt = %s, want >= 4s", d)
		}
		if img, reps := deploymentImageAndReplicas(t, c, "bg-app"); img != "app:v2" || reps != 3 {
			t.Fatalf("stable after completion = (%s, %d), want (app:v2, 3)", img, reps)
		}
		if _, reps := deploymentImageAndReplicas(t, c, "bg-rollout-canary"); reps != 0 {
			t.Fatalf("preview replicas after completion = %d, want 0", reps)
		}
		if sw, cw := getRouteWeights(t, c, "bg-route"); sw != 100 || cw != 0 {
			t.Fatalf("weights after completion = (%d, %d), want (100, 0)", sw, cw)
		}
		if len(cur.Status.History) != 1 || cur.Status.History[0].Outcome != rolloutv1alpha1.OutcomeCompleted {
			t.Fatalf("history = %+v, want one Completed entry", cur.Status.History)
		}
	})

	t.Run("auto promotion cuts over without manual approval", func(t *testing.T) {
		createSampleDeployment(t, c, "bg-auto-app", "app:v1", 2)
		createHTTPRoute(t, c, "bg-auto-route", "bg-auto-app", "bg-auto-rollout-canary")
		ro := newBlueGreenRollout("bg-auto-rollout", "bg-auto-app", "bg-auto-route", &rolloutv1alpha1.BlueGreenSpec{
			AutoPromotionEnabled:  true,
			AutoPromotionSeconds:  int32PtrBG(2),
			ScaleDownDelaySeconds: int32PtrBG(1),
		})
		if err := c.Create(ctx, ro); err != nil {
			t.Fatalf("create: %v", err)
		}
		waitFor(t, 20*time.Second, "Succeeded", func() (bool, error) {
			return getRolloutBG(t, c, "bg-auto-rollout").Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
		})
		cur := getRolloutBG(t, c, "bg-auto-rollout")
		if cur.Status.BlueGreen == nil || cur.Status.BlueGreen.CutoverAt == nil {
			t.Fatal("cutoverAt not recorded for auto promotion")
		}
		if img, _ := deploymentImageAndReplicas(t, c, "bg-auto-app"); img != "app:v2" {
			t.Fatalf("stable image = %s, want app:v2", img)
		}
		if sw, cw := getRouteWeights(t, c, "bg-auto-route"); sw != 100 || cw != 0 {
			t.Fatalf("weights after completion = (%d, %d), want (100, 0)", sw, cw)
		}
	})

	t.Run("pre-promotion analysis failure never moves live traffic to green", func(t *testing.T) {
		createSampleDeployment(t, c, "bg-pre-app", "app:v1", 2)
		createHTTPRoute(t, c, "bg-pre-route", "bg-pre-app", "bg-pre-rollout-canary")
		tmpl := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "bg-pre-fail", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderHTTP,
				HTTP: &rolloutv1alpha1.HTTPProviderSpec{
					URL:            "http://127.0.0.1:1/healthz",
					Method:         "GET",
					ExpectedStatus: 200,
				},
			},
		}
		if err := c.Create(ctx, tmpl); err != nil {
			t.Fatalf("create template: %v", err)
		}
		ro := newBlueGreenRollout("bg-pre-rollout", "bg-pre-app", "bg-pre-route", &rolloutv1alpha1.BlueGreenSpec{
			AutoPromotionEnabled: true,
			PrePromotionAnalysis: &rolloutv1alpha1.AnalysisSpec{
				Templates:    []rolloutv1alpha1.MetricTemplateRef{{Name: "bg-pre-fail"}},
				FailureLimit: 1,
			},
		})
		if err := c.Create(ctx, ro); err != nil {
			t.Fatalf("create: %v", err)
		}

		var sawGreen atomic.Bool
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if _, cw := getRouteWeights(t, c, "bg-pre-route"); cw > 0 {
				sawGreen.Store(true)
			}
			if getRolloutBG(t, c, "bg-pre-rollout").Status.Phase == rolloutv1alpha1.PhaseDegraded {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		cur := getRolloutBG(t, c, "bg-pre-rollout")
		if cur.Status.Phase != rolloutv1alpha1.PhaseDegraded {
			t.Fatalf("phase = %s, want Degraded", cur.Status.Phase)
		}
		if sawGreen.Load() {
			t.Fatal("live traffic moved to green despite pre-promotion analysis failure")
		}
		if cur.Status.BlueGreen.CutoverAt != nil {
			t.Fatal("cutoverAt recorded despite pre-promotion failure")
		}
		if bgStateOfTest(cur) != rolloutv1alpha1.BlueGreenRolledBack {
			t.Fatalf("state = %s, want RolledBack", bgStateOfTest(cur))
		}
		if sw, cw := getRouteWeights(t, c, "bg-pre-route"); sw != 100 || cw != 0 {
			t.Fatalf("weights after rollback = (%d, %d), want (100, 0)", sw, cw)
		}
		if img, _ := deploymentImageAndReplicas(t, c, "bg-pre-app"); img != "app:v1" {
			t.Fatalf("stable image = %s, want app:v1", img)
		}
	})

	t.Run("post-promotion analysis failure during scale-down delay rolls back to warm blue", func(t *testing.T) {
		createSampleDeployment(t, c, "bg-post-app", "app:v1", 2)
		createHTTPRoute(t, c, "bg-post-route", "bg-post-app", "bg-post-rollout-canary")
		tmpl := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "bg-post-fail", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderHTTP,
				HTTP: &rolloutv1alpha1.HTTPProviderSpec{
					URL:            "http://127.0.0.1:1/healthz",
					Method:         "GET",
					ExpectedStatus: 200,
				},
			},
		}
		if err := c.Create(ctx, tmpl); err != nil {
			t.Fatalf("create template: %v", err)
		}
		ro := newBlueGreenRollout("bg-post-rollout", "bg-post-app", "bg-post-route", &rolloutv1alpha1.BlueGreenSpec{
			AutoPromotionEnabled:  true,
			ScaleDownDelaySeconds: int32PtrBG(60),
			PostPromotionAnalysis: &rolloutv1alpha1.AnalysisSpec{
				Templates:    []rolloutv1alpha1.MetricTemplateRef{{Name: "bg-post-fail"}},
				FailureLimit: 1,
			},
		})
		if err := c.Create(ctx, ro); err != nil {
			t.Fatalf("create: %v", err)
		}
		waitFor(t, 20*time.Second, "cutover", func() (bool, error) {
			return bgCutOver(&rolloutv1alpha1.CanaryRollout{Status: getRolloutBG(t, c, "bg-post-rollout").Status}), nil
		})
		waitFor(t, 20*time.Second, "Degraded after post-promotion failure", func() (bool, error) {
			return getRolloutBG(t, c, "bg-post-rollout").Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
		})
		if sw, cw := getRouteWeights(t, c, "bg-post-route"); sw != 100 || cw != 0 {
			t.Fatalf("weights after post-promotion rollback = (%d, %d), want (100, 0)", sw, cw)
		}
		if img, reps := deploymentImageAndReplicas(t, c, "bg-post-app"); img != "app:v1" || reps != 2 {
			t.Fatalf("blue revision after rollback = (%s, %d), want (app:v1, 2)", img, reps)
		}
		cur := getRolloutBG(t, c, "bg-post-rollout")
		if bgStateOfTest(cur) != rolloutv1alpha1.BlueGreenRolledBack || cur.Status.CurrentWeight != 0 {
			t.Fatalf("state/weight = %s/%d, want RolledBack/0", bgStateOfTest(cur), cur.Status.CurrentWeight)
		}
		if len(cur.Status.History) != 1 || cur.Status.History[0].Outcome != rolloutv1alpha1.OutcomeRolledBack {
			t.Fatalf("history = %+v, want one RolledBack entry", cur.Status.History)
		}
	})
}
