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
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
	"github.com/Kayd-06/rolloutguard/internal/ui"
)

func TestEmbeddedUIEnvtest(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rolloutv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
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
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := testEnv.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	replicas := int32(3)
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "ui-demo", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ui-demo"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "ui-demo"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app:v1"}}},
			},
		},
	}
	if err := c.Create(ctx, dep); err != nil {
		t.Fatalf("create deployment: %v", err)
	}

	ro := &rolloutv1beta1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "ui-demo", Namespace: "default"},
		Spec: rolloutv1beta1.CanaryRolloutSpec{
			TargetRef:   rolloutv1beta1.TargetDeploymentRef{Name: "ui-demo"},
			CanaryImage: "app:v2",
			Steps: []rolloutv1beta1.CanaryStep{
				{SetWeight: 20},
				{SetWeight: 50, ManualGate: true},
				{SetWeight: 100},
			},
			TrafficRouting: &rolloutv1beta1.TrafficRoutingSpec{
				HTTPRouteRef:  &rolloutv1beta1.HTTPRouteRef{Name: "ui-demo"},
				HeaderRouting: &rolloutv1beta1.HeaderRoutingSpec{HeaderName: "X-Canary", HeaderValue: "always"},
			},
		},
	}
	if err := c.Create(ctx, ro); err != nil {
		t.Fatalf("create CanaryRollout: %v", err)
	}

	ro.Status = rolloutv1beta1.CanaryRolloutStatus{
		Phase:              rolloutv1beta1.PhaseProgressing,
		CurrentStepIndex:   1,
		CurrentWeight:      50,
		StableImage:        "app:v1",
		CanaryImage:        "app:v2",
		WaitingForApproval: true,
		LastStatisticalAnalysis: &rolloutv1beta1.StatisticalAnalysisResult{
			Template: "latency", Method: "welchT", Direction: "lowerIsBetter", Verdict: "Pass",
			PValue: "0.4210", EffectSize: "0.05", BaselineSamples: 24, CanarySamples: 22,
		},
		Conditions: []metav1.Condition{{
			Type: "Progressing", Status: metav1.ConditionFalse, Reason: "WaitingForApproval",
			Message: "waiting at manual gate", LastTransitionTime: metav1.Now(),
		}},
		History: []rolloutv1beta1.RolloutHistoryEntry{{
			Revision: 1, Image: "app:v1", PreviousImage: "app:v0", Outcome: rolloutv1beta1.OutcomeCompleted,
			FinishedAt: metav1.Now(), FinalStepIndex: 2,
		}},
	}
	if err := c.Status().Update(ctx, ro); err != nil {
		t.Fatalf("update status: %v", err)
	}

	srv, err := ui.NewServer(c, ui.Options{BindAddress: "127.0.0.1:0", PollInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/rollouts")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/api/rollouts = %d", resp.StatusCode)
	}
	var snap ui.Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Rollouts) != 1 {
		t.Fatalf("expected 1 rollout, got %d", len(snap.Rollouts))
	}
	got := snap.Rollouts[0]
	if got.Name != "ui-demo" || got.Phase != "Progressing" || got.CurrentWeight != 50 || !got.WaitingForApproval {
		t.Errorf("rollout view = %+v", got)
	}
	if got.LastStatisticalAnalysis == nil || got.LastStatisticalAnalysis.Method != "welchT" || got.LastStatisticalAnalysis.Verdict != "Pass" ||
		got.LastStatisticalAnalysis.BaselineSamples != 24 || got.LastStatisticalAnalysis.CanarySamples != 22 {
		t.Errorf("statistical analysis = %+v", got.LastStatisticalAnalysis)
	}
	if !got.Traffic.Weighted || !got.Traffic.HeaderRouting || len(got.Steps) != 3 || len(got.History) != 1 || len(got.Conditions) != 1 {
		t.Errorf("view details = %+v", got)
	}
	if got.Replicas.Stable == nil || *got.Replicas.Stable != 3 {
		t.Errorf("stable replicas = %v, want 3", got.Replicas.Stable)
	}
	if snap.Summary.WaitingApproval != 1 || snap.Summary.Progressing != 1 {
		t.Errorf("summary = %+v", snap.Summary)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/events", nil)
	sse, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sse.Body.Close() }()
	if ct := sse.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("SSE Content-Type = %q", ct)
	}
	reader := bufio.NewReader(sse.Body)
	readRollouts := func() ui.Snapshot {
		t.Helper()
		event := ""
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("read SSE: %v", err)
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:") && event == "rollouts":
				var s ui.Snapshot
				if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &s); err != nil {
					t.Fatal(err)
				}
				return s
			}
		}
	}
	first := readRollouts()
	if len(first.Rollouts) != 1 || first.Rollouts[0].CurrentWeight != 50 {
		t.Fatalf("initial SSE snapshot = %+v", first.Rollouts)
	}

	var latest rolloutv1beta1.CanaryRollout
	if err := c.Get(ctx, client.ObjectKeyFromObject(ro), &latest); err != nil {
		t.Fatal(err)
	}
	latest.Status.CurrentWeight = 100
	latest.Status.CurrentStepIndex = 2
	latest.Status.WaitingForApproval = false
	latest.Status.Phase = rolloutv1beta1.PhaseSucceeded
	if err := c.Status().Update(ctx, &latest); err != nil {
		t.Fatal(err)
	}
	for {
		next := readRollouts()
		if len(next.Rollouts) == 1 && next.Rollouts[0].Phase == "Succeeded" && next.Rollouts[0].CurrentWeight == 100 {
			if next.Summary.Succeeded != 1 {
				t.Errorf("updated summary = %+v", next.Summary)
			}
			break
		}
	}
}
