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

// Package notify delivers HMAC-signed HTTP webhook notifications for CanaryRollout lifecycle events.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/metrics"
)

const (
	// HeaderEvent carries the lifecycle event name of a delivery.
	HeaderEvent = "X-RolloutGuard-Event"
	// HeaderDelivery carries a unique identifier for each delivery.
	HeaderDelivery = "X-RolloutGuard-Delivery"
	// HeaderSignature carries the HMAC-SHA256 signature of the raw JSON body ("sha256=<hex>").
	HeaderSignature = "X-RolloutGuard-Signature-256"
	// UserAgent is sent as the User-Agent header on every delivery.
	UserAgent = "rolloutguard"

	// DefaultTimeoutSeconds is used when a webhook does not configure timeoutSeconds.
	DefaultTimeoutSeconds int32 = 5
	// MaxTimeoutSeconds is the upper bound for a webhook's per-attempt timeout.
	MaxTimeoutSeconds int32 = 30
	// DefaultMaxAttempts is the maximum number of delivery attempts (including the first).
	DefaultMaxAttempts = 3

	defaultWorkers   = 4
	defaultQueueSize = 1024
	defaultBackoff   = 200 * time.Millisecond
)

// Payload is the structured JSON body POSTed to notification webhooks.
type Payload struct {
	Event         rolloutv1alpha1.NotificationEvent `json:"event"`
	Timestamp     string                            `json:"timestamp"`
	Namespace     string                            `json:"namespace"`
	Rollout       string                            `json:"rollout"`
	Phase         rolloutv1alpha1.RolloutPhase      `json:"phase"`
	StepIndex     int32                             `json:"stepIndex"`
	CurrentWeight int32                             `json:"currentWeight"`
	StableImage   string                            `json:"stableImage"`
	CanaryImage   string                            `json:"canaryImage"`
	Reason        string                            `json:"reason"`
	Message       string                            `json:"message"`
}

// Notifier delivers rollout lifecycle events to configured notification endpoints.
// Implementations must be non-blocking: Notify returns promptly and never stalls reconciliation.
type Notifier interface {
	Notify(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, event rolloutv1alpha1.NotificationEvent, reason, message string)
}

// Options configures a Dispatcher. Zero values select safe defaults.
type Options struct {
	// HTTPClient overrides the HTTP client used for deliveries.
	HTTPClient *http.Client
	// Workers is the maximum number of concurrent deliveries (default 4).
	Workers int
	// QueueSize bounds the number of pending deliveries (default 1024).
	QueueSize int
	// MaxAttempts bounds delivery attempts on 5xx and transport errors (default 3).
	MaxAttempts int
	// Backoff is the base delay between retries, scaled linearly per attempt (default 200ms).
	Backoff time.Duration
	// Now overrides the clock used for payload timestamps.
	Now func() time.Time
}

type delivery struct {
	webhook   rolloutv1alpha1.WebhookNotificationSpec
	namespace string
	event     rolloutv1alpha1.NotificationEvent
	body      []byte
	// parent carries the SpanContext of the reconcile that enqueued the delivery, so the
	// asynchronous dispatch span is linked as a child of the originating reconcile span.
	parent trace.SpanContext
}

// tracer emits webhook dispatch spans. It is a no-op unless the manager configures OpenTelemetry.
var tracer = otel.Tracer("github.com/Kayd-06/rolloutguard/internal/notify")

// Dispatcher is an asynchronous, bounded HTTP webhook Notifier.
// It implements manager.Runnable so its workers run for the lifetime of the controller manager.
type Dispatcher struct {
	reader      client.Reader
	httpClient  *http.Client
	workers     int
	maxAttempts int
	backoff     time.Duration
	now         func() time.Time
	queue       chan delivery

	mu      sync.RWMutex
	started bool
	stopped bool
	wg      sync.WaitGroup
}

var _ Notifier = (*Dispatcher)(nil)

// NewDispatcher constructs a Dispatcher that reads signing Secrets through reader.
// Pass the manager's API reader so Secret reads bypass the cache and only require "get" RBAC.
func NewDispatcher(reader client.Reader, opts Options) *Dispatcher {
	d := &Dispatcher{
		reader:      reader,
		httpClient:  opts.HTTPClient,
		workers:     opts.Workers,
		maxAttempts: opts.MaxAttempts,
		backoff:     opts.Backoff,
		now:         opts.Now,
	}
	if d.httpClient == nil {
		d.httpClient = &http.Client{
			// Never follow redirects: a redirected POST could leak signed payloads to another host.
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if d.workers <= 0 {
		d.workers = defaultWorkers
	}
	if d.maxAttempts <= 0 {
		d.maxAttempts = DefaultMaxAttempts
	}
	if d.backoff <= 0 {
		d.backoff = defaultBackoff
	}
	if d.now == nil {
		d.now = time.Now
	}
	queueSize := opts.QueueSize
	if queueSize <= 0 {
		queueSize = defaultQueueSize
	}
	d.queue = make(chan delivery, queueSize)
	return d
}

// Subscribes reports whether a webhook should receive the given event.
func Subscribes(wh rolloutv1alpha1.WebhookNotificationSpec, event rolloutv1alpha1.NotificationEvent) bool {
	if len(wh.Events) == 0 {
		return true
	}
	for _, e := range wh.Events {
		if e == event {
			return true
		}
	}
	return false
}

// Notify enqueues one delivery per subscribed webhook and returns immediately.
// If the bounded queue is full, the delivery is dropped and counted as an error.
func (d *Dispatcher) Notify(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, event rolloutv1alpha1.NotificationEvent, reason, message string) {
	if d == nil || rollout == nil || rollout.Spec.Notifications == nil || len(rollout.Spec.Notifications.Webhooks) == 0 {
		return
	}
	log := logf.FromContext(ctx)

	payload := Payload{
		Event:         event,
		Timestamp:     d.now().UTC().Format(time.RFC3339Nano),
		Namespace:     rollout.Namespace,
		Rollout:       rollout.Name,
		Phase:         rollout.Status.Phase,
		StepIndex:     rollout.Status.CurrentStepIndex,
		CurrentWeight: rollout.Status.CurrentWeight,
		StableImage:   rollout.Status.StableImage,
		CanaryImage:   rollout.Status.CanaryImage,
		Reason:        reason,
		Message:       message,
	}
	if payload.CanaryImage == "" {
		payload.CanaryImage = rollout.Spec.CanaryImage
	}
	body, err := json.Marshal(payload)
	if err != nil {
		log.Error(err, "failed to marshal webhook notification payload", "event", event)
		return
	}

	for _, wh := range rollout.Spec.Notifications.Webhooks {
		if !Subscribes(wh, event) {
			continue
		}
		job := delivery{
			webhook:   *wh.DeepCopy(),
			namespace: rollout.Namespace,
			event:     event,
			body:      body,
			parent:    trace.SpanContextFromContext(ctx),
		}

		d.mu.RLock()
		switch {
		case d.stopped:
			d.mu.RUnlock()
			metrics.RecordWebhookDelivery(string(event), metrics.WebhookDeliveryError)
		case !d.started:
			// Not managed by a manager (or not started yet): deliver in a detached goroutine.
			d.wg.Add(1)
			d.mu.RUnlock()
			go func() {
				defer d.wg.Done()
				d.deliver(context.Background(), job)
			}()
		default:
			select {
			case d.queue <- job:
			default:
				metrics.RecordWebhookDelivery(string(event), metrics.WebhookDeliveryError)
				log.Info("webhook notification queue full; dropping delivery", "webhook", wh.Name, "event", event)
			}
			d.mu.RUnlock()
		}
	}
}

// Start runs the bounded worker pool until ctx is cancelled, then drains in-flight deliveries.
func (d *Dispatcher) Start(ctx context.Context) error {
	d.mu.Lock()
	d.started = true
	d.mu.Unlock()

	var workers sync.WaitGroup
	for i := 0; i < d.workers; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-d.queue:
					d.deliver(ctx, job)
				}
			}
		}()
	}
	<-ctx.Done()
	workers.Wait()

	d.mu.Lock()
	d.stopped = true
	d.mu.Unlock()
	return nil
}

// Wait blocks until deliveries started outside the worker pool have finished (used in tests).
func (d *Dispatcher) Wait() {
	d.wg.Wait()
}

// NeedLeaderElection ensures only the elected leader sends notifications.
func (d *Dispatcher) NeedLeaderElection() bool {
	return true
}

func (d *Dispatcher) deliver(ctx context.Context, job delivery) {
	log := logf.FromContext(ctx).WithValues("webhook", job.webhook.Name, "event", job.event, "namespace", job.namespace)
	timeout := webhookTimeout(job.webhook)

	if job.parent.IsValid() {
		ctx = trace.ContextWithSpanContext(ctx, job.parent)
	}
	ctx, span := tracer.Start(ctx, "notify.WebhookDispatch", trace.WithSpanKind(trace.SpanKindProducer), trace.WithAttributes(
		attribute.String("webhook.name", job.webhook.Name),
		attribute.String("webhook.event", string(job.event)),
		attribute.String("rollout.namespace", job.namespace),
	))
	defer span.End()

	var signingKey []byte
	if ref := job.webhook.SecretRef; ref != nil {
		key, err := d.signingKey(ctx, job.namespace, ref, timeout)
		if err != nil {
			metrics.RecordWebhookDelivery(string(job.event), metrics.WebhookDeliveryError)
			log.Error(err, "failed to resolve webhook signing secret; not sending unsigned delivery")
			span.RecordError(err)
			span.SetStatus(codes.Error, "signing secret unavailable")
			return
		}
		signingKey = key
	}

	deliveryID := newDeliveryID()
	var lastErr error
	attempts := 0
	for attempt := 1; attempt <= d.maxAttempts; attempt++ {
		attempts = attempt
		retryable, err := d.post(ctx, job, signingKey, deliveryID, timeout, attempt)
		if err == nil {
			metrics.RecordWebhookDelivery(string(job.event), metrics.WebhookDeliverySuccess)
			span.SetAttributes(attribute.Int("webhook.attempts", attempts))
			return
		}
		lastErr = err
		if !retryable || attempt == d.maxAttempts || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(d.backoff * time.Duration(attempt)):
		}
	}
	metrics.RecordWebhookDelivery(string(job.event), metrics.WebhookDeliveryError)
	log.Error(lastErr, "webhook notification delivery failed")
	span.SetAttributes(attribute.Int("webhook.attempts", attempts))
	if lastErr != nil {
		span.RecordError(lastErr)
		span.SetStatus(codes.Error, lastErr.Error())
	}
}

func (d *Dispatcher) post(
	ctx context.Context,
	job delivery,
	signingKey []byte,
	deliveryID string,
	timeout time.Duration,
	attempt int,
) (retryable bool, err error) {
	ctx, span := tracer.Start(ctx, "notify.WebhookAttempt", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String("webhook.name", job.webhook.Name),
		attribute.String("webhook.event", string(job.event)),
		attribute.Int("webhook.attempt", attempt),
	))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, job.webhook.URL, bytes.NewReader(job.body))
	if err != nil {
		return false, fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set(HeaderEvent, string(job.event))
	req.Header.Set(HeaderDelivery, deliveryID)
	if signingKey != nil {
		req.Header.Set(HeaderSignature, Sign(signingKey, job.body))
	}
	// Propagate W3C trace context (traceparent/tracestate) and baggage to the receiver.
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return true, fmt.Errorf("send webhook request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))

	span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return false, nil
	}
	return resp.StatusCode >= 500, fmt.Errorf("webhook responded with HTTP %d", resp.StatusCode)
}

func (d *Dispatcher) signingKey(ctx context.Context, namespace string, ref *rolloutv1alpha1.WebhookSecretRef, timeout time.Duration) ([]byte, error) {
	if ref.Name == "" || ref.Key == "" {
		return nil, errors.New("secretRef requires both name and key")
	}
	getCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var secret corev1.Secret
	if err := d.reader.Get(getCtx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &secret); err != nil {
		return nil, fmt.Errorf("get signing Secret %s/%s: %w", namespace, ref.Name, err)
	}
	key, ok := secret.Data[ref.Key]
	if !ok || len(key) == 0 {
		return nil, fmt.Errorf("signing Secret %s/%s has no non-empty key %q", namespace, ref.Name, ref.Key)
	}
	return key, nil
}

func webhookTimeout(wh rolloutv1alpha1.WebhookNotificationSpec) time.Duration {
	secs := DefaultTimeoutSeconds
	if wh.TimeoutSeconds != nil && *wh.TimeoutSeconds > 0 {
		secs = *wh.TimeoutSeconds
	}
	if secs > MaxTimeoutSeconds {
		secs = MaxTimeoutSeconds
	}
	return time.Duration(secs) * time.Second
}

// Sign computes the X-RolloutGuard-Signature-256 header value for body using key.
func Sign(key, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature reports whether signature matches the HMAC-SHA256 of body computed with key.
func VerifySignature(key, body []byte, signature string) bool {
	return hmac.Equal([]byte(Sign(key, body)), []byte(signature))
}

func newDeliveryID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
