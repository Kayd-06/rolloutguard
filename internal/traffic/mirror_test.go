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
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func mirrorCount(rule *gatewayv1.HTTPRouteRule, canarySvc string) int {
	n := 0
	for i := range rule.Filters {
		if mirrorTargetsCanary(&rule.Filters[i], canarySvc) {
			n++
		}
	}
	return n
}

func userHeaderFilter() gatewayv1.HTTPRouteFilter {
	return gatewayv1.HTTPRouteFilter{
		Type: gatewayv1.HTTPRouteFilterRequestHeaderModifier,
		RequestHeaderModifier: &gatewayv1.HTTPHeaderFilter{
			Add: []gatewayv1.HTTPHeader{{Name: "X-User", Value: "keep-me"}},
		},
	}
}

func TestGatewayAPIRouter_Mirror_Attach_Idempotent_PreserveUserFilters(t *testing.T) {
	ctx := context.Background()
	scheme := newHeaderTestScheme(t)

	replicas2 := int32(2)
	replicas0 := int32(0)
	stable := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default"},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas2},
	}
	canary := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "web-rollout-canary", Namespace: "default"},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas0},
	}
	route := makeHTTPRouteWithUserRule("web-route", "web", "web-rollout-canary")
	userFilter := userHeaderFilter()
	route.Spec.Rules[0].Filters = []gatewayv1.HTTPRouteFilter{userFilter}
	// A user-defined mirror to a different backend must be preserved.
	otherMirror := gatewayv1.HTTPRouteFilter{
		Type:          gatewayv1.HTTPRouteFilterRequestMirror,
		RequestMirror: &gatewayv1.HTTPRequestMirrorFilter{BackendRef: gatewayv1.BackendObjectReference{Name: "audit-svc"}},
	}
	route.Spec.Rules[1].Filters = []gatewayv1.HTTPRouteFilter{otherMirror}

	percent := int32(25)
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "web-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "web"},
			CanaryImage: "nginx:2",
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "web-route"},
				HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{
					HeaderName:  "X-Canary",
					HeaderValue: "always",
				},
				Mirror: &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true, Percent: &percent},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stable, canary, route).Build()
	router := NewGatewayAPIRouter(c)

	if err := router.SetWeight(ctx, rollout, stable, canary, 0); err != nil {
		t.Fatalf("SetWeight(0): %v", err)
	}

	var got gatewayv1.HTTPRoute
	key := types.NamespacedName{Namespace: "default", Name: "web-route"}
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if len(got.Spec.Rules) != 3 {
		t.Fatalf("expected header rule + 2 user rules, got %d rules", len(got.Spec.Rules))
	}
	if !IsManagedHeaderRule(&got.Spec.Rules[0]) {
		t.Fatalf("expected rule[0] to be the managed header rule")
	}
	if mirrorCount(&got.Spec.Rules[0], "web-rollout-canary") != 0 {
		t.Fatalf("managed header rule must not carry the mirror filter")
	}
	for i := 1; i < 3; i++ {
		if n := mirrorCount(&got.Spec.Rules[i], "web-rollout-canary"); n != 1 {
			t.Fatalf("rule[%d]: expected exactly 1 managed mirror filter, got %d", i, n)
		}
	}
	primary := got.Spec.Rules[1]
	if len(primary.Filters) != 2 || !reflect.DeepEqual(primary.Filters[0], userFilter) {
		t.Fatalf("expected user header filter preserved before mirror, got %+v", primary.Filters)
	}
	mf := primary.Filters[1].RequestMirror
	if string(mf.BackendRef.Name) != "web-rollout-canary" || mf.BackendRef.Port == nil || *mf.BackendRef.Port != 8080 {
		t.Fatalf("expected mirror backend web-rollout-canary:8080, got %+v", mf.BackendRef)
	}
	if mf.Percent == nil || *mf.Percent != 25 {
		t.Fatalf("expected mirror percent 25, got %v", mf.Percent)
	}
	if len(got.Spec.Rules[2].Filters) != 2 || !reflect.DeepEqual(got.Spec.Rules[2].Filters[0], otherMirror) {
		t.Fatalf("expected user mirror to audit-svc preserved, got %+v", got.Spec.Rules[2].Filters)
	}
	if got.Spec.Rules[2].Name == nil || *got.Spec.Rules[2].Name != "healthz-rule" {
		t.Fatalf("expected user rule name preserved")
	}
	if len(primary.Matches) != 1 || primary.Matches[0].Path == nil || *primary.Matches[0].Path.Value != "/api" {
		t.Fatalf("expected primary rule path match preserved, got %+v", primary.Matches)
	}

	// Dark launch at 0%: canary must keep at least 1 replica for mirrored traffic.
	var gotCanary appsv1.Deployment
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-rollout-canary"}, &gotCanary); err != nil {
		t.Fatalf("get canary: %v", err)
	}
	if gotCanary.Spec.Replicas == nil || *gotCanary.Spec.Replicas < 1 {
		t.Fatalf("expected canary replicas >= 1 at 0%% with mirroring, got %v", gotCanary.Spec.Replicas)
	}

	// Idempotency: re-applying yields an identical route (no duplicate filters).
	before := got.DeepCopy()
	if err := router.SetWeight(ctx, rollout, stable, canary, 0); err != nil {
		t.Fatalf("SetWeight(0) again: %v", err)
	}
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if !reflect.DeepEqual(before.Spec, got.Spec) {
		t.Fatalf("expected idempotent mirror application\nbefore=%+v\nafter=%+v", before.Spec, got.Spec)
	}

	// Percent change updates in place.
	p50 := int32(50)
	rollout.Spec.TrafficRouting.Mirror.Percent = &p50
	if err := router.SetWeight(ctx, rollout, stable, canary, 20); err != nil {
		t.Fatalf("SetWeight(20): %v", err)
	}
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if n := mirrorCount(&got.Spec.Rules[1], "web-rollout-canary"); n != 1 {
		t.Fatalf("expected 1 mirror after percent change, got %d", n)
	}
	if p := got.Spec.Rules[1].Filters[1].RequestMirror.Percent; p == nil || *p != 50 {
		t.Fatalf("expected mirror percent updated to 50, got %v", p)
	}

	// Full promotion weight removes the managed mirror but keeps user filters.
	if err := router.SetWeight(ctx, rollout, stable, canary, 100); err != nil {
		t.Fatalf("SetWeight(100): %v", err)
	}
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if n := mirrorCount(&got.Spec.Rules[1], "web-rollout-canary"); n != 0 {
		t.Fatalf("expected mirror removed at weight 100, got %d", n)
	}
	if len(got.Spec.Rules[1].Filters) != 1 || !reflect.DeepEqual(got.Spec.Rules[1].Filters[0], userFilter) {
		t.Fatalf("expected only user filter after weight 100, got %+v", got.Spec.Rules[1].Filters)
	}
	if len(got.Spec.Rules[2].Filters) != 1 || !reflect.DeepEqual(got.Spec.Rules[2].Filters[0], otherMirror) {
		t.Fatalf("expected user mirror preserved after weight 100, got %+v", got.Spec.Rules[2].Filters)
	}
}

func TestGatewayAPIRouter_Mirror_DefaultPercent_Reset_AndDisabled(t *testing.T) {
	ctx := context.Background()
	scheme := newHeaderTestScheme(t)

	replicas3 := int32(3)
	stable := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "default"},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas3},
	}
	canary := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api-rollout-canary", Namespace: "default"},
		Spec:       appsv1.DeploymentSpec{Replicas: int32Ptr(0)},
	}
	route := makeHTTPRouteWithUserRule("api-route", "api", "api-rollout-canary")
	userFilter := userHeaderFilter()
	route.Spec.Rules[0].Filters = []gatewayv1.HTTPRouteFilter{userFilter}
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "api-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "api"},
			CanaryImage: "api:2",
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "api-route"},
				Mirror:       &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true},
			},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stable, canary, route).Build()
	router := NewGatewayAPIRouter(c)
	key := types.NamespacedName{Namespace: "default", Name: "api-route"}

	if err := router.SetWeight(ctx, rollout, stable, canary, 0); err != nil {
		t.Fatalf("SetWeight(0): %v", err)
	}
	var got gatewayv1.HTTPRoute
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if len(got.Spec.Rules[0].Filters) != 2 {
		t.Fatalf("expected user filter + mirror, got %+v", got.Spec.Rules[0].Filters)
	}
	if p := got.Spec.Rules[0].Filters[1].RequestMirror.Percent; p == nil || *p != 100 {
		t.Fatalf("expected default mirror percent 100, got %v", p)
	}
	var gotCanary appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKeyFromObject(canary), &gotCanary); err != nil {
		t.Fatalf("get canary: %v", err)
	}
	if gotCanary.Spec.Replicas == nil || *gotCanary.Spec.Replicas < 1 {
		t.Fatalf("expected canary replicas >= 1 at 0%% with mirroring, got %v", gotCanary.Spec.Replicas)
	}

	// Reset removes the mirror and scales canary to 0.
	if err := router.Reset(ctx, rollout, stable, canary); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if n := mirrorCount(&got.Spec.Rules[0], "api-rollout-canary"); n != 0 {
		t.Fatalf("expected mirror removed on Reset, got %d", n)
	}
	if len(got.Spec.Rules[0].Filters) != 1 || !reflect.DeepEqual(got.Spec.Rules[0].Filters[0], userFilter) {
		t.Fatalf("expected user filter preserved on Reset, got %+v", got.Spec.Rules[0].Filters)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(canary), &gotCanary); err != nil {
		t.Fatalf("get canary: %v", err)
	}
	if *gotCanary.Spec.Replicas != 0 {
		t.Fatalf("expected canary replicas 0 after Reset, got %d", *gotCanary.Spec.Replicas)
	}
	// Reset is idempotent.
	if err := router.Reset(ctx, rollout, stable, canary); err != nil {
		t.Fatalf("Reset again: %v", err)
	}

	// Disabling mirroring removes a previously attached managed filter.
	if err := router.SetWeight(ctx, rollout, stable, canary, 10); err != nil {
		t.Fatalf("SetWeight(10): %v", err)
	}
	rollout.Spec.TrafficRouting.Mirror.Enabled = false
	if err := router.SetWeight(ctx, rollout, stable, canary, 10); err != nil {
		t.Fatalf("SetWeight(10) disabled: %v", err)
	}
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if n := mirrorCount(&got.Spec.Rules[0], "api-rollout-canary"); n != 0 {
		t.Fatalf("expected mirror removed when disabled, got %d", n)
	}
}

func TestGatewayAPIRouter_NoMirror_LeavesFiltersUntouched(t *testing.T) {
	ctx := context.Background()
	scheme := newHeaderTestScheme(t)
	stable := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "default"}, Spec: appsv1.DeploymentSpec{Replicas: int32Ptr(2)}}
	canary := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "api-rollout-canary", Namespace: "default"}, Spec: appsv1.DeploymentSpec{Replicas: int32Ptr(0)}}
	route := makeHTTPRouteWithUserRule("api-route", "api", "api-rollout-canary")
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "api-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:      rolloutv1alpha1.TargetDeploymentRef{Name: "api"},
			CanaryImage:    "api:2",
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "api-route"}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stable, canary, route).Build()
	if err := NewGatewayAPIRouter(c).SetWeight(ctx, rollout, stable, canary, 0); err != nil {
		t.Fatalf("SetWeight: %v", err)
	}
	var got gatewayv1.HTTPRoute
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "api-route"}, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if got.Spec.Rules[0].Filters != nil {
		t.Fatalf("expected no filters without mirroring, got %+v", got.Spec.Rules[0].Filters)
	}
	var gotCanary appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKeyFromObject(canary), &gotCanary); err != nil {
		t.Fatalf("get canary: %v", err)
	}
	if *gotCanary.Spec.Replicas != 0 {
		t.Fatalf("expected canary replicas 0 at 0%% without mirroring/header routing, got %d", *gotCanary.Spec.Replicas)
	}
}
