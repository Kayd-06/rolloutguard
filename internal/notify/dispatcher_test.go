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

package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/metrics"
)

type captured struct {
	header http.Header
	body   []byte
}

type recorder struct {
	mu       sync.Mutex
	requests []captured
	statuses []int
	delay    time.Duration
	calls    atomic.Int32
}

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	n := int(rec.calls.Add(1))
	rec.mu.Lock()
	rec.requests = append(rec.requests, captured{header: r.Header.Clone(), body: body})
	status := http.StatusOK
	if len(rec.statuses) > 0 {
		idx := n - 1
		if idx >= len(rec.statuses) {
			idx = len(rec.statuses) - 1
		}
		status = rec.statuses[idx]
	}
	delay := rec.delay
	rec.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	w.WriteHeader(status)
}

func (rec *recorder) snapshot() []captured {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]captured(nil), rec.requests...)
}

func secretReader(t *testing.T, objs ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func testRollout(webhooks ...rolloutv1alpha1.WebhookNotificationSpec) *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "payments", Namespace: "prod"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:     rolloutv1alpha1.TargetDeploymentRef{Name: "payments"},
			CanaryImage:   "payments:v2",
			Steps:         []rolloutv1alpha1.CanaryStep{{SetWeight: 50}, {SetWeight: 100}},
			Notifications: &rolloutv1alpha1.NotificationsSpec{Webhooks: webhooks},
		},
		Status: rolloutv1alpha1.CanaryRolloutStatus{
			Phase:            rolloutv1alpha1.PhaseAnalyzing,
			CurrentStepIndex: 1,
			CurrentWeight:    50,
			StableImage:      "payments:v1",
			CanaryImage:      "payments:v2",
		},
	}
}

func newTestDispatcher(reader client.Reader) *Dispatcher {
	return NewDispatcher(reader, Options{Backoff: time.Millisecond, Workers: 2})
}

func counter(event, result string) float64 {
	return testutil.ToFloat64(metrics.WebhookDeliveriesTotal.WithLabelValues(event, result))
}

func ptrInt32(v int32) *int32 { return &v }

func TestDispatcher_SignedDeliveryHeadersAndPayload(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "hook-secret", Namespace: "prod"},
		Data:       map[string][]byte{"signing-key": []byte("s3cr3t")},
	}
	d := newTestDispatcher(secretReader(t, secret))
	rollout := testRollout(rolloutv1alpha1.WebhookNotificationSpec{
		Name:      "signed",
		URL:       srv.URL,
		SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "hook-secret", Key: "signing-key"},
	})

	before := counter("StepPromoted", metrics.WebhookDeliverySuccess)
	d.Notify(context.Background(), rollout, rolloutv1alpha1.EventStepPromoted, "StepPromoted", "advanced")
	d.Wait()

	reqs := rec.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 delivery, got %d", len(reqs))
	}
	h := reqs[0].header
	if h.Get("Content-Type") != "application/json" || h.Get("User-Agent") != "rolloutguard" {
		t.Fatalf("unexpected content-type/user-agent: %v", h)
	}
	if h.Get(HeaderEvent) != "StepPromoted" {
		t.Fatalf("event header = %q", h.Get(HeaderEvent))
	}
	if h.Get(HeaderDelivery) == "" {
		t.Fatalf("missing delivery id header")
	}
	sig := h.Get(HeaderSignature)
	if !VerifySignature([]byte("s3cr3t"), reqs[0].body, sig) {
		t.Fatalf("signature %q did not verify over body %s", sig, reqs[0].body)
	}
	if VerifySignature([]byte("wrong"), reqs[0].body, sig) {
		t.Fatalf("signature verified with wrong key")
	}
	if len(sig) != len("sha256=")+64 || sig[:7] != "sha256=" || sig != Sign([]byte("s3cr3t"), reqs[0].body) {
		t.Fatalf("unexpected signature format %q", sig)
	}

	var p Payload
	if err := json.Unmarshal(reqs[0].body, &p); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if p.Event != rolloutv1alpha1.EventStepPromoted || p.Namespace != "prod" || p.Rollout != "payments" ||
		p.Phase != rolloutv1alpha1.PhaseAnalyzing || p.StepIndex != 1 || p.CurrentWeight != 50 ||
		p.StableImage != "payments:v1" || p.CanaryImage != "payments:v2" || p.Reason != "StepPromoted" || p.Message != "advanced" {
		t.Fatalf("unexpected payload: %+v", p)
	}
	if _, err := time.Parse(time.RFC3339Nano, p.Timestamp); err != nil {
		t.Fatalf("timestamp %q is not RFC3339: %v", p.Timestamp, err)
	}
	if got := counter("StepPromoted", metrics.WebhookDeliverySuccess); got != before+1 {
		t.Fatalf("success counter = %v, want %v", got, before+1)
	}
}

func TestDispatcher_UnsignedWhenNoSecretRef(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	d := newTestDispatcher(secretReader(t))
	d.Notify(context.Background(), testRollout(rolloutv1alpha1.WebhookNotificationSpec{Name: "plain", URL: srv.URL}),
		rolloutv1alpha1.EventRolloutStarted, "Initialized", "started")
	d.Wait()

	reqs := rec.snapshot()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 delivery, got %d", len(reqs))
	}
	if _, ok := reqs[0].header[http.CanonicalHeaderKey(HeaderSignature)]; ok {
		t.Fatalf("did not expect signature header on unsigned delivery")
	}
}

func TestDispatcher_MissingSecretDoesNotSendUnsigned(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	wrongKey := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "wrong-key", Namespace: "prod"},
		Data:       map[string][]byte{"other": []byte("x")},
	}
	otherNS := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "elsewhere", Namespace: "other"},
		Data:       map[string][]byte{"k": []byte("x")},
	}
	d := newTestDispatcher(secretReader(t, wrongKey, otherNS))
	before := counter("RolloutCompleted", metrics.WebhookDeliveryError)
	rollout := testRollout(
		rolloutv1alpha1.WebhookNotificationSpec{Name: "missing", URL: srv.URL, SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "nope", Key: "k"}},
		rolloutv1alpha1.WebhookNotificationSpec{Name: "wrongkey", URL: srv.URL, SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "wrong-key", Key: "k"}},
		rolloutv1alpha1.WebhookNotificationSpec{Name: "otherns", URL: srv.URL, SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "elsewhere", Key: "k"}},
	)
	d.Notify(context.Background(), rollout, rolloutv1alpha1.EventRolloutCompleted, "RolloutSucceeded", "done")
	d.Wait()

	if n := rec.calls.Load(); n != 0 {
		t.Fatalf("expected no deliveries when signing secret cannot be resolved, got %d", n)
	}
	if got := counter("RolloutCompleted", metrics.WebhookDeliveryError); got != before+3 {
		t.Fatalf("error counter = %v, want %v", got, before+3)
	}
}

func TestDispatcher_RetryOn500ThenSuccess(t *testing.T) {
	rec := &recorder{statuses: []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusOK}}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	d := newTestDispatcher(secretReader(t))
	before := counter("RolloutRolledBack", metrics.WebhookDeliverySuccess)
	d.Notify(context.Background(), testRollout(rolloutv1alpha1.WebhookNotificationSpec{Name: "flaky", URL: srv.URL}),
		rolloutv1alpha1.EventRolloutRolledBack, "AnalysisFailed", "rolled back")
	d.Wait()

	if n := rec.calls.Load(); n != 3 {
		t.Fatalf("expected 3 attempts (500, 502, 200), got %d", n)
	}
	reqs := rec.snapshot()
	if reqs[0].header.Get(HeaderDelivery) != reqs[2].header.Get(HeaderDelivery) {
		t.Fatalf("retries should reuse the same delivery id")
	}
	if got := counter("RolloutRolledBack", metrics.WebhookDeliverySuccess); got != before+1 {
		t.Fatalf("success counter = %v, want %v", got, before+1)
	}
}

func TestDispatcher_GivesUpAfterMaxAttempts(t *testing.T) {
	rec := &recorder{statuses: []int{http.StatusServiceUnavailable}}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	d := newTestDispatcher(secretReader(t))
	before := counter("RolloutAborted", metrics.WebhookDeliveryError)
	d.Notify(context.Background(), testRollout(rolloutv1alpha1.WebhookNotificationSpec{Name: "down", URL: srv.URL}),
		rolloutv1alpha1.EventRolloutAborted, "RolloutAborted", "aborted")
	d.Wait()

	if n := rec.calls.Load(); n != DefaultMaxAttempts {
		t.Fatalf("expected %d attempts, got %d", DefaultMaxAttempts, n)
	}
	if got := counter("RolloutAborted", metrics.WebhookDeliveryError); got != before+1 {
		t.Fatalf("error counter = %v, want %v", got, before+1)
	}
}

func TestDispatcher_NoRetryOn4xx(t *testing.T) {
	rec := &recorder{statuses: []int{http.StatusBadRequest}}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	d := newTestDispatcher(secretReader(t))
	d.Notify(context.Background(), testRollout(rolloutv1alpha1.WebhookNotificationSpec{Name: "reject", URL: srv.URL}),
		rolloutv1alpha1.EventStepPromoted, "StepPromoted", "advanced")
	d.Wait()

	if n := rec.calls.Load(); n != 1 {
		t.Fatalf("expected exactly 1 attempt on 4xx, got %d", n)
	}
}

func TestDispatcher_TimeoutIsBoundedAndRetried(t *testing.T) {
	rec := &recorder{delay: 3 * time.Second}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	d := newTestDispatcher(secretReader(t))
	before := counter("ManualGateWaiting", metrics.WebhookDeliveryError)
	start := time.Now()
	d.Notify(context.Background(), testRollout(rolloutv1alpha1.WebhookNotificationSpec{Name: "slow", URL: srv.URL, TimeoutSeconds: ptrInt32(1)}),
		rolloutv1alpha1.EventManualGateWaiting, "WaitingForApproval", "waiting")
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Notify blocked for %s; expected non-blocking enqueue", elapsed)
	}
	d.Wait()

	if n := rec.calls.Load(); n != int32(DefaultMaxAttempts) {
		t.Fatalf("expected %d timed-out attempts, got %d", DefaultMaxAttempts, n)
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("timeout handling took too long: %s", elapsed)
	}
	if got := counter("ManualGateWaiting", metrics.WebhookDeliveryError); got != before+1 {
		t.Fatalf("error counter = %v, want %v", got, before+1)
	}
}

func TestDispatcher_EventFiltering(t *testing.T) {
	all := &recorder{}
	allSrv := httptest.NewServer(all)
	defer allSrv.Close()
	onlyDone := &recorder{}
	doneSrv := httptest.NewServer(onlyDone)
	defer doneSrv.Close()

	d := newTestDispatcher(secretReader(t))
	rollout := testRollout(
		rolloutv1alpha1.WebhookNotificationSpec{Name: "all", URL: allSrv.URL},
		rolloutv1alpha1.WebhookNotificationSpec{Name: "done", URL: doneSrv.URL, Events: []rolloutv1alpha1.NotificationEvent{
			rolloutv1alpha1.EventRolloutCompleted, rolloutv1alpha1.EventRolloutRolledBack,
		}},
	)
	d.Notify(context.Background(), rollout, rolloutv1alpha1.EventStepPromoted, "StepPromoted", "advanced")
	d.Notify(context.Background(), rollout, rolloutv1alpha1.EventRolloutCompleted, "RolloutSucceeded", "done")
	d.Wait()

	if n := len(all.snapshot()); n != 2 {
		t.Fatalf("webhook with empty events should receive all 2 events, got %d", n)
	}
	reqs := onlyDone.snapshot()
	if len(reqs) != 1 || reqs[0].header.Get(HeaderEvent) != "RolloutCompleted" {
		t.Fatalf("filtered webhook should receive only RolloutCompleted, got %+v", reqs)
	}

	if !Subscribes(rolloutv1alpha1.WebhookNotificationSpec{}, rolloutv1alpha1.EventRolloutAborted) {
		t.Fatalf("empty events must subscribe to all")
	}
}

func TestDispatcher_WorkerPoolDeliversAndNotifyDoesNotBlockOnSlowEndpoint(t *testing.T) {
	slow := &recorder{delay: 1500 * time.Millisecond}
	slowSrv := httptest.NewServer(slow)
	defer slowSrv.Close()
	fast := &recorder{}
	fastSrv := httptest.NewServer(fast)
	defer fastSrv.Close()

	d := NewDispatcher(secretReader(t), Options{Backoff: time.Millisecond, Workers: 2})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Start(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		d.mu.RLock()
		started := d.started
		d.mu.RUnlock()
		if started || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	rollout := testRollout(
		rolloutv1alpha1.WebhookNotificationSpec{Name: "slow", URL: slowSrv.URL, TimeoutSeconds: ptrInt32(5)},
		rolloutv1alpha1.WebhookNotificationSpec{Name: "fast", URL: fastSrv.URL},
	)
	start := time.Now()
	d.Notify(context.Background(), rollout, rolloutv1alpha1.EventRolloutStarted, "Initialized", "started")
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Notify blocked for %s behind slow endpoint", elapsed)
	}

	deadline = time.Now().Add(3 * time.Second)
	for len(fast.snapshot()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(fast.snapshot()) != 1 {
		t.Fatalf("fast webhook was not delivered while slow webhook was pending")
	}

	deadline = time.Now().Add(5 * time.Second)
	for len(slow.snapshot()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(slow.snapshot()) != 1 {
		t.Fatalf("slow webhook delivery did not complete")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dispatcher stopped with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dispatcher did not stop")
	}
}
