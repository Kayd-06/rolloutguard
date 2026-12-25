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
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

type stubAnalyzer struct {
	mu      sync.RWMutex
	results map[string]AnalysisResult
}

func newStubAnalyzer() *stubAnalyzer {
	return &stubAnalyzer{results: make(map[string]AnalysisResult)}
}

func (s *stubAnalyzer) Set(rolloutName string, res AnalysisResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[rolloutName] = res
}

func (s *stubAnalyzer) Evaluate(_ context.Context, rollout *rolloutv1alpha1.CanaryRollout) (AnalysisResult, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if res, ok := s.results[rollout.Name]; ok {
		return res, nil
	}
	return AnalysisResult{Passed: true, Message: "ok"}, nil
}

type envTestHarness struct {
	client   client.Client
	analyzer *stubAnalyzer
	cancel   context.CancelFunc
	testEnv  *envtest.Environment
	done     chan error
}

func startEnvTest(t *testing.T) *envTestHarness {
	t.Helper()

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
	}

	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if binDir := detectLocalEnvtestAssets(); binDir != "" {
			testEnv.BinaryAssetsDirectory = binDir
		}
	}

	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("failed to start envtest (ensure KUBEBUILDER_ASSETS is set via setup-envtest): %v", err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		_ = testEnv.Stop()
		t.Fatalf("failed to create manager: %v", err)
	}

	analyzer := newStubAnalyzer()
	reconciler := &CanaryRolloutReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Recorder:         mgr.GetEventRecorder("rolloutguard-test"),
		Router:           NewReplicaTrafficRouter(mgr.GetClient()),
		Analyzer:         analyzer,
		AnalysisInterval: 50 * time.Millisecond,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("failed to setup controller: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- mgr.Start(ctx)
	}()

	// Wait for cache sync before running assertions.
	syncCtx, syncCancel := context.WithTimeout(ctx, 10*time.Second)
	defer syncCancel()
	if !mgr.GetCache().WaitForCacheSync(syncCtx) {
		cancel()
		_ = testEnv.Stop()
		t.Fatal("manager cache failed to sync")
	}

	// Direct uncached client for deterministic assertions.
	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		cancel()
		_ = testEnv.Stop()
		t.Fatalf("failed to create direct client: %v", err)
	}

	h := &envTestHarness{
		client:   k8sClient,
		analyzer: analyzer,
		cancel:   cancel,
		testEnv:  testEnv,
		done:     done,
	}

	t.Cleanup(func() {
		h.cancel()
		select {
		case err := <-h.done:
			if err != nil {
				t.Errorf("manager exited with error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("timed out waiting for manager shutdown")
		}
		if err := h.testEnv.Stop(); err != nil {
			t.Errorf("failed to stop envtest: %v", err)
		}
	})

	return h
}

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

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := cond()
		if ok {
			return
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s (last err: %v)", timeout, desc, lastErr)
}

func createSampleDeployment(t *testing.T, c client.Client, name, image string, replicas int32) {
	t.Helper()
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{"app": name},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": name},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": name},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "app", Image: image},
					},
				},
			},
		},
	}
	if err := c.Create(context.Background(), dep); err != nil {
		t.Fatalf("create deployment %s: %v", name, err)
	}
}

func TestCanaryRolloutControllerEnvtest(t *testing.T) {
	h := startEnvTest(t)
	ctx := context.Background()

	t.Run("happy path multi-step rollout and fresh cycle on image update", func(t *testing.T) {
		createSampleDeployment(t, h.client, "demo-app", "nginx:1.25", 4)

		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "demo-rollout",
				Namespace: "default",
			},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "demo-app"},
				CanaryImage: "nginx:1.26",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 25, Pause: &metav1.Duration{Duration: 100 * time.Millisecond}},
					{SetWeight: 50, Pause: &metav1.Duration{Duration: 100 * time.Millisecond}},
					{SetWeight: 100},
				},
			},
		}
		if err := h.client.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 15*time.Second, "demo-rollout Succeeded", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := h.client.Get(ctx, types.NamespacedName{Name: "demo-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
		})

		var cur rolloutv1alpha1.CanaryRollout
		if err := h.client.Get(ctx, types.NamespacedName{Name: "demo-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout: %v", err)
		}
		if cur.Status.CurrentWeight != 100 {
			t.Fatalf("CurrentWeight = %d, want 100", cur.Status.CurrentWeight)
		}
		if cur.Status.StableImage != "nginx:1.26" {
			t.Fatalf("StableImage = %q, want nginx:1.26", cur.Status.StableImage)
		}
		if !meta.IsStatusConditionTrue(cur.Status.Conditions, ConditionReady) {
			t.Fatalf("expected Ready condition to be True, got %+v", cur.Status.Conditions)
		}

		var stable appsv1.Deployment
		if err := h.client.Get(ctx, types.NamespacedName{Name: "demo-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable deployment: %v", err)
		}
		if stable.Spec.Template.Spec.Containers[0].Image != "nginx:1.26" {
			t.Fatalf("stable image = %q, want nginx:1.26", stable.Spec.Template.Spec.Containers[0].Image)
		}
		if stable.Spec.Replicas == nil || *stable.Spec.Replicas != 4 {
			t.Fatalf("stable replicas = %v, want 4", stable.Spec.Replicas)
		}

		var canary appsv1.Deployment
		if err := h.client.Get(ctx, types.NamespacedName{Name: CanaryDeploymentName("demo-rollout"), Namespace: "default"}, &canary); err != nil {
			t.Fatalf("get canary deployment: %v", err)
		}
		if canary.Labels[RoleLabelKey] != RoleCanary {
			t.Fatalf("canary role label = %q, want %q", canary.Labels[RoleLabelKey], RoleCanary)
		}
		if canary.Spec.Replicas == nil || *canary.Spec.Replicas != 0 {
			t.Fatalf("canary replicas = %v, want 0", canary.Spec.Replicas)
		}
		if len(canary.OwnerReferences) == 0 || canary.OwnerReferences[0].Name != "demo-rollout" {
			t.Fatalf("expected controller ownerReference to demo-rollout, got %+v", canary.OwnerReferences)
		}

		// Trigger a fresh rollout cycle by updating CanaryImage after Succeeded.
		cur.Spec.CanaryImage = "nginx:1.27"
		if err := h.client.Update(ctx, &cur); err != nil {
			t.Fatalf("update CanaryImage: %v", err)
		}
		waitFor(t, 15*time.Second, "fresh rollout cycle promotes nginx:1.27", func() (bool, error) {
			var next rolloutv1alpha1.CanaryRollout
			if err := h.client.Get(ctx, types.NamespacedName{Name: "demo-rollout", Namespace: "default"}, &next); err != nil {
				return false, err
			}
			return next.Status.Phase == rolloutv1alpha1.PhaseSucceeded && next.Status.StableImage == "nginx:1.27", nil
		})
	})

	t.Run("automatic rollback when analyzer exceeds FailureLimit", func(t *testing.T) {
		createSampleDeployment(t, h.client, "slo-app", "app:v1", 4)
		h.analyzer.Set("slo-rollout", AnalysisResult{Passed: false, Message: "error rate 8% > 1%"})

		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "slo-rollout",
				Namespace: "default",
			},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "slo-app"},
				CanaryImage: "app:v2-buggy",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 25, Pause: &metav1.Duration{Duration: 5 * time.Second}},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					FailureLimit: 2,
				},
			},
		}
		if err := h.client.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 15*time.Second, "slo-rollout Degraded", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := h.client.Get(ctx, types.NamespacedName{Name: "slo-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
		})

		var cur rolloutv1alpha1.CanaryRollout
		if err := h.client.Get(ctx, types.NamespacedName{Name: "slo-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout: %v", err)
		}
		if cur.Status.FailedChecks < 2 {
			t.Fatalf("FailedChecks = %d, want >= 2", cur.Status.FailedChecks)
		}
		if cur.Status.CurrentWeight != 0 {
			t.Fatalf("CurrentWeight = %d, want 0", cur.Status.CurrentWeight)
		}
		if !meta.IsStatusConditionTrue(cur.Status.Conditions, ConditionDegraded) {
			t.Fatalf("expected Degraded condition to be True, got %+v", cur.Status.Conditions)
		}

		var stable appsv1.Deployment
		if err := h.client.Get(ctx, types.NamespacedName{Name: "slo-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable deployment: %v", err)
		}
		if stable.Spec.Template.Spec.Containers[0].Image != "app:v1" {
			t.Fatalf("stable image = %q, want app:v1", stable.Spec.Template.Spec.Containers[0].Image)
		}
		if stable.Spec.Replicas == nil || *stable.Spec.Replicas != 4 {
			t.Fatalf("stable replicas = %v, want 4", stable.Spec.Replicas)
		}

		var canary appsv1.Deployment
		if err := h.client.Get(ctx, types.NamespacedName{Name: CanaryDeploymentName("slo-rollout"), Namespace: "default"}, &canary); err != nil {
			t.Fatalf("get canary deployment: %v", err)
		}
		if canary.Spec.Replicas == nil || *canary.Spec.Replicas != 0 {
			t.Fatalf("canary replicas = %v, want 0", canary.Spec.Replicas)
		}
	})

	t.Run("manual paused and abort behavior", func(t *testing.T) {
		createSampleDeployment(t, h.client, "ctrl-app", "app:v1", 4)

		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "ctrl-rollout",
				Namespace: "default",
			},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "ctrl-app"},
				CanaryImage: "app:v2",
				Paused:      true,
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 25, Pause: &metav1.Duration{Duration: 10 * time.Minute}},
					{SetWeight: 100},
				},
			},
		}
		if err := h.client.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 10*time.Second, "ctrl-rollout Paused condition", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := h.client.Get(ctx, types.NamespacedName{Name: "ctrl-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return meta.IsStatusConditionTrue(cur.Status.Conditions, ConditionPaused), nil
		})

		// Unpause and confirm it reaches Analyzing at 25% weight.
		var cur rolloutv1alpha1.CanaryRollout
		if err := h.client.Get(ctx, types.NamespacedName{Name: "ctrl-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout: %v", err)
		}
		cur.Spec.Paused = false
		if err := h.client.Update(ctx, &cur); err != nil {
			t.Fatalf("unpause rollout: %v", err)
		}

		waitFor(t, 10*time.Second, "ctrl-rollout Analyzing at 25%", func() (bool, error) {
			var next rolloutv1alpha1.CanaryRollout
			if err := h.client.Get(ctx, types.NamespacedName{Name: "ctrl-rollout", Namespace: "default"}, &next); err != nil {
				return false, err
			}
			return next.Status.Phase == rolloutv1alpha1.PhaseAnalyzing && next.Status.CurrentWeight == 25, nil
		})

		// Trigger manual Abort.
		if err := h.client.Get(ctx, types.NamespacedName{Name: "ctrl-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout before abort: %v", err)
		}
		cur.Spec.Abort = true
		if err := h.client.Update(ctx, &cur); err != nil {
			t.Fatalf("abort rollout: %v", err)
		}

		waitFor(t, 10*time.Second, "ctrl-rollout Degraded after abort", func() (bool, error) {
			var next rolloutv1alpha1.CanaryRollout
			if err := h.client.Get(ctx, types.NamespacedName{Name: "ctrl-rollout", Namespace: "default"}, &next); err != nil {
				return false, err
			}
			return next.Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
		})

		var stable appsv1.Deployment
		if err := h.client.Get(ctx, types.NamespacedName{Name: "ctrl-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable deployment: %v", err)
		}
		if stable.Spec.Template.Spec.Containers[0].Image != "app:v1" {
			t.Fatalf("stable image = %q, want app:v1", stable.Spec.Template.Spec.Containers[0].Image)
		}
		if stable.Spec.Replicas == nil || *stable.Spec.Replicas != 4 {
			t.Fatalf("stable replicas = %v, want 4", stable.Spec.Replicas)
		}
	})

	t.Run("finalizer cleans up canary and restores stable replicas on deletion", func(t *testing.T) {
		createSampleDeployment(t, h.client, "del-app", "app:v1", 6)

		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "del-rollout",
				Namespace: "default",
			},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "del-app"},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 50, Pause: &metav1.Duration{Duration: 10 * time.Minute}},
					{SetWeight: 100},
				},
			},
		}
		if err := h.client.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 10*time.Second, "del-rollout Analyzing at 50% with finalizer", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := h.client.Get(ctx, types.NamespacedName{Name: "del-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseAnalyzing &&
				cur.Status.CurrentWeight == 50 &&
				controllerutil.ContainsFinalizer(&cur, FinalizerName), nil
		})

		// Verify stable was scaled down to 2 before deletion.
		var stable appsv1.Deployment
		if err := h.client.Get(ctx, types.NamespacedName{Name: "del-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable before delete: %v", err)
		}
		if stable.Spec.Replicas == nil || *stable.Spec.Replicas != 3 {
			t.Fatalf("expected stable replicas=3 at 50%% weight, got %v", stable.Spec.Replicas)
		}

		// Delete CanaryRollout and confirm finalizer cleans up canary and restores stable replicas to 4.
		var cur rolloutv1alpha1.CanaryRollout
		if err := h.client.Get(ctx, types.NamespacedName{Name: "del-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout for delete: %v", err)
		}
		if err := h.client.Delete(ctx, &cur); err != nil {
			t.Fatalf("delete rollout: %v", err)
		}

		waitFor(t, 10*time.Second, "del-rollout fully deleted", func() (bool, error) {
			var check rolloutv1alpha1.CanaryRollout
			err := h.client.Get(ctx, types.NamespacedName{Name: "del-rollout", Namespace: "default"}, &check)
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, fmt.Errorf("still exists: %v", err)
		})

		waitFor(t, 10*time.Second, "canary deployment deleted", func() (bool, error) {
			var canary appsv1.Deployment
			err := h.client.Get(ctx, types.NamespacedName{Name: CanaryDeploymentName("del-rollout"), Namespace: "default"}, &canary)
			return apierrors.IsNotFound(err), err
		})

		if err := h.client.Get(ctx, types.NamespacedName{Name: "del-app", Namespace: "default"}, &stable); err != nil {
			t.Fatalf("get stable after delete: %v", err)
		}
		if stable.Spec.Replicas == nil || *stable.Spec.Replicas != 6 {
			t.Fatalf("stable replicas after deletion = %v, want 6", stable.Spec.Replicas)
		}
	})
}
