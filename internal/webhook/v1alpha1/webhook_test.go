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
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func strPtr(s string) *string { return &s }

func detectLocalEnvtestAssets() string {
	k8sRoot := filepath.Join("..", "..", "..", "bin", "k8s")
	entries, err := os.ReadDir(k8sRoot)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join(k8sRoot, e.Name())
		}
	}
	return ""
}

func startWebhookEnvTest(t *testing.T) client.Client {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add clientgo scheme: %v", err)
	}
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add rolloutv1alpha1 scheme: %v", err)
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "..", "config", "webhook")},
		},
	}

	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if binDir := detectLocalEnvtestAssets(); binDir != "" {
			testEnv.BinaryAssetsDirectory = binDir
		}
	}

	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("failed to start webhook envtest: %v", err)
	}

	opts := testEnv.WebhookInstallOptions
	skipNameValidation := true
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:    opts.LocalServingHost,
			Port:    opts.LocalServingPort,
			CertDir: opts.LocalServingCertDir,
		}),
		Controller: config.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		_ = testEnv.Stop()
		t.Fatalf("create manager: %v", err)
	}

	if err := SetupCanaryRolloutWebhookWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup CanaryRollout webhook: %v", err)
	}
	if err := SetupMetricTemplateWebhookWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup MetricTemplate webhook: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()

	// Wait until the TLS webhook server is accepting connections.
	addr := net.JoinHostPort(opts.LocalServingHost, fmt.Sprintf("%d", opts.LocalServingPort))
	deadline := time.Now().Add(15 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		conn, dialErr := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // envtest self-signed cert
		if dialErr == nil {
			_ = conn.Close()
			ready = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		cancel()
		_ = testEnv.Stop()
		t.Fatalf("webhook server at %s did not become ready", addr)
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
				t.Errorf("webhook manager exited with error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("timed out waiting for webhook manager shutdown")
		}
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop webhook envtest: %v", err)
		}
	})

	return k8sClient
}

func TestAdmissionWebhooksEnvtest(t *testing.T) {
	k8sClient := startWebhookEnvTest(t)
	ctx := context.Background()

	t.Run("defaults are mutated onto CanaryRollout and MetricTemplate before persistence", func(t *testing.T) {
		cr := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "defaults-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "defaults-app"},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 10},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "http-check"}},
				},
			},
		}
		if err := k8sClient.Create(ctx, cr); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		var persistedCR rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "defaults-rollout", Namespace: "default"}, &persistedCR); err != nil {
			t.Fatalf("get persisted CanaryRollout: %v", err)
		}
		if persistedCR.Spec.Analysis.FailureLimit != 3 {
			t.Fatalf("defaulted FailureLimit = %d, want 3", persistedCR.Spec.Analysis.FailureLimit)
		}
		if persistedCR.Spec.Steps[0].Pause == nil || persistedCR.Spec.Steps[0].Pause.Duration != 30*time.Second {
			t.Fatalf("defaulted Steps[0].Pause = %v, want 30s", persistedCR.Spec.Steps[0].Pause)
		}

		mt := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "defaults-http", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderHTTP,
				HTTP: &rolloutv1alpha1.HTTPProviderSpec{
					URL: "http://{{.CanaryDeployment}}.{{.Namespace}}.svc.cluster.local/healthz",
				},
			},
		}
		if err := k8sClient.Create(ctx, mt); err != nil {
			t.Fatalf("create MetricTemplate: %v", err)
		}

		var persistedMT rolloutv1alpha1.MetricTemplate
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "defaults-http", Namespace: "default"}, &persistedMT); err != nil {
			t.Fatalf("get persisted MetricTemplate: %v", err)
		}
		if persistedMT.Spec.FailureLimit != 3 {
			t.Fatalf("defaulted MetricTemplate FailureLimit = %d, want 3", persistedMT.Spec.FailureLimit)
		}
		if persistedMT.Spec.Interval == nil || persistedMT.Spec.Interval.Duration != 30*time.Second {
			t.Fatalf("defaulted Interval = %v, want 30s", persistedMT.Spec.Interval)
		}
		if persistedMT.Spec.HTTP.Method != "GET" || persistedMT.Spec.HTTP.ExpectedStatus != 200 ||
			persistedMT.Spec.HTTP.Timeout == nil || persistedMT.Spec.HTTP.Timeout.Duration != 5*time.Second {
			t.Fatalf("defaulted HTTP spec = %+v, want GET / 200 / 5s", persistedMT.Spec.HTTP)
		}
	})

	t.Run("invalid CanaryRollout and MetricTemplate specs are rejected", func(t *testing.T) {
		decreasing := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-weights", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "app-bad-1"},
				CanaryImage: "app:v2",
				Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 50}, {SetWeight: 20}},
			},
		}
		if err := k8sClient.Create(ctx, decreasing); err == nil || !strings.Contains(err.Error(), "monotonically non-decreasing") {
			t.Fatalf("expected decreasing weights error, got: %v", err)
		}

		over100 := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-over-100", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "app-bad-2"},
				CanaryImage: "app:v2",
				Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 120}},
			},
		}
		if err := k8sClient.Create(ctx, over100); err == nil {
			t.Fatal("expected error for setWeight > 100")
		}

		pausedAndAborted := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-paused-abort", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "app-bad-3"},
				CanaryImage: "app:v2",
				Paused:      true,
				Abort:       true,
				Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 50}},
			},
		}
		if err := k8sClient.Create(ctx, pausedAndAborted); err == nil || !strings.Contains(err.Error(), "cannot both be true") {
			t.Fatalf("expected paused+abort conflict error, got: %v", err)
		}

		badBounds := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-bounds", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderPrometheus,
				Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
					Address: "http://prometheus:9090",
					Query:   "up",
				},
				SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{
					MinValue: strPtr("0.5"),
					MaxValue: strPtr("0.1"),
				},
			},
		}
		if err := k8sClient.Create(ctx, badBounds); err == nil || !strings.Contains(err.Error(), "minValue") {
			t.Fatalf("expected minValue > maxValue error, got: %v", err)
		}

		nonNumeric := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-numeric", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderPrometheus,
				Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
					Address: "http://prometheus:9090",
					Query:   "up",
				},
				SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{
					MaxValue: strPtr("not-a-number"),
				},
			},
		}
		if err := k8sClient.Create(ctx, nonNumeric); err == nil {
			t.Fatal("expected error for non-numeric maxValue")
		}

		missingProm := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "missing-prom", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderPrometheus,
			},
		}
		if err := k8sClient.Create(ctx, missingProm); err == nil || (!strings.Contains(err.Error(), "prometheus configuration is required") &&
			!strings.Contains(err.Error(), "prometheus.query is required when provider is prometheus")) {
			// The CRD CEL rule rejects a missing prometheus spec before the validating webhook runs;
			// either message proves the object is rejected.
			t.Fatalf("expected missing prometheus spec error, got: %v", err)
		}
	})

	t.Run("conflicting CanaryRollout on same Deployment or HTTPRoute is rejected while self-update succeeds", func(t *testing.T) {
		first := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "orders-a", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "orders"},
				CanaryImage: "orders:v2",
				TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
					HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "orders-route"},
				},
				Steps: []rolloutv1alpha1.CanaryStep{{SetWeight: 25}, {SetWeight: 100}},
			},
		}
		if err := k8sClient.Create(ctx, first); err != nil {
			t.Fatalf("create first CanaryRollout: %v", err)
		}

		dupTarget := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "orders-b", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "orders"},
				CanaryImage: "orders:v3",
				Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 100}},
			},
		}
		if err := k8sClient.Create(ctx, dupTarget); err == nil || !strings.Contains(err.Error(), "already managed by CanaryRollout") {
			t.Fatalf("expected duplicate target Deployment rejection, got: %v", err)
		}

		dupRoute := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "orders-c", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "orders-alt"},
				CanaryImage: "orders:v3",
				TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
					HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "orders-route"},
				},
				Steps: []rolloutv1alpha1.CanaryStep{{SetWeight: 100}},
			},
		}
		if err := k8sClient.Create(ctx, dupRoute); err == nil || !strings.Contains(err.Error(), "already managed by CanaryRollout") {
			t.Fatalf("expected duplicate HTTPRoute rejection, got: %v", err)
		}

		// Updating the existing rollout itself must succeed.
		var existing rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "orders-a", Namespace: "default"}, &existing); err != nil {
			t.Fatalf("get orders-a: %v", err)
		}
		existing.Spec.CanaryImage = "orders:v2.1"
		if err := k8sClient.Update(ctx, &existing); err != nil {
			t.Fatalf("expected self-update of orders-a to succeed, got: %v", err)
		}
	})
}
