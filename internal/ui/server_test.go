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

package ui

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := rolloutv1beta1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func ptr[T any](v T) *T { return &v }

func rollout(ns, name string, phase rolloutv1beta1.RolloutPhase, weight int32) *rolloutv1beta1.CanaryRollout {
	return &rolloutv1beta1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: rolloutv1beta1.CanaryRolloutSpec{
			TargetRef:   rolloutv1beta1.TargetDeploymentRef{Name: name},
			CanaryImage: "app:v2",
			Steps: []canaryStep{
				{SetWeight: 20},
				{SetWeight: 50, ManualGate: true},
			},
		},
		Status: rolloutv1beta1.CanaryRolloutStatus{
			Phase:         phase,
			CurrentWeight: weight,
			StableImage:   "app:v1",
		},
	}
}

type canaryStep = rolloutv1beta1.CanaryStep

func newTestServer(t *testing.T, objs ...client.Object) (*Server, client.Client) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&rolloutv1beta1.CanaryRollout{}).
		WithObjects(objs...).Build()
	s, err := NewServer(c, Options{BindAddress: "127.0.0.1:0", PollInterval: 20 * time.Millisecond, KeepAliveInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

func do(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
	return rec
}

func assertSecurityHeaders(t *testing.T, h http.Header) {
	t.Helper()
	want := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	csp := h.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("weak Content-Security-Policy %q", csp)
	}
	if strings.Contains(csp, "http:") || strings.Contains(csp, "https:") || strings.Contains(csp, "unsafe-inline") {
		t.Errorf("Content-Security-Policy allows external or inline content: %q", csp)
	}
}

func TestIndexAndStaticAssets(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.Handler()

	rec := do(t, h, http.MethodGet, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET / Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "<title>RolloutGuard Dashboard</title>") {
		t.Errorf("GET / did not serve the dashboard HTML")
	}
	assertSecurityHeaders(t, rec.Header())

	for path, ct := range map[string]string{"/app.js": "text/javascript", "/style.css": "text/css"} {
		rec := do(t, h, http.MethodGet, path)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), ct) {
			t.Errorf("GET %s = %d %q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		assertSecurityHeaders(t, rec.Header())
	}
	if strings.Contains(string(s.appJS), "innerHTML") {
		t.Errorf("app.js must not use innerHTML")
	}
	if rec := do(t, h, http.MethodHead, "/"); rec.Code != http.StatusOK {
		t.Errorf("HEAD / = %d", rec.Code)
	}
	if rec := do(t, h, http.MethodGet, "/nope"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /nope = %d", rec.Code)
	}
}

func TestReadOnlyRejectsMutatingMethods(t *testing.T) {
	s, _ := newTestServer(t, rollout("default", "a", rolloutv1beta1.PhaseProgressing, 20))
	h := s.Handler()
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, p := range []string{"/", "/api/rollouts", "/api/rollouts/default/a", "/api/events"} {
			rec := do(t, h, m, p)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", m, p, rec.Code)
			}
			if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
				t.Errorf("%s %s Allow = %q", m, p, allow)
			}
		}
	}
}

func TestHealthz(t *testing.T) {
	s, _ := newTestServer(t)
	rec := do(t, s.Handler(), http.MethodGet, "/api/healthz")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"status":"ok"}` {
		t.Fatalf("healthz = %d %q", rec.Code, rec.Body.String())
	}
}

func TestListRolloutsSortedFilteredAndSummarized(t *testing.T) {
	paused := rollout("team-b", "paused", rolloutv1beta1.PhaseProgressing, 30)
	paused.Spec.Paused = true

	waiting := rollout("team-a", "gate", rolloutv1beta1.PhaseProgressing, 50)
	waiting.Status.WaitingForApproval = true
	waiting.Status.CurrentStepIndex = 1
	pct := int32(25)
	waiting.Spec.TrafficRouting = &rolloutv1beta1.TrafficRoutingSpec{
		HTTPRouteRef:  &rolloutv1beta1.HTTPRouteRef{Name: "app-route"},
		HeaderRouting: &rolloutv1beta1.HeaderRoutingSpec{HeaderName: "X-Canary", HeaderValue: "always"},
		Mirror:        &rolloutv1beta1.TrafficMirrorSpec{Enabled: true, Percent: &pct},
	}
	waiting.Status.LastStatisticalAnalysis = &rolloutv1beta1.StatisticalAnalysisResult{
		Template: "latency", Method: "mannWhitneyU", Direction: "lowerIsBetter", Verdict: "Fail",
		PValue: "0.0012", EffectSize: "0.84", BaselineSamples: 20, CanarySamples: 20,
	}
	waiting.Status.Conditions = []metav1.Condition{{Type: "Progressing", Status: metav1.ConditionFalse, Reason: "WaitingForApproval"}}
	waiting.Status.History = []rolloutv1beta1.RolloutHistoryEntry{
		{Revision: 1, Image: "app:v1", Outcome: rolloutv1beta1.OutcomeCompleted, FinishedAt: metav1.Now()},
		{Revision: 2, Image: "app:v0", Outcome: rolloutv1beta1.OutcomeRolledBack, FinishedAt: metav1.Now()},
	}

	stableReplicas := int32(4)
	stable := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "gate", Namespace: "team-a"}, Spec: appsv1.DeploymentSpec{Replicas: &stableReplicas}}

	s, _ := newTestServer(t,
		rollout("team-b", "zeta", rolloutv1beta1.PhaseSucceeded, 100),
		rollout("team-a", "beta", rolloutv1beta1.PhaseDegraded, 0),
		rollout("team-a", "alpha", rolloutv1beta1.PhaseAnalyzing, 20),
		paused, waiting, stable,
	)
	h := s.Handler()

	get := func(target string) Snapshot {
		t.Helper()
		rec := do(t, h, http.MethodGet, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", target, rec.Code, rec.Body.String())
		}
		var snap Snapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
			t.Fatalf("decode %s: %v", target, err)
		}
		return snap
	}

	snap := get("/api/rollouts")
	var order []string
	for _, r := range snap.Rollouts {
		order = append(order, r.Namespace+"/"+r.Name)
	}
	want := "team-a/alpha,team-a/beta,team-a/gate,team-b/paused,team-b/zeta"
	if got := strings.Join(order, ","); got != want {
		t.Errorf("order = %s, want %s", got, want)
	}
	if strings.Join(snap.Namespaces, ",") != "team-a,team-b" {
		t.Errorf("namespaces = %v", snap.Namespaces)
	}
	sum := snap.Summary
	if sum.Total != 5 || sum.Progressing != 3 || sum.WaitingApproval != 1 || sum.Paused != 1 || sum.Succeeded != 1 || sum.RolledBack != 1 {
		t.Errorf("summary = %+v", sum)
	}
	if sum.ByPhase["Progressing"] != 2 || sum.ByPhase["Analyzing"] != 1 || sum.ByPhase["Succeeded"] != 1 || sum.ByPhase["Degraded"] != 1 {
		t.Errorf("byPhase = %v", sum.ByPhase)
	}

	gate := snap.Rollouts[2]
	if !gate.Traffic.Weighted || !gate.Traffic.HeaderRouting || !gate.Traffic.Mirror || gate.Traffic.Mode != "gateway" {
		t.Errorf("traffic = %+v", gate.Traffic)
	}
	if gate.Traffic.MirrorPercent == nil || *gate.Traffic.MirrorPercent != 25 || gate.Traffic.HTTPRoute != "team-a/app-route" {
		t.Errorf("traffic details = %+v", gate.Traffic)
	}
	if gate.Traffic.HeaderMatchType != "Exact" {
		t.Errorf("header match type = %q", gate.Traffic.HeaderMatchType)
	}
	if st := gate.LastStatisticalAnalysis; st == nil || st.Verdict != "Fail" || st.PValue != "0.0012" || st.EffectSize != "0.84" || st.BaselineSamples != 20 || st.CanarySamples != 20 || st.Method != "mannWhitneyU" {
		t.Errorf("statistical = %+v", st)
	}
	if len(gate.Steps) != 2 || !gate.Steps[1].ManualGate || gate.CurrentStepIndex != 1 {
		t.Errorf("steps = %+v", gate.Steps)
	}
	if len(gate.History) != 2 || gate.History[0].Revision != 2 {
		t.Errorf("history should be newest first: %+v", gate.History)
	}
	if len(gate.Conditions) != 1 || gate.Conditions[0].Reason != "WaitingForApproval" {
		t.Errorf("conditions = %+v", gate.Conditions)
	}
	if gate.Replicas.Stable == nil || *gate.Replicas.Stable != 4 {
		t.Errorf("stable replicas = %v", gate.Replicas.Stable)
	}
	if snap.Rollouts[0].Traffic.Mode != "replica" {
		t.Errorf("alpha traffic mode = %q", snap.Rollouts[0].Traffic.Mode)
	}

	if ns := get("/api/rollouts?namespace=team-b"); len(ns.Rollouts) != 2 || ns.Summary.Total != 2 || len(ns.Namespaces) != 2 {
		t.Errorf("namespace filter = %d rollouts, summary %+v, namespaces %v", len(ns.Rollouts), ns.Summary, ns.Namespaces)
	}
	if ph := get("/api/rollouts?phase=degraded"); len(ph.Rollouts) != 1 || ph.Rollouts[0].Name != "beta" || ph.Summary.RolledBack != 1 {
		t.Errorf("phase filter = %+v", ph.Rollouts)
	}
	if both := get("/api/rollouts?namespace=team-a&phase=Progressing"); len(both.Rollouts) != 1 || both.Rollouts[0].Name != "gate" {
		t.Errorf("combined filter = %+v", both.Rollouts)
	}
}

func TestGetRollout(t *testing.T) {
	s, _ := newTestServer(t, rollout("default", "web", rolloutv1beta1.PhaseProgressing, 20))
	h := s.Handler()

	rec := do(t, h, http.MethodGet, "/api/rollouts/default/web")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET existing = %d", rec.Code)
	}
	var v RolloutView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Namespace != "default" || v.Name != "web" || v.CurrentWeight != 20 {
		t.Errorf("detail = %+v", v)
	}

	for _, p := range []string{"/api/rollouts/default/missing", "/api/rollouts/other/web"} {
		if rec := do(t, h, http.MethodGet, p); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, rec.Code)
		}
	}
}

// sseReader parses Server-Sent Events from a streaming response.
type sseReader struct {
	r *bufio.Reader
}

func (s *sseReader) next(t *testing.T) (event string, data string) {
	t.Helper()
	for {
		line, err := s.r.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if event != "" || data != "" {
				return event, data
			}
		case strings.HasPrefix(line, ":"):
			return "comment", strings.TrimSpace(strings.TrimPrefix(line, ":"))
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
	}
}

func TestEventsStreamUpdatesAndShutdown(t *testing.T) {
	s, c := newTestServer(t, rollout("default", "web", rolloutv1beta1.PhaseProgressing, 20))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.serve(ctx, ln) }()

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+ln.Addr().String()+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	if resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Errorf("SSE headers = %v", resp.Header)
	}
	assertSecurityHeaders(t, resp.Header)

	sr := &sseReader{r: bufio.NewReader(resp.Body)}
	ev, data := sr.next(t)
	if ev != "rollouts" {
		t.Fatalf("first event = %q", ev)
	}
	var snap Snapshot
	if err := json.Unmarshal([]byte(data), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Rollouts) != 1 || snap.Rollouts[0].CurrentWeight != 20 {
		t.Fatalf("initial snapshot = %+v", snap.Rollouts)
	}

	// Change the rollout; expect a new rollouts event.
	var ro rolloutv1beta1.CanaryRollout
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "web"}, &ro); err != nil {
		t.Fatal(err)
	}
	ro.Status.CurrentWeight = 50
	if err := c.Status().Update(context.Background(), &ro); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	sawKeepAlive := false
	for {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for updated snapshot")
		}
		ev, data = sr.next(t)
		if ev == "comment" {
			sawKeepAlive = true
			continue
		}
		if ev != "rollouts" {
			t.Fatalf("unexpected event %q", ev)
		}
		if err := json.Unmarshal([]byte(data), &snap); err != nil {
			t.Fatal(err)
		}
		if snap.Rollouts[0].CurrentWeight == 50 {
			break
		}
	}
	_ = sawKeepAlive

	// While nothing changes, only keepalive comments (no duplicate rollouts events) may arrive.
	idleUntil := time.Now().Add(400 * time.Millisecond)
	keepAlives := 0
	type result struct {
		ev  string
		err error
	}
	lines := make(chan result, 64)
	go func() {
		for {
			line, err := sr.r.ReadString('\n')
			if err != nil {
				lines <- result{err: err}
				return
			}
			lines <- result{ev: strings.TrimRight(line, "\r\n")}
		}
	}()
loop:
	for {
		select {
		case res := <-lines:
			if res.err != nil {
				t.Fatalf("stream closed while idle: %v", res.err)
			}
			if strings.HasPrefix(res.ev, "event: rollouts") {
				t.Fatal("duplicate rollouts event sent while nothing changed")
			}
			if strings.HasPrefix(res.ev, ": keepalive") {
				keepAlives++
			}
		case <-time.After(time.Until(idleUntil)):
			break loop
		}
	}
	if keepAlives == 0 {
		t.Errorf("expected keepalive comments while idle")
	}

	// Cancelling the server context must close the stream and stop the server.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server stopped with error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("server did not shut down after context cancellation")
	}
	closed := time.After(5 * time.Second)
	for {
		select {
		case res := <-lines:
			if res.err != nil {
				if res.err != io.EOF && !strings.Contains(res.err.Error(), "closed") {
					t.Logf("stream ended with %v", res.err)
				}
				return
			}
		case <-closed:
			t.Fatal("SSE stream did not close after server shutdown")
		}
	}
}

func TestEventsClientDisconnect(t *testing.T) {
	s, _ := newTestServer(t)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	sr := &sseReader{r: bufio.NewReader(resp.Body)}
	if ev, _ := sr.next(t); ev != "rollouts" {
		t.Fatalf("first event = %q", ev)
	}
	cancel()
	_ = resp.Body.Close()
}

func TestNewServerValidation(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	if _, err := NewServer(nil, Options{BindAddress: ":8090"}); err == nil {
		t.Error("expected error for nil reader")
	}
	if _, err := NewServer(c, Options{}); err == nil {
		t.Error("expected error for empty bind address")
	}
	s, err := NewServer(c, Options{BindAddress: ":8090"})
	if err != nil {
		t.Fatal(err)
	}
	if s.NeedLeaderElection() {
		t.Error("dashboard should run on every replica")
	}
	if err := s.Start(func() context.Context { ctx, cancel := context.WithCancel(context.Background()); cancel(); return ctx }()); err != nil {
		t.Errorf("Start with cancelled context: %v", err)
	}
}

var _ = ptr[int]
