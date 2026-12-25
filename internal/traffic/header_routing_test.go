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

func newHeaderTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add clientgo scheme: %v", err)
	}
	if err := rolloutv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add rolloutv1alpha1 scheme: %v", err)
	}
	if err := gatewayv1.Install(s); err != nil {
		t.Fatalf("install gatewayv1 scheme: %v", err)
	}
	return s
}

func makeHTTPRouteWithUserRule(name, stableSvc, canarySvc string) *gatewayv1.HTTPRoute {
	port := gatewayv1.PortNumber(8080)
	w100 := int32(100)
	w0 := int32(0)
	pathType := gatewayv1.PathMatchPathPrefix
	apiPath := "/api"
	healthPath := "/healthz"
	userRuleName := gatewayv1.SectionName("healthz-rule")

	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: gatewayv1.HTTPRouteSpec{
			Rules: []gatewayv1.HTTPRouteRule{
				{
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &apiPath,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Name: gatewayv1.ObjectName(stableSvc),
									Port: &port,
								},
								Weight: &w100,
							},
						},
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Name: gatewayv1.ObjectName(canarySvc),
									Port: &port,
								},
								Weight: &w0,
							},
						},
					},
				},
				{
					Name: &userRuleName,
					Matches: []gatewayv1.HTTPRouteMatch{
						{
							Path: &gatewayv1.HTTPPathMatch{
								Type:  &pathType,
								Value: &healthPath,
							},
						},
					},
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{
									Name: "health-svc",
									Port: &port,
								},
								Weight: &w100,
							},
						},
					},
				},
			},
		},
	}
}

func TestGatewayAPIRouter_HeaderRouting_DarkLaunch_Idempotent_AndReset(t *testing.T) {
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
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "web-rollout",
			Namespace:   "default",
			Annotations: map[string]string{baselineReplicasAnnotation: "2"},
		},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "web"},
			CanaryImage: "nginx:2.0",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 0, ManualGate: true}, {SetWeight: 50}},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "web-route"},
				HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{
					HeaderName:  "X-Canary",
					HeaderValue: "always",
				},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stable, canary, route, rollout).Build()
	router := NewGatewayAPIRouter(c)

	// Step 1: 0% dark launch — canary must scale to 1, public rule stays 100/0, header rule prepended at index 0.
	if err := router.SetWeight(ctx, rollout, stable, canary, 0); err != nil {
		t.Fatalf("SetWeight(0) error: %v", err)
	}

	if canary.Spec.Replicas == nil || *canary.Spec.Replicas != 1 {
		t.Fatalf("expected canary replicas=1 during 0%% dark launch, got %v", canary.Spec.Replicas)
	}

	var got gatewayv1.HTTPRoute
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-route"}, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if len(got.Spec.Rules) != 3 {
		t.Fatalf("expected 3 rules (1 managed + 2 user), got %d", len(got.Spec.Rules))
	}
	hdrRule := got.Spec.Rules[0]
	if !IsManagedHeaderRule(&hdrRule) {
		t.Fatalf("expected rule[0] to be managed header rule, got name=%v", hdrRule.Name)
	}
	if len(hdrRule.Matches) != 1 || hdrRule.Matches[0].Path == nil || *hdrRule.Matches[0].Path.Value != "/api" {
		t.Fatalf("expected header rule to preserve base /api path match, got %+v", hdrRule.Matches)
	}
	if len(hdrRule.Matches[0].Headers) != 1 ||
		string(hdrRule.Matches[0].Headers[0].Name) != "X-Canary" ||
		hdrRule.Matches[0].Headers[0].Value != "always" ||
		*hdrRule.Matches[0].Headers[0].Type != gatewayv1.HeaderMatchExact {
		t.Fatalf("unexpected header match: %+v", hdrRule.Matches[0].Headers)
	}
	if len(hdrRule.BackendRefs) != 1 || string(hdrRule.BackendRefs[0].Name) != "web-rollout-canary" ||
		*hdrRule.BackendRefs[0].Weight != 100 || *hdrRule.BackendRefs[0].Port != 8080 {
		t.Fatalf("unexpected header rule backendRefs: %+v", hdrRule.BackendRefs)
	}

	// Public weighted rule at index 1 must be 100/0.
	pubRule := got.Spec.Rules[1]
	if *pubRule.BackendRefs[0].Weight != 100 || *pubRule.BackendRefs[1].Weight != 0 {
		t.Fatalf("expected public rule 100/0, got %d/%d", *pubRule.BackendRefs[0].Weight, *pubRule.BackendRefs[1].Weight)
	}
	// User's healthz rule at index 2 must be preserved untouched.
	if got.Spec.Rules[2].Name == nil || *got.Spec.Rules[2].Name != "healthz-rule" {
		t.Fatalf("expected user healthz-rule preserved at index 2, got %+v", got.Spec.Rules[2])
	}

	// Step 2: Reconcile again with weight=25 and regex match — idempotent (still 3 rules, no duplicates!).
	rollout.Spec.TrafficRouting.HeaderRouting.MatchType = rolloutv1alpha1.HeaderMatchRegularExpression
	rollout.Spec.TrafficRouting.HeaderRouting.HeaderValue = "^qa-.*$"
	if err := router.SetWeight(ctx, rollout, stable, canary, 25); err != nil {
		t.Fatalf("SetWeight(25) error: %v", err)
	}
	if err := router.SetWeight(ctx, rollout, stable, canary, 25); err != nil {
		t.Fatalf("second SetWeight(25) error: %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-route"}, &got); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if len(got.Spec.Rules) != 3 {
		t.Fatalf("expected idempotent 3 rules after repeated SetWeight, got %d", len(got.Spec.Rules))
	}
	if *got.Spec.Rules[0].Matches[0].Headers[0].Type != gatewayv1.HeaderMatchRegularExpression ||
		got.Spec.Rules[0].Matches[0].Headers[0].Value != "^qa-.*$" {
		t.Fatalf("expected updated regex header match, got %+v", got.Spec.Rules[0].Matches[0].Headers[0])
	}
	if *got.Spec.Rules[0].BackendRefs[0].Weight != 100 {
		t.Fatalf("expected managed header rule weight to stay 100, got %d", *got.Spec.Rules[0].BackendRefs[0].Weight)
	}
	if *got.Spec.Rules[1].BackendRefs[0].Weight != 75 || *got.Spec.Rules[1].BackendRefs[1].Weight != 25 {
		t.Fatalf("expected public rule 75/25, got %d/%d", *got.Spec.Rules[1].BackendRefs[0].Weight, *got.Spec.Rules[1].BackendRefs[1].Weight)
	}

	// Step 3: Reset must remove the managed header rule, restore 100/0, keep user rule, and scale canary to 0.
	if err := router.Reset(ctx, rollout, stable, canary); err != nil {
		t.Fatalf("Reset error: %v", err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "web-route"}, &got); err != nil {
		t.Fatalf("get route after Reset: %v", err)
	}
	if len(got.Spec.Rules) != 2 {
		t.Fatalf("expected 2 rules after Reset (managed rule removed), got %d", len(got.Spec.Rules))
	}
	for _, r := range got.Spec.Rules {
		if IsManagedHeaderRule(&r) {
			t.Fatalf("managed header rule was not removed on Reset")
		}
	}
	if *got.Spec.Rules[0].BackendRefs[0].Weight != 100 || *got.Spec.Rules[0].BackendRefs[1].Weight != 0 {
		t.Fatalf("expected 100/0 after Reset, got %d/%d", *got.Spec.Rules[0].BackendRefs[0].Weight, *got.Spec.Rules[0].BackendRefs[1].Weight)
	}
	if got.Spec.Rules[1].Name == nil || *got.Spec.Rules[1].Name != "healthz-rule" {
		t.Fatalf("expected user healthz-rule preserved after Reset")
	}
	if *canary.Spec.Replicas != 0 {
		t.Fatalf("expected canary replicas=0 after Reset, got %d", *canary.Spec.Replicas)
	}
}
