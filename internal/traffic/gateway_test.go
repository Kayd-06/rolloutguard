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

package traffic

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func int32Ptr(v int32) *int32 { return &v }

func makeTestHTTPRoute(name, ns, stableSvc, canarySvc string, stableW, canaryW int32) *gatewayv1.HTTPRoute {
	port := gatewayv1.PortNumber(80)
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			Rules: []gatewayv1.HTTPRouteRule{
				{
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Name: gatewayv1.ObjectName(stableSvc),
									Port: &port,
								},
								Weight: int32Ptr(stableW),
							},
						},
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Name: gatewayv1.ObjectName(canarySvc),
									Port: &port,
								},
								Weight: int32Ptr(canaryW),
							},
						},
					},
				},
			},
		},
	}
}

func TestResolveServiceNames(t *testing.T) {
	r := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "api-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef: rolloutv1alpha1.TargetDeploymentRef{Name: "api"},
		},
	}
	s, c := ResolveServiceNames(r)
	if s != "api" || c != "api-rollout-canary" {
		t.Fatalf("defaults = (%q, %q), want (api, api-rollout-canary)", s, c)
	}

	r.Spec.TrafficRouting = &rolloutv1alpha1.TrafficRoutingSpec{
		StableServiceName: "api-stable-svc",
		CanaryServiceName: "api-canary-svc",
	}
	s, c = ResolveServiceNames(r)
	if s != "api-stable-svc" || c != "api-canary-svc" {
		t.Fatalf("custom = (%q, %q), want (api-stable-svc, api-canary-svc)", s, c)
	}
}

func TestApplyHTTPRouteWeights(t *testing.T) {
	route := makeTestHTTPRoute("r", "default", "svc-stable", "svc-canary", 100, 0)
	ms, mc := ApplyHTTPRouteWeights(route, "svc-stable", "svc-canary", 75, 25)
	if !ms || !mc {
		t.Fatalf("matched = (%v, %v), want (true, true)", ms, mc)
	}
	if *route.Spec.Rules[0].BackendRefs[0].Weight != 75 {
		t.Fatalf("stable weight = %d, want 75", *route.Spec.Rules[0].BackendRefs[0].Weight)
	}
	if *route.Spec.Rules[0].BackendRefs[1].Weight != 25 {
		t.Fatalf("canary weight = %d, want 25", *route.Spec.Rules[0].BackendRefs[1].Weight)
	}

	// Missing canary service should report matchedCanary=false.
	ms, mc = ApplyHTTPRouteWeights(route, "svc-stable", "other-canary", 50, 50)
	if !ms || mc {
		t.Fatalf("missing canary matched = (%v, %v), want (true, false)", ms, mc)
	}
}

func TestGatewayAPIRouterSetWeightAndReset(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = rolloutv1alpha1.AddToScheme(scheme)
	_ = gatewayv1.Install(scheme)

	stable := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
	}
	canary := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web-rollout-canary", Namespace: "default"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(0)},
	}
	route := makeTestHTTPRoute("web-route", "default", "web", "web-rollout-canary", 100, 0)
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "web-rollout",
			Namespace:   "default",
			Annotations: map[string]string{baselineReplicasAnnotation: "3"},
		},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef: rolloutv1alpha1.TargetDeploymentRef{Name: "web"},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "web-route"},
			},
		},
	}

	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stable, canary, route, rollout).Build()
	router := NewGatewayAPIRouter(fc)

	ctx := context.Background()
	if err := router.SetWeight(ctx, rollout, stable, canary, 25); err != nil {
		t.Fatalf("SetWeight(25) error: %v", err)
	}

	var updatedRoute gatewayv1.HTTPRoute
	if err := fc.Get(ctx, types.NamespacedName{Name: "web-route", Namespace: "default"}, &updatedRoute); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if *updatedRoute.Spec.Rules[0].BackendRefs[0].Weight != 75 || *updatedRoute.Spec.Rules[0].BackendRefs[1].Weight != 25 {
		t.Fatalf("weights = (%d, %d), want (75, 25)",
			*updatedRoute.Spec.Rules[0].BackendRefs[0].Weight, *updatedRoute.Spec.Rules[0].BackendRefs[1].Weight)
	}
	if *canary.Spec.Replicas != 1 {
		t.Fatalf("canary replicas at 25%% = %d, want 1", *canary.Spec.Replicas)
	}

	if err := router.Reset(ctx, rollout, stable, canary); err != nil {
		t.Fatalf("Reset error: %v", err)
	}
	if err := fc.Get(ctx, types.NamespacedName{Name: "web-route", Namespace: "default"}, &updatedRoute); err != nil {
		t.Fatalf("get route after reset: %v", err)
	}
	if *updatedRoute.Spec.Rules[0].BackendRefs[0].Weight != 100 || *updatedRoute.Spec.Rules[0].BackendRefs[1].Weight != 0 {
		t.Fatalf("weights after reset = (%d, %d), want (100, 0)",
			*updatedRoute.Spec.Rules[0].BackendRefs[0].Weight, *updatedRoute.Spec.Rules[0].BackendRefs[1].Weight)
	}
	if *canary.Spec.Replicas != 0 {
		t.Fatalf("canary replicas after reset = %d, want 0", *canary.Spec.Replicas)
	}
}

type fakeFallbackRouter struct {
	setWeightCalled bool
	resetCalled     bool
}

func (f *fakeFallbackRouter) SetWeight(_ context.Context, _ *rolloutv1alpha1.CanaryRollout, _, _ *appsv1.Deployment, _ int32) error {
	f.setWeightCalled = true
	return nil
}

func (f *fakeFallbackRouter) Reset(_ context.Context, _ *rolloutv1alpha1.CanaryRollout, _, _ *appsv1.Deployment) error {
	f.resetCalled = true
	return nil
}

func TestHybridRouterDispatchesToFallbackWhenNoHTTPRoute(t *testing.T) {
	fb := &fakeFallbackRouter{}
	hr := NewHybridRouter(nil, fb)
	r := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "default"},
	}
	if err := hr.SetWeight(context.Background(), r, nil, nil, 10); err != nil {
		t.Fatalf("SetWeight error: %v", err)
	}
	if !fb.setWeightCalled {
		t.Fatal("expected fallback SetWeight to be called")
	}
	if err := hr.Reset(context.Background(), r, nil, nil); err != nil {
		t.Fatalf("Reset error: %v", err)
	}
	if !fb.resetCalled {
		t.Fatal("expected fallback Reset to be called")
	}
}
