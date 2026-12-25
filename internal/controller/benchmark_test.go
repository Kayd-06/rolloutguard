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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

func BenchmarkCalculateReplicaSplit(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_, _ = CalculateReplicaSplit(10, 25)
	}
}

func BenchmarkGatewayRouteWeightUpdate(b *testing.B) {
	port := gatewayv1.PortNumber(80)
	w100 := int32(100)
	w0 := int32(0)
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: "api-route", Namespace: "default"},
		Spec: gatewayv1.HTTPRouteSpec{
			Rules: []gatewayv1.HTTPRouteRule{
				{
					BackendRefs: []gatewayv1.HTTPBackendRef{
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{Name: "api", Port: &port},
								Weight:                 &w100,
							},
						},
						{
							BackendRef: gatewayv1.BackendRef{
								BackendObjectReference: gatewayv1.BackendObjectReference{Name: "api-rollout-canary", Port: &port},
								Weight:                 &w0,
							},
						},
					},
				},
			},
		},
	}

	b.ReportAllocs()
	for b.Loop() {
		traffic.ApplyHTTPRouteWeights(route, "api", "api-rollout-canary", 75, 25)
	}
}

func BenchmarkPromQLTemplateRender(b *testing.B) {
	vars := analysis.TemplateVars{
		Namespace:        "production",
		RolloutName:      "checkout-rollout",
		TargetDeployment: "checkout",
		CanaryDeployment: "checkout-rollout-canary",
	}
	query := "sum(rate(http_requests_total{namespace=\"{{.Namespace}}\",deployment=\"{{.CanaryDeployment}}\",status=~\"5..\"}[2m]))"

	b.ReportAllocs()
	for b.Loop() {
		if _, err := analysis.RenderTemplate(query, vars); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReconcileProgressing(b *testing.B) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = rolloutv1alpha1.AddToScheme(scheme)

	four := int32(4)
	stable := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "bench-app", Namespace: "default", Labels: map[string]string{"app": "bench-app"}},
		Spec: appsv1.DeploymentSpec{
			Replicas: &four,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "bench-app"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "bench-app"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app:v1"}}},
			},
		},
	}
	canary, err := buildCanaryDeployment(&rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "bench-rollout", Namespace: "default"},
		Spec:       rolloutv1alpha1.CanaryRolloutSpec{TargetRef: rolloutv1alpha1.TargetDeploymentRef{Name: "bench-app"}, CanaryImage: "app:v2"},
	}, stable, scheme)
	if err != nil {
		b.Fatal(err)
	}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "bench-rollout"}}
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "bench-rollout",
				Namespace:   "default",
				Finalizers:  []string{FinalizerName},
				Annotations: map[string]string{BaselineReplicasAnnotation: "4"},
			},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "bench-app"},
				CanaryImage: "app:v2",
				Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 25}, {SetWeight: 100}},
			},
			Status: rolloutv1alpha1.CanaryRolloutStatus{
				Phase:            rolloutv1alpha1.PhaseProgressing,
				StableImage:      "app:v1",
				CanaryImage:      "app:v2",
				CurrentStepIndex: 0,
			},
		}
		fc := fake.NewClientBuilder().
			WithScheme(scheme).
			WithStatusSubresource(&rolloutv1alpha1.CanaryRollout{}).
			WithObjects(stable.DeepCopy(), canary.DeepCopy(), rollout).
			Build()
		r := &CanaryRolloutReconciler{
			Client:   fc,
			Scheme:   scheme,
			Router:   NewReplicaTrafficRouter(fc),
			Analyzer: NoopAnalyzer{},
		}
		b.StartTimer()

		if _, err := r.Reconcile(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}
