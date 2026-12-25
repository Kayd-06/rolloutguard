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
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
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

	"os"
	"path/filepath"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
	"github.com/Kayd-06/rolloutguard/internal/notify"
	"github.com/Kayd-06/rolloutguard/internal/telemetry"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

var traceparentRE = regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-0[01]$`)

type traceWebhookSink struct {
	mu          sync.Mutex
	traceparent []string
	events      []string
}

func (s *traceWebhookSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.traceparent = append(s.traceparent, r.Header.Get("traceparent"))
	s.events = append(s.events, r.Header.Get(notify.HeaderEvent))
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (s *traceWebhookSink) snapshot() ([]string, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.traceparent...), append([]string(nil), s.events...)
}

func attrString(s tracetest.SpanStub, key string) (string, bool) {
	for _, kv := range s.Attributes {
		if string(kv.Key) == key {
			return kv.Value.String(), true
		}
	}
	return "", false
}

func TestTracingEnvtestSpanHierarchy(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(telemetry.NewPropagator())
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
		_ = tp.Shutdown(context.Background())
	})

	sink := &traceWebhookSink{}
	hookSrv := httptest.NewServer(sink)
	defer hookSrv.Close()

	promSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1735123200,"0.001"]}]}}`))
	}))
	defer promSrv.Close()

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
	dispatcher := notify.NewDispatcher(mgr.GetAPIReader(), notify.Options{Backoff: 10 * time.Millisecond})
	if err := mgr.Add(dispatcher); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("add dispatcher: %v", err)
	}
	reconciler := &CanaryRolloutReconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		Recorder:                mgr.GetEventRecorder("rolloutguard-tracing-test"),
		Router:                  traffic.NewHybridRouter(mgr.GetClient(), NewReplicaTrafficRouter(mgr.GetClient())),
		Analyzer:                analysis.NewTemplateAnalyzer(mgr.GetClient()),
		AnalysisInterval:        50 * time.Millisecond,
		Notifier:                dispatcher,
		MaxConcurrentReconciles: 2,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup controller: %v", err)
	}
	mgrCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(mgrCtx) }()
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
	syncCtx, syncCancel := context.WithTimeout(mgrCtx, 10*time.Second)
	defer syncCancel()
	if !mgr.GetCache().WaitForCacheSync(syncCtx) {
		t.Fatal("cache sync failed")
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("direct client: %v", err)
	}

	ctx := context.Background()
	createSampleDeployment(t, c, "trace-app", "app:v1", 2)
	createHTTPRoute(t, c, "trace-route", "trace-app", "trace-rollout-canary")

	maxErr := "0.01"
	tmpl := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "trace-prom-slo", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address: promSrv.URL,
				Query:   `err_rate{namespace="{{.Namespace}}"}`,
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{MaxValue: &maxErr},
		},
	}
	if err := c.Create(ctx, tmpl); err != nil {
		t.Fatalf("create MetricTemplate: %v", err)
	}

	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "trace-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "trace-app"},
			CanaryImage: "app:v2",
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: "trace-route"},
			},
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 20, Pause: &metav1.Duration{Duration: 100 * time.Millisecond}},
				{SetWeight: 100},
			},
			Analysis: &rolloutv1alpha1.AnalysisSpec{
				Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "trace-prom-slo"}},
			},
			Notifications: &rolloutv1alpha1.NotificationsSpec{
				Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "trace-hook", URL: hookSrv.URL}},
			},
		},
	}
	if err := c.Create(ctx, rollout); err != nil {
		t.Fatalf("create CanaryRollout: %v", err)
	}

	waitFor(t, 20*time.Second, "trace-rollout Succeeded", func() (bool, error) {
		var cur rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, types.NamespacedName{Name: "trace-rollout", Namespace: "default"}, &cur); err != nil {
			return false, err
		}
		return cur.Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
	})
	waitFor(t, 10*time.Second, "webhook delivery with traceparent", func() (bool, error) {
		tps, _ := sink.snapshot()
		return len(tps) > 0, nil
	})
	// Give the synchronous exporter a moment to record the final dispatch spans.
	waitFor(t, 10*time.Second, "webhook dispatch spans recorded", func() (bool, error) {
		for _, s := range exporter.GetSpans() {
			if s.Name == "notify.WebhookAttempt" {
				return true, nil
			}
		}
		return false, nil
	})

	// Parent spans end after their children, so wait until every child span's parent has been recorded.
	var spans []tracetest.SpanStub
	waitFor(t, 10*time.Second, "all parent spans recorded", func() (bool, error) {
		spans = exporter.GetSpans()
		ids := map[trace.SpanID]bool{}
		for _, s := range spans {
			ids[s.SpanContext.SpanID()] = true
		}
		for _, s := range spans {
			if s.Parent.IsValid() && !s.Parent.IsRemote() && !ids[s.Parent.SpanID()] {
				return false, nil
			}
		}
		return true, nil
	})
	byID := map[trace.SpanID]tracetest.SpanStub{}
	for _, s := range spans {
		byID[s.SpanContext.SpanID()] = s
	}
	belongsToRollout := func(s tracetest.SpanStub) bool {
		name, ok := attrString(s, "rollout.name")
		return ok && name == "trace-rollout"
	}
	// ancestorReconcile walks parents until it finds a CanaryRollout.Reconcile span.
	ancestorReconcile := func(s tracetest.SpanStub) (tracetest.SpanStub, bool) {
		cur := s
		for i := 0; i < 10; i++ {
			if !cur.Parent.IsValid() {
				return tracetest.SpanStub{}, false
			}
			p, ok := byID[cur.Parent.SpanID()]
			if !ok {
				return tracetest.SpanStub{}, false
			}
			if p.Name == "CanaryRollout.Reconcile" {
				return p, true
			}
			cur = p
		}
		return tracetest.SpanStub{}, false
	}

	counts := map[string]int{}
	reconcileTraces := map[trace.TraceID]bool{}
	for _, s := range spans {
		if s.Name == "CanaryRollout.Reconcile" && belongsToRollout(s) {
			counts[s.Name]++
			reconcileTraces[s.SpanContext.TraceID()] = true
			for _, key := range []string{"rollout.namespace", "rollout.phase", "rollout.step_index", "rollout.weight"} {
				if _, ok := attrString(s, key); !ok {
					t.Errorf("reconcile span missing attribute %s", key)
				}
			}
			if ns, _ := attrString(s, "rollout.namespace"); ns != "default" {
				t.Errorf("reconcile span rollout.namespace = %q, want default", ns)
			}
		}
	}
	if counts["CanaryRollout.Reconcile"] == 0 {
		t.Fatal("no CanaryRollout.Reconcile spans recorded")
	}

	sawWeight := false
	for _, s := range spans {
		switch s.Name {
		case "traffic.SetWeight", "traffic.Reset", "traffic.HTTPRouteUpdate", "analysis.Evaluate", "analysis.EvaluateTemplate", "notify.WebhookDispatch":
		default:
			continue
		}
		parent, ok := ancestorReconcile(s)
		if !ok {
			t.Errorf("span %s has no CanaryRollout.Reconcile ancestor", s.Name)
			continue
		}
		if s.SpanContext.TraceID() != parent.SpanContext.TraceID() {
			t.Errorf("span %s is in a different trace than its reconcile ancestor", s.Name)
		}
		counts[s.Name]++
		switch s.Name {
		case "traffic.SetWeight":
			if s.Parent.SpanID() != parent.SpanContext.SpanID() {
				t.Errorf("traffic.SetWeight is not a direct child of CanaryRollout.Reconcile")
			}
			if w, ok := attrString(s, "traffic.canary_weight"); ok && w == "20" {
				sawWeight = true
			}
			if b, _ := attrString(s, "traffic.backend"); b != "gateway-api" {
				t.Errorf("traffic.SetWeight backend = %q, want gateway-api", b)
			}
		case "traffic.HTTPRouteUpdate":
			if p, ok := byID[s.Parent.SpanID()]; !ok || (p.Name != "traffic.SetWeight" && p.Name != "traffic.Reset") {
				t.Errorf("traffic.HTTPRouteUpdate parent is not a traffic routing span")
			}
		case "analysis.Evaluate":
			if res, _ := attrString(s, "analysis.result"); res != "passed" {
				t.Errorf("analysis.Evaluate analysis.result = %q, want passed", res)
			}
		case "analysis.EvaluateTemplate":
			if n, _ := attrString(s, "analysis.template"); n != "trace-prom-slo" {
				t.Errorf("analysis.EvaluateTemplate analysis.template = %q", n)
			}
			if p, _ := attrString(s, "analysis.provider"); p != "prometheus" {
				t.Errorf("analysis.EvaluateTemplate analysis.provider = %q, want prometheus", p)
			}
			if res, _ := attrString(s, "analysis.result"); res != "passed" {
				t.Errorf("analysis.EvaluateTemplate analysis.result = %q, want passed", res)
			}
		case "notify.WebhookDispatch":
			if n, _ := attrString(s, "webhook.name"); n != "trace-hook" {
				t.Errorf("notify.WebhookDispatch webhook.name = %q", n)
			}
			if _, ok := attrString(s, "webhook.event"); !ok {
				t.Errorf("notify.WebhookDispatch missing webhook.event")
			}
		}
	}
	for _, name := range []string{"traffic.SetWeight", "traffic.Reset", "traffic.HTTPRouteUpdate", "analysis.Evaluate", "analysis.EvaluateTemplate", "notify.WebhookDispatch"} {
		if counts[name] == 0 {
			t.Errorf("no %s spans recorded under a reconcile span", name)
		}
	}
	if !sawWeight {
		t.Error("no traffic.SetWeight span carried traffic.canary_weight=20")
	}

	attemptSpans := map[string]tracetest.SpanStub{}
	for _, s := range spans {
		if s.Name != "notify.WebhookAttempt" {
			continue
		}
		if p, ok := byID[s.Parent.SpanID()]; !ok || p.Name != "notify.WebhookDispatch" {
			t.Errorf("notify.WebhookAttempt parent is not notify.WebhookDispatch")
		}
		if _, ok := ancestorReconcile(s); !ok {
			t.Errorf("notify.WebhookAttempt has no CanaryRollout.Reconcile ancestor (async trace context lost)")
		}
		if a, _ := attrString(s, "webhook.attempt"); a != "1" {
			t.Errorf("notify.WebhookAttempt webhook.attempt = %q, want 1", a)
		}
		if sc, _ := attrString(s, "http.status_code"); sc != "200" {
			t.Errorf("notify.WebhookAttempt http.status_code = %q, want 200", sc)
		}
		attemptSpans[s.SpanContext.SpanID().String()] = s
	}
	if len(attemptSpans) == 0 {
		t.Fatal("no notify.WebhookAttempt spans recorded")
	}

	tps, events := sink.snapshot()
	for i, tpHeader := range tps {
		m := traceparentRE.FindStringSubmatch(tpHeader)
		if m == nil {
			t.Errorf("webhook delivery %d (%s) traceparent = %q, want valid W3C traceparent", i, events[i], tpHeader)
			continue
		}
		s, ok := attemptSpans[m[2]]
		if !ok {
			t.Errorf("webhook delivery %d traceparent span id %s does not match any notify.WebhookAttempt span", i, m[2])
			continue
		}
		if s.SpanContext.TraceID().String() != m[1] {
			t.Errorf("webhook delivery %d traceparent trace id %s != attempt span trace id %s", i, m[1], s.SpanContext.TraceID())
		}
		if !reconcileTraces[s.SpanContext.TraceID()] {
			t.Errorf("webhook delivery %d traceparent trace id is not a reconcile trace", i)
		}
	}
	t.Logf("recorded %d spans; webhook deliveries=%d events=%v", len(spans), len(tps), events)
}
