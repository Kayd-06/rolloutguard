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
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

func TestGatewayHeaderRouting_DarkLaunchAndManualGate_Promote(t *testing.T) {
	c := startGatewayEnvTest(t)
	ctx := context.Background()

	createSampleDeployment(t, c, "dark-app", "nginx:1.25", 2)
	createHTTPRoute(t, c, "dark-route", "dark-app", "dark-rollout-canary")

	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "dark-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "dark-app"},
			CanaryImage: "nginx:1.26",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 0, ManualGate: true},
				{SetWeight: 50, Pause: &metav1.Duration{Duration: 50 * time.Millisecond}},
				{SetWeight: 100},
			},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "dark-route"},
				HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{
					HeaderName:  "X-Canary",
					HeaderValue: "always",
				},
			},
		},
	}
	if err := c.Create(ctx, rollout); err != nil {
		t.Fatalf("create CanaryRollout: %v", err)
	}

	// Wait until rollout holds at step 0 (0% public weight, WaitingForApproval=true).
	waitFor(t, 15*time.Second, "rollout waiting at dark-launch manual gate", func() (bool, error) {
		var r rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, types.NamespacedName{Name: "dark-rollout", Namespace: "default"}, &r); err != nil {
			return false, nil
		}
		return r.Status.Phase == rolloutv1alpha1.PhaseAnalyzing &&
			r.Status.CurrentStepIndex == 0 &&
			r.Status.CurrentWeight == 0 &&
			r.Status.WaitingForApproval &&
			meta.IsStatusConditionTrue(r.Status.Conditions, ConditionManualGate), nil
	})

	// Verify HTTPRoute has managed header-match rule (100 to canary) + 100/0 public split.
	var route gatewayv1.HTTPRoute
	if err := c.Get(ctx, types.NamespacedName{Name: "dark-route", Namespace: "default"}, &route); err != nil {
		t.Fatalf("get HTTPRoute: %v", err)
	}
	if len(route.Spec.Rules) != 2 {
		t.Fatalf("expected 2 HTTPRoute rules (header + weighted), got %d", len(route.Spec.Rules))
	}
	if !traffic.IsManagedHeaderRule(&route.Spec.Rules[0]) {
		t.Fatalf("expected rule[0] to be managed header rule")
	}
	hdr := route.Spec.Rules[0].Matches[0].Headers[0]
	if string(hdr.Name) != "X-Canary" || hdr.Value != "always" {
		t.Fatalf("unexpected header match: %+v", hdr)
	}
	if *route.Spec.Rules[0].BackendRefs[0].Weight != 100 {
		t.Fatalf("expected header rule weight=100, got %d", *route.Spec.Rules[0].BackendRefs[0].Weight)
	}
	pubRefs := route.Spec.Rules[1].BackendRefs
	if *pubRefs[0].Weight != 100 || *pubRefs[1].Weight != 0 {
		t.Fatalf("expected public split 100/0 during dark launch, got %d/%d", *pubRefs[0].Weight, *pubRefs[1].Weight)
	}

	// Verify canary Deployment has >= 1 replica during 0% dark launch.
	var canary appsv1.Deployment
	if err := c.Get(ctx, types.NamespacedName{Name: CanaryDeploymentName("dark-rollout"), Namespace: "default"}, &canary); err != nil {
		t.Fatalf("get canary Deployment: %v", err)
	}
	if canary.Spec.Replicas == nil || *canary.Spec.Replicas < 1 {
		t.Fatalf("expected canary replicas >= 1 during dark launch, got %v", canary.Spec.Replicas)
	}

	// Confirm the rollout stays held at step 0 without advancing on its own.
	time.Sleep(250 * time.Millisecond)
	var held rolloutv1alpha1.CanaryRollout
	if err := c.Get(ctx, types.NamespacedName{Name: "dark-rollout", Namespace: "default"}, &held); err != nil {
		t.Fatalf("get held rollout: %v", err)
	}
	if held.Status.CurrentStepIndex != 0 || !held.Status.WaitingForApproval {
		t.Fatalf("expected rollout to remain held at step 0, got step=%d waiting=%v", held.Status.CurrentStepIndex, held.Status.WaitingForApproval)
	}

	// Unlock gate via promote=step annotation (same mechanism as kubectl rolloutguard promote).
	if held.Annotations == nil {
		held.Annotations = map[string]string{}
	}
	held.Annotations[PromoteAnnotation] = PromoteModeStep
	if err := c.Update(ctx, &held); err != nil {
		t.Fatalf("annotate promote=step: %v", err)
	}

	// Rollout must progress through steps 1 & 2 and finish Succeeded.
	waitFor(t, 20*time.Second, "rollout Succeeded after manual gate promotion", func() (bool, error) {
		var r rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, types.NamespacedName{Name: "dark-rollout", Namespace: "default"}, &r); err != nil {
			return false, nil
		}
		return r.Status.Phase == rolloutv1alpha1.PhaseSucceeded && !r.Status.WaitingForApproval, nil
	})

	// Verify header rule is cleanly removed, weights reset to 100/0, and canary scaled to 0.
	if err := c.Get(ctx, types.NamespacedName{Name: "dark-route", Namespace: "default"}, &route); err != nil {
		t.Fatalf("get HTTPRoute after Succeeded: %v", err)
	}
	if len(route.Spec.Rules) != 1 {
		t.Fatalf("expected 1 rule after Succeeded (header rule removed), got %d", len(route.Spec.Rules))
	}
	if *route.Spec.Rules[0].BackendRefs[0].Weight != 100 || *route.Spec.Rules[0].BackendRefs[1].Weight != 0 {
		t.Fatalf("expected 100/0 after Succeeded, got %d/%d", *route.Spec.Rules[0].BackendRefs[0].Weight, *route.Spec.Rules[0].BackendRefs[1].Weight)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: CanaryDeploymentName("dark-rollout"), Namespace: "default"}, &canary); err != nil {
		t.Fatalf("get canary after Succeeded: %v", err)
	}
	if *canary.Spec.Replicas != 0 {
		t.Fatalf("expected canary replicas=0 after Succeeded, got %d", *canary.Spec.Replicas)
	}
}

func TestGatewayHeaderRouting_ManualGate_Abort(t *testing.T) {
	c := startGatewayEnvTest(t)
	ctx := context.Background()

	createSampleDeployment(t, c, "abort-app", "nginx:1.25", 2)
	createHTTPRoute(t, c, "abort-route", "abort-app", "abort-rollout-canary")

	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "abort-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "abort-app"},
			CanaryImage: "nginx:1.26",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 0, ManualGate: true},
				{SetWeight: 100},
			},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "abort-route"},
				HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{
					HeaderName:  "X-QA",
					HeaderValue: "true",
				},
			},
		},
	}
	if err := c.Create(ctx, rollout); err != nil {
		t.Fatalf("create CanaryRollout: %v", err)
	}

	waitFor(t, 15*time.Second, "rollout waiting at manual gate before abort", func() (bool, error) {
		var r rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, types.NamespacedName{Name: "abort-rollout", Namespace: "default"}, &r); err != nil {
			return false, nil
		}
		return r.Status.WaitingForApproval, nil
	})

	// Trigger manual abort while waiting at gate.
	var r rolloutv1alpha1.CanaryRollout
	if err := c.Get(ctx, types.NamespacedName{Name: "abort-rollout", Namespace: "default"}, &r); err != nil {
		t.Fatalf("get rollout: %v", err)
	}
	r.Spec.Abort = true
	if err := c.Update(ctx, &r); err != nil {
		t.Fatalf("set spec.abort=true: %v", err)
	}

	waitFor(t, 15*time.Second, "rollout Degraded after abort from manual gate", func() (bool, error) {
		var cur rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, types.NamespacedName{Name: "abort-rollout", Namespace: "default"}, &cur); err != nil {
			return false, nil
		}
		return cur.Status.Phase == rolloutv1alpha1.PhaseDegraded &&
			!cur.Status.WaitingForApproval &&
			!meta.IsStatusConditionTrue(cur.Status.Conditions, ConditionManualGate), nil
	})

	var route gatewayv1.HTTPRoute
	if err := c.Get(ctx, types.NamespacedName{Name: "abort-route", Namespace: "default"}, &route); err != nil {
		t.Fatalf("get HTTPRoute: %v", err)
	}
	if len(route.Spec.Rules) != 1 {
		t.Fatalf("expected managed header rule removed on abort, got %d rules", len(route.Spec.Rules))
	}
	if *route.Spec.Rules[0].BackendRefs[0].Weight != 100 || *route.Spec.Rules[0].BackendRefs[1].Weight != 0 {
		t.Fatalf("expected 100/0 after abort, got %d/%d", *route.Spec.Rules[0].BackendRefs[0].Weight, *route.Spec.Rules[0].BackendRefs[1].Weight)
	}

	var canary appsv1.Deployment
	if err := c.Get(ctx, types.NamespacedName{Name: CanaryDeploymentName("abort-rollout"), Namespace: "default"}, &canary); err != nil {
		t.Fatalf("get canary: %v", err)
	}
	if *canary.Spec.Replicas != 0 {
		t.Fatalf("expected canary replicas=0 after abort, got %d", *canary.Spec.Replicas)
	}
}

func TestGatewayHeaderRouting_ManualGate_SLOBreachRollback(t *testing.T) {
	c := startGatewayEnvTest(t)
	ctx := context.Background()

	// Start with healthy Prometheus metric (0.01 <= 0.05), then flip to unhealthy (0.50 > 0.05) while waiting at gate.
	var unhealthy atomic.Bool
	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		val := "0.01"
		if unhealthy.Load() {
			val = "0.50"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,%q]}]}}`, val)
	}))
	defer promSrv.Close()

	createSampleDeployment(t, c, "slo-gate-app", "nginx:1.25", 2)
	createHTTPRoute(t, c, "slo-gate-route", "slo-gate-app", "slo-gate-rollout-canary")

	maxErr := "0.05"
	mt := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "gate-error-rate", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address: promSrv.URL,
				Query:   "sum(rate(http_errors[1m]))",
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{MaxValue: &maxErr},
		},
	}
	if err := c.Create(ctx, mt); err != nil {
		t.Fatalf("create MetricTemplate: %v", err)
	}

	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "slo-gate-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "slo-gate-app"},
			CanaryImage: "nginx:1.26-bad",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 0, ManualGate: true},
				{SetWeight: 100},
			},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "slo-gate-route"},
				HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{
					HeaderName:  "X-Canary",
					HeaderValue: "qa",
				},
			},
			Analysis: &rolloutv1alpha1.AnalysisSpec{
				Templates:    []rolloutv1alpha1.MetricTemplateRef{{Name: "gate-error-rate"}},
				FailureLimit: 2,
			},
		},
	}
	if err := c.Create(ctx, rollout); err != nil {
		t.Fatalf("create CanaryRollout: %v", err)
	}

	waitFor(t, 15*time.Second, "rollout waiting at manual gate with healthy SLO", func() (bool, error) {
		var r rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, types.NamespacedName{Name: "slo-gate-rollout", Namespace: "default"}, &r); err != nil {
			return false, nil
		}
		return r.Status.WaitingForApproval && r.Status.FailedChecks == 0, nil
	})

	// Flip Prometheus to unhealthy while waiting at the manual gate — controller must auto-rollback!
	unhealthy.Store(true)

	waitFor(t, 15*time.Second, "rollout Degraded after SLO breach while waiting at manual gate", func() (bool, error) {
		var r rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, types.NamespacedName{Name: "slo-gate-rollout", Namespace: "default"}, &r); err != nil {
			return false, nil
		}
		return r.Status.Phase == rolloutv1alpha1.PhaseDegraded &&
			!r.Status.WaitingForApproval &&
			r.Status.FailedChecks >= 2, nil
	})

	var route gatewayv1.HTTPRoute
	if err := c.Get(ctx, types.NamespacedName{Name: "slo-gate-route", Namespace: "default"}, &route); err != nil {
		t.Fatalf("get HTTPRoute: %v", err)
	}
	if len(route.Spec.Rules) != 1 {
		t.Fatalf("expected managed header rule removed on SLO rollback, got %d rules", len(route.Spec.Rules))
	}
}
