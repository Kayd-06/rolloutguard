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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

func createHTTPRoute(t *testing.T, c client.Client, name, stableSvc, canarySvc string) {
	t.Helper()
	port := gatewayv1.PortNumber(80)
	w100 := int32(100)
	w0 := int32(0)
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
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
			},
		},
	}
	if err := c.Create(context.Background(), route); err != nil {
		t.Fatalf("create HTTPRoute %s: %v", name, err)
	}
}

func getRouteWeights(t *testing.T, c client.Client, name string) (int32, int32) {
	t.Helper()
	var route gatewayv1.HTTPRoute
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &route); err != nil {
		t.Fatalf("get HTTPRoute %s: %v", name, err)
	}
	refs := route.Spec.Rules[0].BackendRefs
	return *refs[0].Weight, *refs[1].Weight
}

func startGatewayEnvTest(t *testing.T) client.Client {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add clientgo scheme: %v", err)
	}
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add rolloutv1alpha1 scheme: %v", err)
	}
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatalf("install gatewayv1 scheme: %v", err)
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"),
			filepath.Join("..", "..", "test", "crds"),
		},
		ErrorIfCRDPathMissing: true,
	}

	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if binDir := detectLocalEnvtestAssets(); binDir != "" {
			testEnv.BinaryAssetsDirectory = binDir
		}
	}

	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("failed to start gateway envtest: %v", err)
	}

	skipNameValidation := true
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		_ = testEnv.Stop()
		t.Fatalf("create manager: %v", err)
	}

	reconciler := &CanaryRolloutReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Recorder:         mgr.GetEventRecorder("rolloutguard-gateway-test"),
		Router:           traffic.NewHybridRouter(mgr.GetClient(), NewReplicaTrafficRouter(mgr.GetClient())),
		Analyzer:         analysis.NewTemplateAnalyzer(mgr.GetClient()),
		AnalysisInterval: 50 * time.Millisecond,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup controller: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()

	syncCtx, syncCancel := context.WithTimeout(ctx, 10*time.Second)
	defer syncCancel()
	if !mgr.GetCache().WaitForCacheSync(syncCtx) {
		cancel()
		_ = testEnv.Stop()
		t.Fatal("manager cache failed to sync")
	}

	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		cancel()
		_ = testEnv.Stop()
		t.Fatalf("create direct client: %v", err)
	}

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("manager exited with error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("timed out waiting for gateway manager shutdown")
		}
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop gateway envtest: %v", err)
		}
	})

	return k8sClient
}

func TestGatewayAPIAndSLOEnvtest(t *testing.T) {
	k8sClient := startGatewayEnvTest(t)
	ctx := context.Background()

	t.Run("HTTPRoute weighted traffic split with passing Prometheus and HTTP SLO templates", func(t *testing.T) {
		var mu sync.Mutex
		var seenQueries []string
		promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seenQueries = append(seenQueries, r.URL.Query().Get("query"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1735123200,"0.003"]}]}}`))
		}))
		defer promSrv.Close()

		var probeHits atomic.Int32
		probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			probeHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer probeSrv.Close()

		createSampleDeployment(t, k8sClient, "gw-app", "app:v1", 3)
		createHTTPRoute(t, k8sClient, "gw-route", "gw-app", "gw-rollout-canary")

		maxErr := "0.01"
		promTmpl := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "gw-prom-slo", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderPrometheus,
				Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
					Address: promSrv.URL,
					Query:   `err_rate{namespace="{{.Namespace}}",deployment="{{.CanaryDeployment}}"}`,
				},
				SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{MaxValue: &maxErr},
			},
		}
		if err := k8sClient.Create(ctx, promTmpl); err != nil {
			t.Fatalf("create prom MetricTemplate: %v", err)
		}

		httpTmpl := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "gw-http-slo", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderHTTP,
				HTTP: &rolloutv1alpha1.HTTPProviderSpec{
					URL:            probeSrv.URL + "/healthz",
					Method:         http.MethodGet,
					ExpectedStatus: http.StatusOK,
				},
			},
		}
		if err := k8sClient.Create(ctx, httpTmpl); err != nil {
			t.Fatalf("create http MetricTemplate: %v", err)
		}

		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "gw-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "gw-app"},
				CanaryImage: "app:v2",
				TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
					HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "gw-route"},
				},
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 10, Pause: &metav1.Duration{Duration: 100 * time.Millisecond}},
					{SetWeight: 50, Pause: &metav1.Duration{Duration: 100 * time.Millisecond}},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					Templates: []rolloutv1alpha1.MetricTemplateRef{
						{Name: "gw-prom-slo"},
						{Name: "gw-http-slo"},
					},
					FailureLimit: 2,
				},
			},
		}
		if err := k8sClient.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 15*time.Second, "gw-rollout Succeeded", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "gw-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
		})

		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "gw-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout: %v", err)
		}
		if !strings.Contains(cur.Status.LastAnalysisMessage, "all 2 templates passed") {
			t.Fatalf("LastAnalysisMessage = %q, want passing summary", cur.Status.LastAnalysisMessage)
		}

		mu.Lock()
		queryCount := len(seenQueries)
		firstQuery := ""
		if queryCount > 0 {
			firstQuery = seenQueries[0]
		}
		mu.Unlock()
		if queryCount == 0 || !strings.Contains(firstQuery, `deployment="gw-rollout-canary"`) {
			t.Fatalf("expected rendered PromQL query, got count=%d first=%q", queryCount, firstQuery)
		}
		if probeHits.Load() == 0 {
			t.Fatal("expected HTTP probe server to be called at least once")
		}

		// After promotion, HTTPRoute must be restored to 100 stable / 0 canary and target updated to app:v2.
		sw, cw := getRouteWeights(t, k8sClient, "gw-route")
		if sw != 100 || cw != 0 {
			t.Fatalf("HTTPRoute weights after promotion = (%d, %d), want (100, 0)", sw, cw)
		}
		var stable appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "gw-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable deployment: %v", err)
		}
		if stable.Spec.Template.Spec.Containers[0].Image != "app:v2" {
			t.Fatalf("stable image = %q, want app:v2", stable.Spec.Template.Spec.Containers[0].Image)
		}
	})

	t.Run("SLO-triggered automatic rollback snaps HTTPRoute back to 100/0", func(t *testing.T) {
		promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1735123200,"0.08"]}]}}`))
		}))
		defer promSrv.Close()

		createSampleDeployment(t, k8sClient, "slo-gw-app", "app:v1", 3)
		createHTTPRoute(t, k8sClient, "slo-gw-route", "slo-gw-app", "slo-gw-rollout-canary")

		maxErr := "0.01"
		promTmpl := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "slo-fail-prom", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderPrometheus,
				Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
					Address: promSrv.URL,
					Query:   "err_rate",
				},
				SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{MaxValue: &maxErr},
			},
		}
		if err := k8sClient.Create(ctx, promTmpl); err != nil {
			t.Fatalf("create failing prom MetricTemplate: %v", err)
		}

		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "slo-gw-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "slo-gw-app"},
				CanaryImage: "app:v2-bad",
				TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
					HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "slo-gw-route"},
				},
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 25, Pause: &metav1.Duration{Duration: 5 * time.Second}},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					Templates:    []rolloutv1alpha1.MetricTemplateRef{{Name: "slo-fail-prom"}},
					FailureLimit: 2,
				},
			},
		}
		if err := k8sClient.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 15*time.Second, "slo-gw-rollout Degraded", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "slo-gw-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
		})

		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "slo-gw-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout: %v", err)
		}
		if cur.Status.FailedChecks < 2 {
			t.Fatalf("FailedChecks = %d, want >= 2", cur.Status.FailedChecks)
		}
		if !strings.Contains(cur.Status.LastAnalysisMessage, "exceeds maxValue") {
			t.Fatalf("LastAnalysisMessage = %q, want maxValue breach", cur.Status.LastAnalysisMessage)
		}

		sw, cw := getRouteWeights(t, k8sClient, "slo-gw-route")
		if sw != 100 || cw != 0 {
			t.Fatalf("HTTPRoute weights after rollback = (%d, %d), want (100, 0)", sw, cw)
		}

		var stable appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "slo-gw-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable deployment: %v", err)
		}
		if stable.Spec.Template.Spec.Containers[0].Image != "app:v1" {
			t.Fatalf("stable image = %q, want app:v1", stable.Spec.Template.Spec.Containers[0].Image)
		}
	})

	t.Run("finalizer restores HTTPRoute to 100/0 on deletion mid-rollout", func(t *testing.T) {
		createSampleDeployment(t, k8sClient, "del-gw-app", "app:v1", 3)
		createHTTPRoute(t, k8sClient, "del-gw-route", "del-gw-app", "del-gw-rollout-canary")

		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "del-gw-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "del-gw-app"},
				CanaryImage: "app:v2",
				TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
					HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "del-gw-route"},
				},
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 25, Pause: &metav1.Duration{Duration: 10 * time.Minute}},
					{SetWeight: 100},
				},
			},
		}
		if err := k8sClient.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 10*time.Second, "del-gw-rollout Analyzing with 75/25 HTTPRoute weights", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "del-gw-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			if cur.Status.Phase != rolloutv1alpha1.PhaseAnalyzing {
				return false, nil
			}
			sw, cw := getRouteWeights(t, k8sClient, "del-gw-route")
			return sw == 75 && cw == 25, fmt.Errorf("weights=(%d,%d)", sw, cw)
		})

		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "del-gw-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout for delete: %v", err)
		}
		if err := k8sClient.Delete(ctx, &cur); err != nil {
			t.Fatalf("delete rollout: %v", err)
		}

		waitFor(t, 10*time.Second, "del-gw-rollout deleted", func() (bool, error) {
			var check rolloutv1alpha1.CanaryRollout
			err := k8sClient.Get(ctx, types.NamespacedName{Name: "del-gw-rollout", Namespace: "default"}, &check)
			return apierrors.IsNotFound(err), err
		})

		sw, cw := getRouteWeights(t, k8sClient, "del-gw-route")
		if sw != 100 || cw != 0 {
			t.Fatalf("HTTPRoute weights after deletion = (%d, %d), want (100, 0)", sw, cw)
		}
	})
}
