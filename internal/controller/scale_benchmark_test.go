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
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

const (
	scaleTestEnv          = "ROLLOUTGUARD_SCALE_TEST"
	scaleConcurrency      = 8
	scaleNamespace        = "scale-bench"
	scaleCreateWorkers    = 16
	scalePollInterval     = 20 * time.Millisecond
	scaleConvergenceLimit = 5 * time.Minute
)

// instrumentedReconciler wraps the real reconciler to count reconciliations and record their latency.
type instrumentedReconciler struct {
	inner *CanaryRolloutReconciler

	mu        sync.Mutex
	latencies []time.Duration
	errors    atomic.Int64
}

func (i *instrumentedReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	start := time.Now()
	res, err := i.inner.Reconcile(ctx, req)
	elapsed := time.Since(start)
	i.mu.Lock()
	i.latencies = append(i.latencies, elapsed)
	i.mu.Unlock()
	if err != nil {
		i.errors.Add(1)
	}
	return res, err
}

func (i *instrumentedReconciler) snapshot() []time.Duration {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]time.Duration(nil), i.latencies...)
}

type scaleResult struct {
	rollouts        int
	concurrency     int
	convergence     time.Duration
	reconciles      int
	reconcileErrors int64
	throughput      float64
	p50, p95, p99   time.Duration
	max             time.Duration
	heapAllocBefore uint64
	heapAllocAfter  uint64
	totalAllocDelta uint64
	numGCDelta      uint32
	heapObjects     uint64
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted))*p+0.999999) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func scaleDeployment(name string, replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: scaleNamespace, Labels: map[string]string{"app": name}},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app:v1"}}},
			},
		},
	}
}

func scaleService(name string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: scaleNamespace},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": name},
			Ports:    []corev1.ServicePort{{Port: 80, TargetPort: intstr.FromInt32(8080)}},
		},
	}
}

// runScaleHarness starts a real envtest apiserver and CanaryRolloutReconciler, creates n rollouts
// concurrently, waits for all of them to reach Succeeded, and returns the measured results.
func runScaleHarness(t *testing.T, n int) scaleResult {
	t.Helper()

	scheme := kruntime.NewScheme()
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
		t.Fatalf("failed to start envtest: %v", err)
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
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		Recorder:                mgr.GetEventRecorder("rolloutguard-scale-bench"),
		Router:                  NewReplicaTrafficRouter(mgr.GetClient()),
		Analyzer:                NoopAnalyzer{},
		MaxConcurrentReconciles: scaleConcurrency,
	}
	instrumented := &instrumentedReconciler{inner: reconciler}
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.CanaryRollout{}).
		Owns(&appsv1.Deployment{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: scaleConcurrency}).
		Named("canaryrollout-scale").
		Complete(instrumented); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup controller: %v", err)
	}

	mgrCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mgrCtx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("manager exited with error: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("timed out waiting for manager shutdown")
		}
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	}()
	syncCtx, syncCancel := context.WithTimeout(mgrCtx, 30*time.Second)
	defer syncCancel()
	if !mgr.GetCache().WaitForCacheSync(syncCtx) {
		t.Fatal("cache sync failed")
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("direct client: %v", err)
	}
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: scaleNamespace}}); err != nil {
		t.Fatalf("create namespace: %v", err)
	}

	// Pre-create target Deployments and Services so the timed window measures rollout convergence.
	parallelFor(t, n, func(i int) error {
		app := fmt.Sprintf("scale-app-%03d", i)
		if err := c.Create(ctx, scaleDeployment(app, 4)); err != nil {
			return err
		}
		return c.Create(ctx, scaleService(app))
	})

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	start := time.Now()
	parallelFor(t, n, func(i int) error {
		app := fmt.Sprintf("scale-app-%03d", i)
		return c.Create(ctx, &rolloutv1alpha1.CanaryRollout{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("scale-rollout-%03d", i), Namespace: scaleNamespace},
			Spec: rolloutv1alpha1.CanaryRolloutSpec{
				TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: app},
				CanaryImage: "app:v2",
				Steps: []rolloutv1alpha1.CanaryStep{
					{SetWeight: 20},
					{SetWeight: 50},
					{SetWeight: 100},
				},
			},
		})
	})

	deadline := time.Now().Add(scaleConvergenceLimit)
	var convergence time.Duration
	for {
		var list rolloutv1alpha1.CanaryRolloutList
		if err := c.List(ctx, &list, client.InNamespace(scaleNamespace)); err != nil {
			t.Fatalf("list rollouts: %v", err)
		}
		succeeded, degraded := 0, 0
		for i := range list.Items {
			switch list.Items[i].Status.Phase {
			case rolloutv1alpha1.PhaseSucceeded:
				succeeded++
			case rolloutv1alpha1.PhaseDegraded:
				degraded++
			}
		}
		if degraded > 0 {
			t.Fatalf("%d rollouts unexpectedly reached Degraded", degraded)
		}
		if succeeded == n && len(list.Items) == n {
			convergence = time.Since(start)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d rollouts reached Succeeded within %s", succeeded, n, scaleConvergenceLimit)
		}
		time.Sleep(scalePollInterval)
	}

	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	lat := instrumented.snapshot()
	sort.Slice(lat, func(a, b int) bool { return lat[a] < lat[b] })
	res := scaleResult{
		rollouts:        n,
		concurrency:     scaleConcurrency,
		convergence:     convergence,
		reconciles:      len(lat),
		reconcileErrors: instrumented.errors.Load(),
		throughput:      float64(len(lat)) / convergence.Seconds(),
		p50:             percentile(lat, 0.50),
		p95:             percentile(lat, 0.95),
		p99:             percentile(lat, 0.99),
		heapAllocBefore: before.HeapAlloc,
		heapAllocAfter:  after.HeapAlloc,
		totalAllocDelta: after.TotalAlloc - before.TotalAlloc,
		numGCDelta:      after.NumGC - before.NumGC,
		heapObjects:     after.HeapObjects,
	}
	if len(lat) > 0 {
		res.max = lat[len(lat)-1]
	}
	return res
}

func parallelFor(t *testing.T, n int, fn func(i int) error) {
	t.Helper()
	sem := make(chan struct{}, scaleCreateWorkers)
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			errs[i] = fn(i)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("parallel create %d: %v", i, err)
		}
	}
}

func mib(b uint64) float64 { return float64(b) / (1024 * 1024) }

func printScaleSummary(t *testing.T, r scaleResult) {
	t.Helper()
	t.Logf("\nRolloutGuard concurrent scale benchmark (envtest kube-apiserver + controller manager)\n"+
		"+-----------------------------------+----------------------+\n"+
		"| %-33s | %20s |\n"+
		"+-----------------------------------+----------------------+\n"+
		"| %-33s | %20s |\n"+
		"| %-33s | %20d |\n"+
		"| %-33s | %20d |\n"+
		"| %-33s | %20d |\n"+
		"| %-33s | %20s |\n"+
		"| %-33s | %20d |\n"+
		"| %-33s | %20d |\n"+
		"| %-33s | %20.1f |\n"+
		"| %-33s | %20s |\n"+
		"| %-33s | %20s |\n"+
		"| %-33s | %20s |\n"+
		"| %-33s | %20s |\n"+
		"| %-33s | %17.2f MiB |\n"+
		"| %-33s | %17.2f MiB |\n"+
		"| %-33s | %17.2f MiB |\n"+
		"| %-33s | %20d |\n"+
		"| %-33s | %20d |\n"+
		"+-----------------------------------+----------------------+",
		"Metric", "Value",
		"Go version", runtime.Version(),
		"GOMAXPROCS", runtime.GOMAXPROCS(0),
		"Concurrent rollouts (N)", r.rollouts,
		"MaxConcurrentReconciles", r.concurrency,
		"Total convergence time", r.convergence.Round(time.Millisecond),
		"Total reconciles", r.reconciles,
		"Reconcile errors", r.reconcileErrors,
		"Throughput (reconciles/sec)", r.throughput,
		"Reconcile latency p50", r.p50.Round(time.Microsecond),
		"Reconcile latency p95", r.p95.Round(time.Microsecond),
		"Reconcile latency p99", r.p99.Round(time.Microsecond),
		"Reconcile latency max", r.max.Round(time.Microsecond),
		"HeapAlloc before", mib(r.heapAllocBefore),
		"HeapAlloc after", mib(r.heapAllocAfter),
		"TotalAlloc during run", mib(r.totalAllocDelta),
		"NumGC during run", r.numGCDelta,
		"HeapObjects after", r.heapObjects,
	)
}

func assertScaleResult(t *testing.T, r scaleResult) {
	t.Helper()
	if r.reconciles == 0 {
		t.Fatal("no reconciles recorded")
	}
	if r.convergence <= 0 {
		t.Fatal("convergence time not recorded")
	}
}

// TestScaleHarnessSmoke continuously verifies the concurrent scale harness in CI with a small N.
func TestScaleHarnessSmoke(t *testing.T) {
	res := runScaleHarness(t, 5)
	assertScaleResult(t, res)
	printScaleSummary(t, res)
}

// TestScale100ConcurrentRollouts runs the 100-rollout concurrent scale benchmark when
// ROLLOUTGUARD_SCALE_TEST=1 is set.
func TestScale100ConcurrentRollouts(t *testing.T) {
	if os.Getenv(scaleTestEnv) != "1" {
		t.Skipf("set %s=1 to run the 100-rollout concurrent scale benchmark", scaleTestEnv)
	}
	res := runScaleHarness(t, 100)
	assertScaleResult(t, res)
	printScaleSummary(t, res)
}
