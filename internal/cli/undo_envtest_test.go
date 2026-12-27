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

func TestUndoEnvtestEndToEnd(t *testing.T) {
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
		Recorder:         mgr.GetEventRecorder("rolloutguard-undo-test"),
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
		t.Fatalf("setup webhook: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	addr := net.JoinHostPort(opts.LocalServingHost, fmt.Sprintf("%d", opts.LocalServingPort))
	waitForCondition(t, 15*time.Second, "webhook TLS ready", func() (bool, error) {
		conn, dialErr := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // envtest self-signed cert
		if dialErr != nil {
			return false, dialErr
		}
		_ = conn.Close()
		return true, nil
	})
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

	runCLI := func(args ...string) (string, error) {
		var buf bytes.Buffer
		cmd := NewRootCmd(&Options{
			Namespace: "default",
			Out:       &buf,
			ErrOut:    &buf,
			ClientFactory: func(_ *Options) (client.Client, string, error) {
				return k8sClient, "default", nil
			},
		})
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}
	key := types.NamespacedName{Name: "undo-rollout", Namespace: "default"}
	get := func() rolloutv1alpha1.CanaryRollout {
		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, key, &cur); err != nil {
			t.Fatalf("get rollout: %v", err)
		}
		return cur
	}
	stableImage := func() string {
		var dep appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "undo-app", Namespace: "default"}, &dep); err != nil {
			t.Fatalf("get deployment: %v", err)
		}
		return dep.Spec.Template.Spec.Containers[0].Image
	}
	setImage := func(image string) {
		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, key, &cur); err != nil {
			t.Fatalf("get rollout: %v", err)
		}
		cur.Spec.CanaryImage = image
		if err := k8sClient.Update(ctx, &cur); err != nil {
			t.Fatalf("update image to %s: %v", image, err)
		}
	}
	waitSucceeded := func(image string, revisions int) {
		waitForCondition(t, 20*time.Second, "undo-rollout Succeeded on "+image, func() (bool, error) {
			cur := get()
			return cur.Status.Phase == rolloutv1alpha1.PhaseSucceeded && cur.Status.CanaryImage == image &&
				len(cur.Status.History) >= revisions && stableImage() == image, nil
		})
	}

	createDep(t, k8sClient, "undo-app", "app:v0", 2)
	cr := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "undo-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "undo-app"},
			CanaryImage: "app:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 50, Pause: &metav1.Duration{Duration: 100 * time.Millisecond}}, {SetWeight: 100}},
		},
	}
	if err := k8sClient.Create(ctx, cr); err != nil {
		t.Fatalf("create rollout: %v", err)
	}
	waitSucceeded("app:v2", 1)
	setImage("app:v3")
	waitSucceeded("app:v3", 2)

	history := get().Status.History
	if len(history) != 2 || history[0].Image != "app:v2" || history[1].Image != "app:v3" {
		t.Fatalf("unexpected history: %+v", history)
	}

	// Dry run leaves the cluster untouched.
	out, err := runCLI("undo", "undo-rollout", "--dry-run")
	if err != nil || !strings.Contains(out, "dry run") || !strings.Contains(out, "app:v3 -> app:v2") {
		t.Fatalf("dry-run undo: err=%v out=%s", err, out)
	}
	if got := get().Spec.CanaryImage; got != "app:v3" {
		t.Fatalf("dry run changed canaryImage to %s", got)
	}

	// Undo restores the previous completed revision (app:v2) and the controller rolls it out.
	out, err = runCLI("undo", "undo-rollout")
	if err != nil {
		t.Fatalf("undo: %v (%s)", err, out)
	}
	if !strings.Contains(out, "app:v3 -> app:v2") || !strings.Contains(out, "revision 1") {
		t.Fatalf("unexpected undo output: %s", out)
	}
	waitSucceeded("app:v2", 3)
	cur := get()
	if last := cur.Status.History[len(cur.Status.History)-1]; last.Image != "app:v2" || last.PreviousImage != "app:v3" || last.Outcome != rolloutv1alpha1.OutcomeCompleted {
		t.Fatalf("unexpected history after undo: %+v", cur.Status.History)
	}

	// --to-revision can target an older revision explicitly.
	out, err = runCLI("undo", "undo-rollout", "--to-revision", "2")
	if err != nil {
		t.Fatalf("undo --to-revision 2: %v (%s)", err, out)
	}
	waitSucceeded("app:v3", 4)

	if _, err := runCLI("undo", "undo-rollout", "--to-revision", "42"); err == nil || !strings.Contains(err.Error(), "revision 42 not found") {
		t.Fatalf("expected missing revision error, got %v", err)
	}
}
