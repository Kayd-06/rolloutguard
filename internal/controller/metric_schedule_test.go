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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
)

type metricProbe struct {
	healthy atomic.Bool
	calls   atomic.Int32
}

type metricSpec struct {
	name     string
	interval time.Duration
	limit    int32
	healthy  bool
	critical bool
}

type metricFixture struct {
	t        *testing.T
	c        client.Client
	r        *CanaryRolloutReconciler
	now      time.Time
	name     string
	probes   map[string]*metricProbe
	analyzer *analysis.TemplateAnalyzer
}

func metricScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := rolloutv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func newMetricFixture(t *testing.T, c client.Client, name string, specs []metricSpec, rolloutLimit int32, mutate func(*rolloutv1alpha1.CanaryRollout)) *metricFixture {
	t.Helper()
	ctx := context.Background()
	if c == nil {
		c = fake.NewClientBuilder().WithScheme(metricScheme(t)).
			WithStatusSubresource(&rolloutv1alpha1.CanaryRollout{}).Build()
	}
	f := &metricFixture{
		t: t, c: c, name: name,
		now:    time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		probes: map[string]*metricProbe{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p, ok := f.probes[strings.TrimPrefix(req.URL.Path, "/")]
		if !ok {
			http.NotFound(w, req)
			return
		}
		p.calls.Add(1)
		if !p.healthy.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	createSampleDeployment(t, c, name, "app:v1", 2)
	cfg := &rolloutv1alpha1.AnalysisSpec{FailureLimit: rolloutLimit}
	for _, sp := range specs {
		p := &metricProbe{}
		p.healthy.Store(sp.healthy)
		f.probes[sp.name] = p
		mt := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-" + sp.name, Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider:     rolloutv1alpha1.MetricProviderHTTP,
				HTTP:         &rolloutv1alpha1.HTTPProviderSpec{URL: srv.URL + "/" + sp.name},
				FailureLimit: sp.limit,
			},
		}
		if sp.interval > 0 {
			mt.Spec.Interval = &metav1.Duration{Duration: sp.interval}
		}
		if err := c.Create(ctx, mt); err != nil {
			t.Fatal(err)
		}
		cfg.Templates = append(cfg.Templates, rolloutv1alpha1.MetricTemplateRef{Name: mt.Name, Critical: sp.critical})
	}

	ro := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Finalizers: []string{FinalizerName}},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: name},
			CanaryImage: "app:v2",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 20, ManualGate: true},
				{SetWeight: 100},
			},
			Analysis: cfg,
		},
	}
	if mutate != nil {
		mutate(ro)
	}
	if err := c.Create(ctx, ro); err != nil {
		t.Fatal(err)
	}
	start := metav1.NewTime(f.now)
	ro.Status.Phase = rolloutv1alpha1.PhaseAnalyzing
	ro.Status.StableImage = "app:v1"
	ro.Status.CanaryImage = "app:v2"
	ro.Status.CurrentWeight = 20
	ro.Status.StepStartedAt = &start
	if ro.Spec.BlueGreen != nil {
		down := metav1.NewTime(f.now.Add(10 * time.Minute))
		ro.Status.BlueGreen = &rolloutv1alpha1.BlueGreenStatus{
			State: rolloutv1alpha1.BlueGreenPrePromotionAnalysis,
		}
		if ro.Spec.BlueGreen.PrePromotionAnalysis == nil {
			ro.Status.BlueGreen.State = rolloutv1alpha1.BlueGreenScaleDownDelay
			ro.Status.BlueGreen.CutoverAt = &start
			ro.Status.BlueGreen.ScaleDownAt = &down
		}
	}
	if err := c.Status().Update(ctx, ro); err != nil {
		t.Fatal(err)
	}
	f.analyzer = analysis.NewTemplateAnalyzer(c)
	f.restart()
	return f
}

// restart creates a new reconciler, which must recover timing and counters from stored status.
func (f *metricFixture) restart() {
	f.r = &CanaryRolloutReconciler{
		Client:   f.c,
		Scheme:   f.c.Scheme(),
		Router:   NewReplicaTrafficRouter(f.c),
		Analyzer: f.analyzer,
		Clock:    func() time.Time { return f.now },
	}
}

func (f *metricFixture) get() rolloutv1alpha1.CanaryRollout {
	f.t.Helper()
	var ro rolloutv1alpha1.CanaryRollout
	if err := f.c.Get(context.Background(), types.NamespacedName{Name: f.name, Namespace: "default"}, &ro); err != nil {
		f.t.Fatal(err)
	}
	return ro
}

func (f *metricFixture) analyze(after time.Duration) ctrl.Result {
	f.t.Helper()
	f.now = f.now.Add(after)
	ro := f.get()
	ctx := context.Background()
	var res ctrl.Result
	var err error
	if ro.Spec.BlueGreen != nil {
		var stable appsv1.Deployment
		if e := f.c.Get(ctx, types.NamespacedName{Name: f.name, Namespace: "default"}, &stable); e != nil {
			f.t.Fatal(e)
		}
		if ro.Status.BlueGreen.State == rolloutv1alpha1.BlueGreenScaleDownDelay {
			res, err = f.r.bgScaleDownDelay(ctx, &ro, &stable)
		} else {
			res, err = f.r.bgPrePromotionAnalysis(ctx, &ro, &stable)
		}
	} else {
		res, err = f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&ro)})
	}
	if err != nil {
		f.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (f *metricFixture) calls(name string, want int32) {
	f.t.Helper()
	if got := f.probes[name].calls.Load(); got != want {
		f.t.Fatalf("%s probe calls = %d, want %d; status=%+v", name, got, want, f.get().Status)
	}
}

func (f *metricFixture) phase(want rolloutv1alpha1.RolloutPhase) {
	f.t.Helper()
	if ro := f.get(); ro.Status.Phase != want {
		f.t.Fatalf("phase = %s, want %s; status=%+v", ro.Status.Phase, want, ro.Status)
	}
}

func expectRequeue(t *testing.T, res ctrl.Result, want time.Duration) {
	t.Helper()
	if res.RequeueAfter != want {
		t.Fatalf("requeue after = %s, want %s", res.RequeueAfter, want)
	}
}

func checkMetricIntervals(t *testing.T, c client.Client, name string) {
	f := newMetricFixture(t, c, name, []metricSpec{
		{name: "slow", interval: 20 * time.Second, limit: 5, healthy: false},
		{name: "fast", healthy: true},
	}, 5, nil)

	expectRequeue(t, f.analyze(0), 5*time.Second)
	f.restart()
	expectRequeue(t, f.analyze(2*time.Second), 3*time.Second)
	f.calls("slow", 1)
	f.calls("fast", 1)

	expectRequeue(t, f.analyze(3*time.Second), 5*time.Second)
	f.calls("slow", 1)
	f.calls("fast", 2)

	// The cached failure of the slow metric must not be counted again.
	if got := f.get().Status.FailedChecks; got != 0 {
		t.Fatalf("rollout-level failed checks = %d, want 0", got)
	}

	f.probes["slow"].healthy.Store(true)
	expectRequeue(t, f.analyze(15*time.Second), 5*time.Second)
	f.calls("slow", 2)
	f.calls("fast", 3)
	f.phase(rolloutv1alpha1.PhaseAnalyzing)
}

func checkMetricFailureLimits(t *testing.T, c client.Client, name string) {
	// The metric tolerates three consecutive failures even though the rollout limit is one.
	f := newMetricFixture(t, c, name+"-a", []metricSpec{{name: "flaky", interval: 10 * time.Second, limit: 3}}, 1, nil)
	expectRequeue(t, f.analyze(0), 10*time.Second)
	f.phase(rolloutv1alpha1.PhaseAnalyzing)

	// Early reconciliations do not add failures.
	f.analyze(time.Second)
	f.calls("flaky", 1)

	// A successful check resets the consecutive counter.
	f.probes["flaky"].healthy.Store(true)
	f.analyze(9 * time.Second)
	f.phase(rolloutv1alpha1.PhaseAnalyzing)

	f.probes["flaky"].healthy.Store(false)
	f.analyze(10 * time.Second)
	f.phase(rolloutv1alpha1.PhaseAnalyzing)
	f.restart()
	f.analyze(10 * time.Second)
	f.phase(rolloutv1alpha1.PhaseAnalyzing)
	f.analyze(10 * time.Second)
	f.phase(rolloutv1alpha1.PhaseRollingBack)

	// A stricter metric limit rolls back before the rollout-level limit.
	s := newMetricFixture(t, c, name+"-b", []metricSpec{{name: "strict", limit: 1}}, 5, nil)
	s.analyze(0)
	s.phase(rolloutv1alpha1.PhaseRollingBack)

	// A metric without its own limit still uses the rollout-level limit.
	m := newMetricFixture(t, c, name+"-c", []metricSpec{
		{name: "tolerant", interval: 30 * time.Second, limit: 10},
		{name: "shared", interval: 5 * time.Second},
	}, 2, nil)
	m.analyze(0)
	m.phase(rolloutv1alpha1.PhaseAnalyzing)
	m.analyze(5 * time.Second)
	m.phase(rolloutv1alpha1.PhaseRollingBack)
	if got := m.get().Status.FailedChecks; got != 2 {
		t.Fatalf("shared failed checks = %d, want 2", got)
	}
}

func TestMetricTemplateInterval(t *testing.T) {
	checkMetricIntervals(t, nil, "unit-interval")
}

func TestMetricTemplateFailureLimits(t *testing.T) {
	checkMetricFailureLimits(t, nil, "unit-failure")
}

func TestMetricTemplateDefaults(t *testing.T) {
	f := newMetricFixture(t, nil, "unit-default", []metricSpec{{name: "default"}}, 2, nil)
	expectRequeue(t, f.analyze(0), 5*time.Second)
	f.phase(rolloutv1alpha1.PhaseAnalyzing)
	f.analyze(5 * time.Second)
	f.phase(rolloutv1alpha1.PhaseRollingBack)
	if got := f.get().Status.FailedChecks; got != 2 {
		t.Fatalf("failed checks = %d, want 2", got)
	}

	unset := newMetricFixture(t, nil, "unit-default-unset", []metricSpec{{name: "default"}}, 0, nil)
	unset.analyze(0)
	unset.phase(rolloutv1alpha1.PhaseRollingBack)
}

func TestMetricTemplateIntervalDuringSoak(t *testing.T) {
	f := newMetricFixture(t, nil, "unit-soak", []metricSpec{
		{name: "health", interval: 10 * time.Second, limit: 1, healthy: true},
	}, 1, func(ro *rolloutv1alpha1.CanaryRollout) {
		ro.Spec.Steps[0] = rolloutv1alpha1.CanaryStep{SetWeight: 20, Pause: &metav1.Duration{Duration: 25 * time.Second}}
	})
	expectRequeue(t, f.analyze(0), 10*time.Second)
	f.probes["health"].healthy.Store(false)
	f.analyze(10 * time.Second)
	f.calls("health", 2)
	f.phase(rolloutv1alpha1.PhaseRollingBack)

	g := newMetricFixture(t, nil, "unit-soak-pass", []metricSpec{
		{name: "health", interval: 10 * time.Second, healthy: true},
	}, 1, func(ro *rolloutv1alpha1.CanaryRollout) {
		ro.Spec.Steps[0] = rolloutv1alpha1.CanaryStep{SetWeight: 20, Pause: &metav1.Duration{Duration: 25 * time.Second}}
	})
	g.analyze(0)
	g.analyze(10 * time.Second)
	expectRequeue(t, g.analyze(10*time.Second), 5*time.Second)
	// At the end of the soak, the most recent successful sample is still within its interval.
	g.analyze(5 * time.Second)
	g.calls("health", 3)
	g.phase(rolloutv1alpha1.PhaseProgressing)
}

func metricBlueGreen(ro *rolloutv1alpha1.CanaryRollout) {
	cfg := ro.Spec.Analysis
	ro.Spec.Analysis = nil
	ro.Spec.Steps = nil
	ro.Spec.BlueGreen = &rolloutv1alpha1.BlueGreenSpec{PrePromotionAnalysis: cfg}
}

func TestMetricTemplateBlueGreen(t *testing.T) {
	f := newMetricFixture(t, nil, "unit-bg", []metricSpec{
		{name: "health", interval: 15 * time.Second, limit: 2},
	}, 1, metricBlueGreen)
	expectRequeue(t, f.analyze(0), 15*time.Second)
	f.phase(rolloutv1alpha1.PhaseAnalyzing)
	expectRequeue(t, f.analyze(5*time.Second), 10*time.Second)
	f.calls("health", 1)
	f.analyze(10 * time.Second)
	f.calls("health", 2)
	f.phase(rolloutv1alpha1.PhaseRollingBack)
}

func TestMetricTemplateWeightedScoring(t *testing.T) {
	f := newMetricFixture(t, nil, "unit-scored", []metricSpec{
		{name: "critical", interval: 10 * time.Second, limit: 2, critical: true},
		{name: "other", interval: 10 * time.Second, healthy: true},
	}, 1, func(ro *rolloutv1alpha1.CanaryRollout) {
		ro.Spec.Analysis.Scoring = &rolloutv1alpha1.ScoringSpec{}
	})
	f.analyze(0)
	f.phase(rolloutv1alpha1.PhaseAnalyzing)
	f.analyze(10 * time.Second)
	f.phase(rolloutv1alpha1.PhaseRollingBack)
}

func startMetricEnvTest(t *testing.T) client.Client {
	t.Helper()
	e := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "deploy", "helm", "rolloutguard", "crds")},
		ErrorIfCRDPathMissing: true,
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		e.BinaryAssetsDirectory = detectLocalEnvtestAssets()
	}
	cfg, err := e.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	c, err := client.New(cfg, client.Options{Scheme: metricScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMetricTemplateScheduleEnvtest(t *testing.T) {
	c := startMetricEnvTest(t)
	t.Run("intervals", func(st *testing.T) { checkMetricIntervals(st, c, "env-interval") })
	t.Run("failure limits", func(st *testing.T) { checkMetricFailureLimits(st, c, "env-failure") })
	t.Run("blue-green", func(st *testing.T) {
		f := newMetricFixture(st, c, "env-bg", []metricSpec{{name: "health", interval: 15 * time.Second, limit: 2}}, 1, metricBlueGreen)
		expectRequeue(st, f.analyze(0), 15*time.Second)
		f.phase(rolloutv1alpha1.PhaseAnalyzing)
		f.restart()
		expectRequeue(st, f.analyze(5*time.Second), 10*time.Second)
		f.calls("health", 1)
		f.analyze(10 * time.Second)
		f.phase(rolloutv1alpha1.PhaseRollingBack)
	})
	t.Run("validation", func(st *testing.T) {
		ctx := context.Background()
		for i, interval := range []time.Duration{0, -time.Second, time.Second} {
			mt := &rolloutv1alpha1.MetricTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("validate-interval-%d", i), Namespace: "default"},
				Spec: rolloutv1alpha1.MetricTemplateSpec{
					Provider: rolloutv1alpha1.MetricProviderHTTP,
					HTTP:     &rolloutv1alpha1.HTTPProviderSpec{URL: "http://example.com/healthz"},
					Interval: &metav1.Duration{Duration: interval},
				},
			}
			err := c.Create(ctx, mt)
			if interval <= 0 {
				if err == nil || !apierrors.IsInvalid(err) {
					st.Errorf("interval %s: error = %v, want invalid", interval, err)
				}
				continue
			}
			if err != nil {
				st.Fatalf("interval %s: %v", interval, err)
			}
			if mt.Spec.FailureLimit != 0 {
				st.Errorf("failureLimit default = %d, want unset", mt.Spec.FailureLimit)
			}
		}
		unset := &rolloutv1alpha1.MetricTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "validate-unset", Namespace: "default"},
			Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderHTTP,
				HTTP:     &rolloutv1alpha1.HTTPProviderSpec{URL: "http://example.com/healthz"},
			},
		}
		if err := c.Create(ctx, unset); err != nil {
			st.Fatal(err)
		}
		if unset.Spec.Interval != nil || unset.Spec.FailureLimit != 0 {
			st.Errorf("omitted settings were defaulted by CRD: %+v", unset.Spec)
		}
	})
}
