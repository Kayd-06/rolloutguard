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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/notify"
	"os"
	"path/filepath"
)

type receivedDelivery struct {
	event     string
	signature string
	delivery  string
	body      []byte
	payload   notify.Payload
}

type webhookSink struct {
	mu         sync.Mutex
	deliveries []receivedDelivery
}

func (s *webhookSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var p notify.Payload
	_ = json.Unmarshal(body, &p)
	s.mu.Lock()
	s.deliveries = append(s.deliveries, receivedDelivery{
		event:     r.Header.Get(notify.HeaderEvent),
		signature: r.Header.Get(notify.HeaderSignature),
		delivery:  r.Header.Get(notify.HeaderDelivery),
		body:      body,
		payload:   p,
	})
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (s *webhookSink) snapshot() []receivedDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]receivedDelivery(nil), s.deliveries...)
}

func (s *webhookSink) eventsFor(rollout string) []string {
	var out []string
	for _, d := range s.snapshot() {
		if d.payload.Rollout == rollout {
			out = append(out, d.event)
		}
	}
	return out
}

type notifyHarness struct {
	client   client.Client
	analyzer *stubAnalyzer
}

func startNotifyEnvTest(t *testing.T) *notifyHarness {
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
	analyzer := newStubAnalyzer()
	reconciler := &CanaryRolloutReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		Recorder:         mgr.GetEventRecorder("rolloutguard-notify-test"),
		Router:           NewReplicaTrafficRouter(mgr.GetClient()),
		Analyzer:         analyzer,
		AnalysisInterval: 50 * time.Millisecond,
		Notifier:         dispatcher,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		_ = testEnv.Stop()
		t.Fatalf("setup controller: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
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
		t.Fatalf("direct client: %v", err)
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
	return &notifyHarness{client: k8sClient, analyzer: analyzer}
}

func getRollout(t *testing.T, c client.Client, name string) rolloutv1alpha1.CanaryRollout {
	t.Helper()
	var r rolloutv1alpha1.CanaryRollout
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &r); err != nil {
		t.Fatalf("get rollout %s: %v", name, err)
	}
	return r
}

func updateRolloutSpec(t *testing.T, c client.Client, name string, mutate func(*rolloutv1alpha1.CanaryRollout)) {
	t.Helper()
	for i := 0; i < 10; i++ {
		r := getRollout(t, c, name)
		mutate(&r)
		if err := c.Update(context.Background(), &r); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("failed to update rollout %s spec", name)
}

func countEvents(events []string, want string) int {
	n := 0
	for _, e := range events {
		if e == want {
			n++
		}
	}
	return n
}

func TestNotificationsAndHistoryEnvtest_SignedLifecycleDelivery(t *testing.T) {
	h := startNotifyEnvTest(t)
	c := h.client
	ctx := context.Background()

	sink := &webhookSink{}
	srv := httptest.NewServer(sink)
	defer srv.Close()
	unsigned := &webhookSink{}
	unsignedSrv := httptest.NewServer(unsigned)
	defer unsignedSrv.Close()

	const signingKey = "envtest-signing-key"
	if err := c.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "notify-secret", Namespace: "default"},
		Data:       map[string][]byte{"key": []byte(signingKey)},
	}); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	createSampleDeployment(t, c, "notify-app", "nginx:1.25", 2)

	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "notify-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "notify-app"},
			CanaryImage: "nginx:1.26",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 50, ManualGate: true},
				{SetWeight: 100},
			},
			Notifications: &rolloutv1alpha1.NotificationsSpec{Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{
				{Name: "signed", URL: srv.URL, SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "notify-secret", Key: "key"}},
				{Name: "terminal-only", URL: unsignedSrv.URL, Events: []rolloutv1alpha1.NotificationEvent{rolloutv1alpha1.EventRolloutCompleted}},
			}},
		},
	}
	if err := c.Create(ctx, rollout); err != nil {
		t.Fatalf("create rollout: %v", err)
	}

	waitFor(t, 20*time.Second, "manual gate waiting", func() (bool, error) {
		r := getRollout(t, c, "notify-rollout")
		return r.Status.WaitingForApproval, nil
	})
	waitFor(t, 10*time.Second, "ManualGateWaiting delivery", func() (bool, error) {
		return countEvents(sink.eventsFor("notify-rollout"), "ManualGateWaiting") == 1, nil
	})

	// Steady state while waiting at the gate must not emit duplicate notifications.
	time.Sleep(500 * time.Millisecond)
	if n := countEvents(sink.eventsFor("notify-rollout"), "ManualGateWaiting"); n != 1 {
		t.Fatalf("expected exactly 1 ManualGateWaiting delivery while held, got %d (%v)", n, sink.eventsFor("notify-rollout"))
	}

	// Approve the gate.
	updateRolloutSpec(t, c, "notify-rollout", func(r *rolloutv1alpha1.CanaryRollout) {
		if r.Annotations == nil {
			r.Annotations = map[string]string{}
		}
		r.Annotations[PromoteAnnotation] = PromoteModeStep
	})

	waitFor(t, 20*time.Second, "rollout succeeded", func() (bool, error) {
		return getRollout(t, c, "notify-rollout").Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
	})
	waitFor(t, 10*time.Second, "RolloutCompleted delivery", func() (bool, error) {
		return countEvents(sink.eventsFor("notify-rollout"), "RolloutCompleted") == 1, nil
	})
	time.Sleep(500 * time.Millisecond)

	events := sink.eventsFor("notify-rollout")
	// Deliveries run on a concurrent worker pool, so compare counts rather than arrival order.
	wantCounts := map[string]int{"RolloutStarted": 1, "ManualGateWaiting": 1, "StepPromoted": 2, "RolloutCompleted": 1}
	if len(events) != 5 {
		t.Fatalf("unexpected events %v, want %v", events, wantCounts)
	}
	for ev, n := range wantCounts {
		if got := countEvents(events, ev); got != n {
			t.Fatalf("event %s delivered %d times, want %d (all: %v)", ev, got, n, events)
		}
	}

	ids := map[string]bool{}
	for _, d := range sink.snapshot() {
		if !notify.VerifySignature([]byte(signingKey), d.body, d.signature) {
			t.Fatalf("delivery %s has invalid signature %q", d.event, d.signature)
		}
		if d.event != string(d.payload.Event) {
			t.Fatalf("event header %q != payload event %q", d.event, d.payload.Event)
		}
		if d.payload.Namespace != "default" || d.payload.StableImage == "" || d.payload.CanaryImage != "nginx:1.26" {
			t.Fatalf("unexpected payload: %+v", d.payload)
		}
		if d.delivery == "" || ids[d.delivery] {
			t.Fatalf("delivery id missing or duplicated: %q", d.delivery)
		}
		ids[d.delivery] = true
	}
	var last receivedDelivery
	for _, d := range sink.snapshot() {
		if d.event == "RolloutCompleted" {
			last = d
		}
	}
	if last.payload.Phase != rolloutv1alpha1.PhaseSucceeded || last.payload.Reason != "RolloutSucceeded" {
		t.Fatalf("unexpected completion payload: %+v", last.payload)
	}

	// Event filtering: terminal-only unsigned webhook receives only RolloutCompleted, unsigned.
	ud := unsigned.snapshot()
	if len(ud) != 1 || ud[0].event != "RolloutCompleted" || ud[0].signature != "" {
		t.Fatalf("unexpected filtered deliveries: %+v", ud)
	}

	// History recorded once.
	r := getRollout(t, c, "notify-rollout")
	if len(r.Status.History) != 1 {
		t.Fatalf("expected 1 history entry, got %+v", r.Status.History)
	}
	h0 := r.Status.History[0]
	if h0.Revision != 1 || h0.Outcome != rolloutv1alpha1.OutcomeCompleted || h0.Image != "nginx:1.26" ||
		h0.PreviousImage != "nginx:1.25" || h0.StartedAt == nil || h0.FinishedAt.IsZero() || h0.Reason != "RolloutSucceeded" {
		t.Fatalf("unexpected history entry: %+v", h0)
	}
	if h0.FinishedAt.Before(h0.StartedAt) {
		t.Fatalf("finishedAt %v before startedAt %v", h0.FinishedAt, h0.StartedAt)
	}
}

func TestNotificationsAndHistoryEnvtest_RollbackAbortDedupAndTrimming(t *testing.T) {
	h := startNotifyEnvTest(t)
	c := h.client
	ctx := context.Background()

	sink := &webhookSink{}
	srv := httptest.NewServer(sink)
	defer srv.Close()

	createSampleDeployment(t, c, "hist-app", "nginx:1.20", 2)
	limit := int32(2)
	rollout := &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "hist-rollout", Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:            rolloutv1alpha1.TargetDeploymentRef{Name: "hist-app"},
			CanaryImage:          "nginx:1.21",
			RevisionHistoryLimit: &limit,
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 50, Pause: &metav1.Duration{Duration: 50 * time.Millisecond}},
				{SetWeight: 100},
			},
			Notifications: &rolloutv1alpha1.NotificationsSpec{Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{
				{Name: "sink", URL: srv.URL},
			}},
		},
	}
	if err := c.Create(ctx, rollout); err != nil {
		t.Fatalf("create rollout: %v", err)
	}

	waitPhase := func(desc string, phase rolloutv1alpha1.RolloutPhase, image string) {
		waitFor(t, 20*time.Second, desc, func() (bool, error) {
			r := getRollout(t, c, "hist-rollout")
			return r.Status.Phase == phase && r.Status.CanaryImage == image, nil
		})
	}
	nextImage := func(img string) {
		updateRolloutSpec(t, c, "hist-rollout", func(r *rolloutv1alpha1.CanaryRollout) {
			r.Spec.CanaryImage = img
			r.Spec.Abort = false
		})
	}

	// Cycle 1: completes.
	waitPhase("cycle 1 completed", rolloutv1alpha1.PhaseSucceeded, "nginx:1.21")

	// Cycle 2: SLO failure rolls back.
	h.analyzer.Set("hist-rollout", AnalysisResult{Passed: false, Message: "error rate too high"})
	nextImage("nginx:1.22")
	waitPhase("cycle 2 rolled back", rolloutv1alpha1.PhaseDegraded, "nginx:1.22")

	// Cycle 3: manual abort while held at a gate.
	h.analyzer.Set("hist-rollout", AnalysisResult{Passed: true, Message: "ok"})
	updateRolloutSpec(t, c, "hist-rollout", func(r *rolloutv1alpha1.CanaryRollout) {
		r.Spec.CanaryImage = "nginx:1.23"
		r.Spec.Abort = false
		r.Spec.Steps = []rolloutv1alpha1.CanaryStep{{SetWeight: 50, ManualGate: true}, {SetWeight: 100}}
	})
	waitFor(t, 20*time.Second, "cycle 3 waiting at gate", func() (bool, error) {
		r := getRollout(t, c, "hist-rollout")
		return r.Status.WaitingForApproval && r.Status.CanaryImage == "nginx:1.23", nil
	})
	updateRolloutSpec(t, c, "hist-rollout", func(r *rolloutv1alpha1.CanaryRollout) { r.Spec.Abort = true })
	waitPhase("cycle 3 aborted", rolloutv1alpha1.PhaseDegraded, "nginx:1.23")

	// Touch the object repeatedly to force extra reconciles; history must not grow.
	for i := 0; i < 3; i++ {
		updateRolloutSpec(t, c, "hist-rollout", func(r *rolloutv1alpha1.CanaryRollout) {
			if r.Annotations == nil {
				r.Annotations = map[string]string{}
			}
			r.Annotations["test.rolloutguard/touch"] = time.Now().String()
		})
		time.Sleep(200 * time.Millisecond)
	}

	r := getRollout(t, c, "hist-rollout")
	if len(r.Status.History) != 2 {
		t.Fatalf("expected history trimmed to revisionHistoryLimit=2, got %+v", r.Status.History)
	}
	h1, h2 := r.Status.History[0], r.Status.History[1]
	if h1.Revision != 2 || h1.Outcome != rolloutv1alpha1.OutcomeRolledBack || h1.Image != "nginx:1.22" || h1.PreviousImage != "nginx:1.21" || h1.Reason != "AnalysisFailed" {
		t.Fatalf("unexpected history[0]: %+v", h1)
	}
	if h2.Revision != 3 || h2.Outcome != rolloutv1alpha1.OutcomeAborted || h2.Image != "nginx:1.23" || h2.PreviousImage != "nginx:1.21" || h2.Reason != "RolloutAborted" {
		t.Fatalf("unexpected history[1]: %+v", h2)
	}
	for _, e := range r.Status.History {
		if e.StartedAt == nil {
			t.Fatalf("history entry missing startedAt: %+v", e)
		}
	}

	waitFor(t, 10*time.Second, "terminal notifications delivered", func() (bool, error) {
		ev := sink.eventsFor("hist-rollout")
		return countEvents(ev, "RolloutCompleted") == 1 && countEvents(ev, "RolloutRolledBack") == 1 && countEvents(ev, "RolloutAborted") == 1, nil
	})
	time.Sleep(500 * time.Millisecond)
	ev := sink.eventsFor("hist-rollout")
	if countEvents(ev, "RolloutStarted") != 3 || countEvents(ev, "RolloutCompleted") != 1 ||
		countEvents(ev, "RolloutRolledBack") != 1 || countEvents(ev, "RolloutAborted") != 1 ||
		countEvents(ev, "ManualGateWaiting") != 1 {
		t.Fatalf("unexpected notification counts: %v", ev)
	}
	for _, d := range sink.snapshot() {
		if d.signature != "" {
			t.Fatalf("unsigned webhook received signature header")
		}
	}
}
