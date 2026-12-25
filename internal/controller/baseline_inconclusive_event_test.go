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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
)

func strPtrCtrl(s string) *string { return &s }

func newBaselineTestDeployment(name, image string, replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "app", Image: image}},
				},
			},
		},
	}
}

func TestRecordEventEscapesPercent(t *testing.T) {
	t.Parallel()

	recorder := events.NewFakeRecorder(4)
	r := &CanaryRolloutReconciler{Recorder: recorder}
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "default"},
	}

	r.recordEvent(rollout, corev1.EventTypeNormal, "StepWeightApplied",
		fmt.Sprintf("Shifted canary weight to %d%% (step %d/%d)", 20, 1, 4))

	select {
	case ev := <-recorder.Events:
		if !strings.Contains(ev, "Shifted canary weight to 20% (step 1/4)") {
			t.Fatalf("unexpected formatted event: %q", ev)
		}
		if strings.Contains(ev, "%!(") || strings.Contains(ev, "MISSING") {
			t.Fatalf("event contains fmt interpolation bug: %q", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for recorded event")
	}
}

func TestBaselineSLOAndInconclusiveEnvtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; skipping envtest integration test")
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add clientgo scheme: %v", err)
	}
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add rollout scheme: %v", err)
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "crd", "bases")},
	}
	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	defer func() {
		if stopErr := testEnv.Stop(); stopErr != nil {
			t.Errorf("stop envtest: %v", stopErr)
		}
	}()

	skipNameValidation := true
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: &skipNameValidation},
	})
	if err != nil {
		t.Fatalf("create manager: %v", err)
	}

	fakeRecorder := events.NewFakeRecorder(64)
	reconciler := &CanaryRolloutReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Recorder:         fakeRecorder,
		Analyzer:         analysis.NewTemplateAnalyzer(mgr.GetClient()),
		AnalysisInterval: 25 * time.Millisecond,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		t.Fatalf("setup reconciler: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgrDone := make(chan struct{})
	go func() {
		defer close(mgrDone)
		if startErr := mgr.Start(ctx); startErr != nil {
			t.Errorf("manager exited with error: %v", startErr)
		}
	}()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("manager cache did not sync")
	}

	k8sClient := mgr.GetClient()

	var (
		mu             sync.RWMutex
		canaryValues   = map[string]string{}
		baselineValues = map[string]string{}
		warmupCalls    atomic.Int32
	)

	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		w.Header().Set("Content-Type", "application/json")

		// Warmup rollout: return empty vector for first 2 canary queries, then healthy 0.015.
		if strings.Contains(q, "warmup-rollout-canary") {
			if warmupCalls.Add(1) <= 2 {
				_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.015"]}]}}`)
			return
		}

		// Always-empty rollout: always return empty vector.
		if strings.Contains(q, "empty-rollout-canary") {
			_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
			return
		}

		mu.RLock()
		defer mu.RUnlock()
		for key, val := range baselineValues {
			if strings.Contains(q, "baseline") && strings.Contains(q, key) {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"%s"]}]}}`, val)
				return
			}
		}
		for key, val := range canaryValues {
			if strings.Contains(q, key) {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"%s"]}]}}`, val)
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"0.01"]}]}}`)
	}))
	defer promSrv.Close()

	tmpl := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "baseline-err-delta", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address:       promSrv.URL,
				Query:         `canary_err{app="{{.CanaryDeployment}}"}`,
				BaselineQuery: `baseline_err{app="{{.TargetDeployment}}"}`,
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{
				MaxDelta: strPtrCtrl("0.02"),
			},
		},
	}
	if err := k8sClient.Create(ctx, tmpl); err != nil {
		t.Fatalf("create MetricTemplate: %v", err)
	}

	t.Run("inconclusive samples retry then succeed once traffic arrives", func(t *testing.T) {
		if err := k8sClient.Create(ctx, newBaselineTestDeployment("warmup-app", "app:v1", 2)); err != nil {
			t.Fatalf("create Deployment: %v", err)
		}
		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "warmup-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "warmup-app"},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 50, Pause: &metav1.Duration{Duration: 20 * time.Millisecond}},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					Templates:         []rolloutv1alpha1.MetricTemplateRef{{Name: "baseline-err-delta"}},
					FailureLimit:      1,
					InconclusiveLimit: 4,
				},
			},
		}
		if err := k8sClient.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 10*time.Second, "warmup-rollout Succeeded after inconclusive retries", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "warmup-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseSucceeded, fmt.Errorf("phase=%s failed=%d inconclusive=%d",
				cur.Status.Phase, cur.Status.FailedChecks, cur.Status.InconclusiveChecks)
		})

		var final rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "warmup-rollout", Namespace: "default"}, &final); err != nil {
			t.Fatalf("get final rollout: %v", err)
		}
		if final.Status.FailedChecks != 0 {
			t.Fatalf("expected 0 failedChecks during inconclusive warmup, got %d", final.Status.FailedChecks)
		}
		if final.Status.InconclusiveChecks < 2 {
			t.Fatalf("expected >= 2 inconclusiveChecks recorded, got %d", final.Status.InconclusiveChecks)
		}
	})

	t.Run("exceeding inconclusiveLimit triggers automatic rollback", func(t *testing.T) {
		if err := k8sClient.Create(ctx, newBaselineTestDeployment("empty-app", "app:v1", 2)); err != nil {
			t.Fatalf("create Deployment: %v", err)
		}
		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "empty-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "empty-app"},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 50, Pause: &metav1.Duration{Duration: 20 * time.Millisecond}},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					Templates:         []rolloutv1alpha1.MetricTemplateRef{{Name: "baseline-err-delta"}},
					FailureLimit:      5,
					InconclusiveLimit: 2,
				},
			},
		}
		if err := k8sClient.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 10*time.Second, "empty-rollout Degraded after inconclusiveLimit", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "empty-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseDegraded, fmt.Errorf("phase=%s inconclusive=%d",
				cur.Status.Phase, cur.Status.InconclusiveChecks)
		})

		var dep appsv1.Deployment
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "empty-app", Namespace: "default"}, &dep); err != nil {
			t.Fatalf("get stable Deployment: %v", err)
		}
		if dep.Spec.Template.Spec.Containers[0].Image != "app:v1" {
			t.Fatalf("stable image = %q, want app:v1", dep.Spec.Template.Spec.Containers[0].Image)
		}
	})

	t.Run("baseline delta breach triggers rollback", func(t *testing.T) {
		mu.Lock()
		canaryValues["delta-rollout-canary"] = "0.06"
		baselineValues["delta-app"] = "0.01"
		mu.Unlock()

		if err := k8sClient.Create(ctx, newBaselineTestDeployment("delta-app", "app:v1", 2)); err != nil {
			t.Fatalf("create Deployment: %v", err)
		}
		rollout := &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: "delta-rollout", Namespace: "default"},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "delta-app"},
				CanaryImage: "app:v2-regressed",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 50, Pause: &metav1.Duration{Duration: 20 * time.Millisecond}},
					{SetWeight: 100},
				},
				Analysis: &rolloutv1alpha1.AnalysisSpec{
					Templates:    []rolloutv1alpha1.MetricTemplateRef{{Name: "baseline-err-delta"}},
					FailureLimit: 2,
				},
			},
		}
		if err := k8sClient.Create(ctx, rollout); err != nil {
			t.Fatalf("create CanaryRollout: %v", err)
		}

		waitFor(t, 10*time.Second, "delta-rollout Degraded on baseline delta breach", func() (bool, error) {
			var cur rolloutv1alpha1.CanaryRollout
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: "delta-rollout", Namespace: "default"}, &cur); err != nil {
				return false, err
			}
			return cur.Status.Phase == rolloutv1alpha1.PhaseDegraded, fmt.Errorf("phase=%s failed=%d msg=%s",
				cur.Status.Phase, cur.Status.FailedChecks, cur.Status.LastAnalysisMessage)
		})

		var cur rolloutv1alpha1.CanaryRollout
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: "delta-rollout", Namespace: "default"}, &cur); err != nil {
			t.Fatalf("get rollout: %v", err)
		}
		if !strings.Contains(cur.Status.LastAnalysisMessage, "exceeds maxDelta") {
			t.Fatalf("unexpected lastAnalysisMessage: %q", cur.Status.LastAnalysisMessage)
		}
	})

	// Stop the manager before draining recorded events to avoid racing with in-flight reconciles.
	cancel()
	<-mgrDone
	close(fakeRecorder.Events)
	var sawWeightEvent bool
	for ev := range fakeRecorder.Events {
		if strings.Contains(ev, "%!(") || strings.Contains(ev, "MISSING") {
			t.Fatalf("emitted event contains fmt formatting bug: %q", ev)
		}
		if strings.Contains(ev, "Shifted canary weight to 50% (step 1/2)") {
			sawWeightEvent = true
		}
	}
	if !sawWeightEvent {
		t.Fatalf("expected properly formatted StepWeightApplied event with literal %%")
	}
}
