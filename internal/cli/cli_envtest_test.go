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

package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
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
	"github.com/Kayd-06/rolloutguard/internal/controller"
	webhookv1alpha1 "github.com/Kayd-06/rolloutguard/internal/webhook/v1alpha1"
)

func detectLocalEnvtestAssets() string {
	k8sRoot := filepath.Join("..", "..", "bin", "k8s")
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

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := fn()
		if ok {
			return
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s (last err: %v)", timeout, desc, lastErr)
}

func createDep(t *testing.T, c client.Client, name, image string, replicas int32) {
	t.Helper()
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{"app": name}},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image}}},
			},
		},
	}
	if err := c.Create(context.Background(), dep); err != nil {
		t.Fatalf("create deployment %s: %v", name, err)
	}
}

func TestCLIEnvtestEndToEnd(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add clientgo scheme: %v", err)
	}
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add rolloutv1alpha1 scheme: %v", err)
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "config", "webhook")},
		},
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if binDir := detectLocalEnvtestAssets(); binDir != "" {
			testEnv.BinaryAssetsDirectory = binDir
		}
	}

	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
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

	reconciler := &controller.CanaryRolloutReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Recorder:         mgr.GetEventRecorder("rolloutguard-cli-test"),
		Router:           controller.NewReplicaTrafficRouter(mgr.GetClient()),
		Analyzer:         controller.NoopAnalyzer{},
		AnalysisInterval: 50 * time.Millisecond,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup controller: %v", err)
	}
	if err := webhookv1alpha1.SetupCanaryRolloutWebhookWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup CanaryRollout webhook: %v", err)
	}
	if err := webhookv1alpha1.SetupMetricTemplateWebhookWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup MetricTemplate webhook: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()

	// Wait for webhook TLS server & cache sync.
	addr := net.JoinHostPort(opts.LocalServingHost, fmt.Sprintf("%d", opts.LocalServingPort))
	waitForCondition(t, 15*time.Second, "webhook TLS ready", func() (bool, error) {
		conn, dialErr := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // envtest self-signed cert
		if dialErr != nil {
			return false, dialErr
		}
		_ = conn.Close()
		return true, nil
	})

	syncCtx, syncCancel := context.WithTimeout(ctx, 10*time.Second)
	defer syncCancel()
	if !mgr.GetCache().WaitForCacheSync(syncCtx) {
		cancel()
		_ = testEnv.Stop()
		t.Fatal("cache sync failed")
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
			t.Error("timed out waiting for manager shutdown")
		}
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})

	runCLI := func(args ...string) string {
		t.Helper()
		var buf bytes.Buffer
		cliOpts := &Options{
			Namespace: "default",
			Out:       &buf,
			ErrOut:    &buf,
			ClientFactory: func(_ *Options) (client.Client, string, error) {
				return k8sClient, "default", nil
			},
		}
		cmd := NewRootCmd(cliOpts)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("kubectl-rolloutguard %v failed: %v\noutput: %s", args, err, buf.String())
		}
		return buf.String()
	}

	t.Run("list, status, promote step, and promote full against live controller", func(t *testing.T) {
		createDep(t, k8sClient, "cli-app", "app:v1", 4)
		cr := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "cli-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "cli-app"},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 25, Pause: &metav1.Duration{Duration: 10 * time.Minute}},
					{SetWeight: 50, Pause: &metav1.Duration{Duration: 10 * time.Minute}},
					{SetWeight: 100, Pause: &metav1.Duration{Duration: 10 * time.Minute}},
				},
			},
		}
		if err := k8sClient.Create(ctx, cr); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitForCondition(t, 10*time.Second, "cli-rollout Analyzing at 25%", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseAnalyzing && cur.Status.CurrentWeight == 25, nil
		})

		listOut := runCLI("list")
		if !strings.Contains(listOut, "cli-rollout") || !strings.Contains(listOut, "25%") {
			t.Fatalf("unexpected list output:\n%s", listOut)
		}
		statusOut := runCLI("status", "cli-rollout")
		if !strings.Contains(statusOut, "Analyzing") || !strings.Contains(statusOut, "25%") {
			t.Fatalf("unexpected status output:\n%s", statusOut)
		}

		// Promote one step past the 10m soak -> should reach 50% weight.
		runCLI("promote", "cli-rollout")
		waitForCondition(t, 10*time.Second, "cli-rollout advances to 50%", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseAnalyzing && cur.Status.CurrentWeight == 50, nil
		})

		// Promote --full -> skips remaining steps and reaches Succeeded.
		runCLI("promote", "cli-rollout", "--full")
		waitForCondition(t, 10*time.Second, "cli-rollout Succeeded after promote --full", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
		})

		var stable appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable deployment: %v", err)
		}
		if stable.Spec.Template.Spec.Containers[0].Image != "app:v2" {
			t.Fatalf("stable image = %q, want app:v2", stable.Spec.Template.Spec.Containers[0].Image)
		}
	})

	t.Run("pause, resume, and abort on a paused rollout with validating webhook active", func(t *testing.T) {
		createDep(t, k8sClient, "cli-ctrl-app", "app:v1", 4)
		cr := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "cli-ctrl-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "cli-ctrl-app"},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 25, Pause: &metav1.Duration{Duration: 10 * time.Minute}},
					{SetWeight: 100},
				},
			},
		}
		if err := k8sClient.Create(ctx, cr); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitForCondition(t, 10*time.Second, "cli-ctrl-rollout Analyzing at 25%", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-ctrl-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseAnalyzing && cur.Status.CurrentWeight == 25, nil
		})

		runCLI("pause", "cli-ctrl-rollout")
		waitForCondition(t, 10*time.Second, "Paused condition True", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-ctrl-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return meta.IsStatusConditionTrue(cur.Status.Conditions, controller.ConditionPaused), nil
		})

		runCLI("resume", "cli-ctrl-rollout")
		waitForCondition(t, 10*time.Second, "Paused condition False", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-ctrl-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return meta.IsStatusConditionFalse(cur.Status.Conditions, controller.ConditionPaused), nil
		})

		// Pause again, then abort while paused: must pass the active validating webhook!
		runCLI("pause", "cli-ctrl-rollout")
		runCLI("abort", "cli-ctrl-rollout")

		waitForCondition(t, 10*time.Second, "cli-ctrl-rollout Degraded after abort", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-ctrl-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
		})

		var stable appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-ctrl-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable deployment: %v", err)
		}
		if stable.Spec.Template.Spec.Containers[0].Image != "app:v1" || *stable.Spec.Replicas != 4 {
			t.Fatalf("stable after abort = (img=%q, replicas=%d), want (app:v1, 4)",
				stable.Spec.Template.Spec.Containers[0].Image, *stable.Spec.Replicas)
		}
	})

	t.Run("watch dashboard renders live rollout state and controller events", func(t *testing.T) {
		createDep(t, k8sClient, "cli-watch-app", "app:v1", 4)
		cr := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "cli-watch-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "cli-watch-app"},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 25, Pause: &metav1.Duration{Duration: 10 * time.Minute}},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{FailureLimit: 2},
			},
		}
		if err := k8sClient.Create(ctx, cr); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitForCondition(t, 10*time.Second, "cli-watch-rollout Analyzing at 25%", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "cli-watch-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseAnalyzing && cur.Status.CurrentWeight == 25, nil
		})

		// Controller events are written asynchronously by the event broadcaster.
		var dashOut string
		waitForCondition(t, 15*time.Second, "dashboard shows controller events", func() (bool, error) {
			dashOut = runCLI("status", "cli-watch-rollout", "--dashboard", "--plain")
			return strings.Contains(dashOut, "StepWeightApplied"), nil
		})
		for _, want := range []string{
			"[ ANALYZING ]",
			"Rollout:        cli-watch-rollout",
			"Canary Image:   app:v2",
			"[#####---------------] 25% (step 0/2)",
			"Failed: 0/2",
			"Recent Events",
		} {
			if !strings.Contains(dashOut, want) {
				t.Errorf("dashboard output missing %q:\n%s", want, dashOut)
			}
		}
		if strings.Contains(dashOut, "\033[") {
			t.Errorf("--plain dashboard contains ANSI escapes:\n%q", dashOut)
		}

		// watch --until-complete returns once promote --full drives the rollout to Succeeded.
		var buf bytes.Buffer
		cliOpts := &Options{
			Namespace: "default",
			Out:       &buf,
			ErrOut:    &buf,
			ClientFactory: func(_ *Options) (client.Client, string, error) {
				return k8sClient, "default", nil
			},
		}
		watchCmd := NewRootCmd(cliOpts)
		watchCmd.SetArgs([]string{"watch", "cli-watch-rollout", "--until-complete", "--plain", "--interval", "100ms"})
		done := make(chan error, 1)
		go func() { done <- watchCmd.ExecuteContext(ctx) }()

		runCLI("promote", "cli-watch-rollout", "--full")
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("watch --until-complete failed: %v\noutput: %s", err, buf.String())
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("watch --until-complete did not exit after promotion\noutput: %s", buf.String())
		}
		watchOut := buf.String()
		if !strings.Contains(watchOut, "[ ANALYZING ]") || !strings.Contains(watchOut, "[ SUCCEEDED ]") {
			t.Errorf("watch output should show Analyzing then Succeeded:\n%s", watchOut)
		}
	})
}
