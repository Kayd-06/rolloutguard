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

package v1alpha1

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/conversion"

	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

func ptrTo[T any](v T) *T { return &v }

// fullyPopulatedCanaryRollout returns a v1alpha1 CanaryRollout with every spec and status field set.
func fullyPopulatedCanaryRollout() *CanaryRollout {
	start := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	finish := metav1.NewTime(time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC))
	return &CanaryRollout{
		TypeMeta: metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "CanaryRollout"},
		ObjectMeta: metav1.ObjectMeta{
			Name:              "checkout",
			Namespace:         "shop",
			Labels:            map[string]string{"app": "checkout"},
			Annotations:       map[string]string{"rollout.kayd.dev/promote": "step"},
			Finalizers:        []string{"rollout.kayd.dev/finalizer"},
			Generation:        7,
			UID:               "uid-123",
			CreationTimestamp: start,
		},
		Spec: CanaryRolloutSpec{
			TargetRef:   TargetDeploymentRef{Name: "checkout", ContainerName: "app"},
			CanaryImage: "checkout:v2",
			Steps: []CanaryStep{
				{SetWeight: 0, Pause: &metav1.Duration{Duration: 30 * time.Second}, ManualGate: true},
				{SetWeight: 25, Pause: &metav1.Duration{Duration: 2 * time.Minute}},
				{SetWeight: 100},
			},
			TrafficRouting: &TrafficRoutingSpec{
				HTTPRouteRef:      &HTTPRouteRef{Name: "checkout-route", Namespace: "shop"},
				StableServiceName: "checkout",
				CanaryServiceName: "checkout-canary",
				Mirror:            &TrafficMirrorSpec{Enabled: true, Percent: ptrTo(int32(50))},
				HeaderRouting: &HeaderRoutingSpec{
					HeaderName:  "X-Canary",
					HeaderValue: "^qa-.*",
					MatchType:   HeaderMatchRegularExpression,
				},
			},
			Analysis: &AnalysisSpec{
				Templates:         []MetricTemplateRef{{Name: "error-rate"}, {Name: "smoke", Namespace: "tests"}},
				FailureLimit:      3,
				InconclusiveLimit: 5,
			},
			Paused: true,
			Abort:  true,
			Notifications: &NotificationsSpec{
				Webhooks: []WebhookNotificationSpec{
					{
						Name:           "ops",
						URL:            "https://hooks.example.com/rolloutguard",
						SecretRef:      &WebhookSecretRef{Name: "signing", Key: "hmac"},
						Events:         []NotificationEvent{EventRolloutStarted, EventManualGateWaiting, EventRolloutRolledBack},
						TimeoutSeconds: ptrTo(int32(10)),
					},
					{Name: "plain", URL: "http://alerts.internal:8080/hook"},
				},
			},
			RevisionHistoryLimit: ptrTo(int32(25)),
		},
		Status: CanaryRolloutStatus{
			Phase:               PhaseAnalyzing,
			ObservedGeneration:  7,
			CurrentStepIndex:    1,
			CurrentWeight:       25,
			StableImage:         "checkout:v1",
			CanaryImage:         "checkout:v2",
			StepStartedAt:       &start,
			FailedChecks:        1,
			InconclusiveChecks:  2,
			LastAnalysisMessage: "error-rate passed",
			LastStatisticalAnalysis: &StatisticalAnalysisResult{
				Template: "latency", Method: "mannWhitneyU", Direction: "lowerIsBetter", Verdict: "Fail",
				PValue: "0.0012", EffectSize: "0.84", BaselineSamples: 20, CanarySamples: 20,
			},
			WaitingForApproval: true,
			History: []RolloutHistoryEntry{
				{
					Revision: 1, Image: "checkout:v1", PreviousImage: "checkout:v0", Outcome: OutcomeCompleted,
					StartedAt: &start, FinishedAt: finish, FinalStepIndex: 2, Reason: "Promoted", Message: "done",
				},
				{
					Revision: 2, Image: "checkout:v2", PreviousImage: "checkout:v1", Outcome: OutcomeRolledBack,
					FinishedAt: finish, FinalStepIndex: 1, Reason: "SLOBreach",
				},
				{Revision: 3, Image: "checkout:v3", Outcome: OutcomeAborted, FinishedAt: finish},
			},
			Conditions: []metav1.Condition{{
				Type: "ManualGate", Status: metav1.ConditionTrue, Reason: "WaitingForApproval",
				Message: "waiting", LastTransitionTime: finish, ObservedGeneration: 7,
			}},
		},
	}
}

func fullyPopulatedMetricTemplate() *MetricTemplate {
	return &MetricTemplate{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "MetricTemplate"},
		ObjectMeta: metav1.ObjectMeta{Name: "smoke", Namespace: "shop", Labels: map[string]string{"tier": "slo"}},
		Spec: MetricTemplateSpec{
			Provider: MetricProviderJob,
			Prometheus: &PrometheusProviderSpec{
				Address: "http://prometheus.monitoring.svc:9090", Query: "sum(rate(errors[1m]))",
				BaselineQuery: "sum(rate(errors_stable[1m]))",
			},
			HTTP: &HTTPProviderSpec{
				URL: "http://checkout-canary.shop.svc:8080/healthz", Method: "POST", ExpectedStatus: 204,
				Timeout: &metav1.Duration{Duration: 3 * time.Second},
			},
			Job: &JobMetricSpec{
				Image:   "smoke:latest",
				Command: []string{"/bin/sh", "-c"},
				Args:    []string{"run-smoke", "{{.Namespace}}", "{{.CanaryService}}"},
				Env: []JobEnvVar{
					{Name: "STEP", Value: "{{.StepIndex}}"},
					{Name: "IMAGE", Value: "{{.CanaryImage}}"},
				},
				ServiceAccountName:      "smoke-runner",
				BackoffLimit:            ptrTo(int32(1)),
				ActiveDeadlineSeconds:   ptrTo(int64(600)),
				TTLSecondsAfterFinished: ptrTo(int32(120)),
			},
			SuccessCondition: &SuccessConditionSpec{
				MaxValue: ptrTo("0.05"), MinValue: ptrTo("0.9"), MaxDelta: ptrTo("0.02"), MaxRatio: ptrTo("1.25"),
			},
			Statistical: &StatisticalConfig{
				Method: StatisticalMethodWelchT, Direction: StatisticalDirectionTwoSided,
				Alpha: ptrTo("0.01"), MinSamples: 20, MinEffectSize: ptrTo("0.3"),
				RangeWindow: "10m", RangeStep: "30s",
			},
			Interval:     &metav1.Duration{Duration: 15 * time.Second},
			FailureLimit: 2,
		},
	}
}

// normalized returns the JSON representation of obj with apiVersion/kind removed, so objects of
// different API versions can be compared field by field.
func normalized(t *testing.T, obj runtime.Object) map[string]any {
	t.Helper()
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal %T: %v", obj, err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal %T: %v", obj, err)
	}
	delete(m, "apiVersion")
	delete(m, "kind")
	return m
}

func assertSameFields(t *testing.T, want, got runtime.Object) {
	t.Helper()
	w, g := normalized(t, want), normalized(t, got)
	if !reflect.DeepEqual(w, g) {
		wj, _ := json.MarshalIndent(w, "", "  ")
		gj, _ := json.MarshalIndent(g, "", "  ")
		t.Fatalf("converted object differs:\nwant: %s\ngot:  %s", wj, gj)
	}
}

func snapshot(t *testing.T, obj runtime.Object) string {
	t.Helper()
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal %T: %v", obj, err)
	}
	return string(data)
}

func TestCanaryRolloutConversionRoundTrip(t *testing.T) {
	cases := map[string]*CanaryRollout{
		"fully populated": fullyPopulatedCanaryRollout(),
		"minimal": {
			ObjectMeta: metav1.ObjectMeta{Name: "min", Namespace: "default"},
			Spec: CanaryRolloutSpec{
				TargetRef:   TargetDeploymentRef{Name: "min"},
				CanaryImage: "min:v1",
				Steps:       []CanaryStep{{SetWeight: 100}},
			},
		},
		"empty optional structs": {
			ObjectMeta: metav1.ObjectMeta{Name: "empty", Namespace: "default"},
			Spec: CanaryRolloutSpec{
				TargetRef:      TargetDeploymentRef{Name: "empty"},
				CanaryImage:    "empty:v1",
				Steps:          []CanaryStep{{SetWeight: 10}},
				TrafficRouting: &TrafficRoutingSpec{Mirror: &TrafficMirrorSpec{}},
				Analysis:       &AnalysisSpec{},
				Notifications:  &NotificationsSpec{Webhooks: []WebhookNotificationSpec{}},
			},
			Status: CanaryRolloutStatus{History: []RolloutHistoryEntry{}, Conditions: []metav1.Condition{}},
		},
		"zero value": {},
	}

	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			srcBefore := snapshot(t, src)

			// v1alpha1 -> v1beta1
			hub := &rolloutv1beta1.CanaryRollout{}
			if err := src.ConvertTo(hub); err != nil {
				t.Fatalf("ConvertTo: %v", err)
			}
			if hub.APIVersion != rolloutv1beta1.GroupVersion.String() || hub.Kind != "CanaryRollout" {
				t.Fatalf("hub TypeMeta = %s/%s, want rollout.kayd.dev/v1beta1/CanaryRollout", hub.APIVersion, hub.Kind)
			}
			assertSameFields(t, src, hub)
			hubBefore := snapshot(t, hub)

			// v1beta1 -> v1alpha1
			back := &CanaryRollout{}
			if err := back.ConvertFrom(hub); err != nil {
				t.Fatalf("ConvertFrom: %v", err)
			}
			if back.APIVersion != GroupVersion.String() || back.Kind != "CanaryRollout" {
				t.Fatalf("spoke TypeMeta = %s/%s, want rollout.kayd.dev/v1alpha1/CanaryRollout", back.APIVersion, back.Kind)
			}
			assertSameFields(t, src, back)

			// v1beta1 -> v1alpha1 -> v1beta1
			hubBack := &rolloutv1beta1.CanaryRollout{}
			if err := back.ConvertTo(hubBack); err != nil {
				t.Fatalf("ConvertTo (second): %v", err)
			}
			assertSameFields(t, hub, hubBack)

			if got := snapshot(t, src); got != srcBefore {
				t.Fatalf("source v1alpha1 object mutated by conversion:\nbefore: %s\nafter:  %s", srcBefore, got)
			}
			if got := snapshot(t, hub); got != hubBefore {
				t.Fatalf("source v1beta1 object mutated by conversion:\nbefore: %s\nafter:  %s", hubBefore, got)
			}

			if src.Spec.TrafficRouting != nil && src.Spec.TrafficRouting.Mirror != nil {
				hub.Spec.TrafficRouting.Mirror.Enabled = !hub.Spec.TrafficRouting.Mirror.Enabled
				if got := snapshot(t, src); got != srcBefore {
					t.Fatal("mutating converted hub changed the source object")
				}
			}
		})
	}
}

func TestMetricTemplateConversionRoundTrip(t *testing.T) {
	promOnly := &MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "prom", Namespace: "default"},
		Spec: MetricTemplateSpec{
			Provider:   MetricProviderPrometheus,
			Prometheus: &PrometheusProviderSpec{Address: "http://prom:9090", Query: "up"},
		},
	}
	httpOnly := &MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "http", Namespace: "default"},
		Spec: MetricTemplateSpec{
			Provider: MetricProviderHTTP,
			HTTP:     &HTTPProviderSpec{URL: "http://svc/healthz"},
		},
	}
	cases := map[string]*MetricTemplate{
		"fully populated job": fullyPopulatedMetricTemplate(),
		"prometheus only":     promOnly,
		"http only":           httpOnly,
		"empty job spec": {
			ObjectMeta: metav1.ObjectMeta{Name: "empty-job"},
			Spec:       MetricTemplateSpec{Provider: MetricProviderJob, Job: &JobMetricSpec{Image: "x", Env: []JobEnvVar{}}},
		},
		"zero value": {},
	}

	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			srcBefore := snapshot(t, src)

			hub := &rolloutv1beta1.MetricTemplate{}
			if err := src.ConvertTo(hub); err != nil {
				t.Fatalf("ConvertTo: %v", err)
			}
			if hub.APIVersion != rolloutv1beta1.GroupVersion.String() || hub.Kind != "MetricTemplate" {
				t.Fatalf("hub TypeMeta = %s/%s, want rollout.kayd.dev/v1beta1/MetricTemplate", hub.APIVersion, hub.Kind)
			}
			assertSameFields(t, src, hub)
			hubBefore := snapshot(t, hub)

			back := &MetricTemplate{}
			if err := back.ConvertFrom(hub); err != nil {
				t.Fatalf("ConvertFrom: %v", err)
			}
			if back.APIVersion != GroupVersion.String() || back.Kind != "MetricTemplate" {
				t.Fatalf("spoke TypeMeta = %s/%s, want rollout.kayd.dev/v1alpha1/MetricTemplate", back.APIVersion, back.Kind)
			}
			assertSameFields(t, src, back)

			hubBack := &rolloutv1beta1.MetricTemplate{}
			if err := back.ConvertTo(hubBack); err != nil {
				t.Fatalf("ConvertTo (second): %v", err)
			}
			assertSameFields(t, hub, hubBack)

			if got := snapshot(t, src); got != srcBefore {
				t.Fatalf("source v1alpha1 object mutated by conversion:\nbefore: %s\nafter:  %s", srcBefore, got)
			}
			if got := snapshot(t, hub); got != hubBefore {
				t.Fatalf("source v1beta1 object mutated by conversion:\nbefore: %s\nafter:  %s", hubBefore, got)
			}
			if src.Spec.Job != nil && len(src.Spec.Job.Env) > 0 {
				hub.Spec.Job.Env[0].Value = "changed"
				hub.Spec.Job.Args[0] = "changed"
				if got := snapshot(t, src); got != srcBefore {
					t.Fatal("mutating converted hub changed the source object")
				}
			}
		})
	}
}

func TestConversionRejectsWrongHubType(t *testing.T) {
	cr := fullyPopulatedCanaryRollout()
	if err := cr.ConvertTo(&rolloutv1beta1.MetricTemplate{}); err == nil {
		t.Fatal("CanaryRollout.ConvertTo accepted a MetricTemplate hub")
	}
	if err := cr.ConvertFrom(&rolloutv1beta1.MetricTemplate{}); err == nil {
		t.Fatal("CanaryRollout.ConvertFrom accepted a MetricTemplate hub")
	}
	mt := fullyPopulatedMetricTemplate()
	if err := mt.ConvertTo(&rolloutv1beta1.CanaryRollout{}); err == nil {
		t.Fatal("MetricTemplate.ConvertTo accepted a CanaryRollout hub")
	}
	if err := mt.ConvertFrom(&rolloutv1beta1.CanaryRollout{}); err == nil {
		t.Fatal("MetricTemplate.ConvertFrom accepted a CanaryRollout hub")
	}
}

func TestHubAndSpokeInterfaces(t *testing.T) {
	var _ conversion.Hub = &rolloutv1beta1.CanaryRollout{}
	var _ conversion.Hub = &rolloutv1beta1.MetricTemplate{}
	var _ conversion.Convertible = &CanaryRollout{}
	var _ conversion.Convertible = &MetricTemplate{}

	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rolloutv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []runtime.Object{&rolloutv1beta1.CanaryRollout{}, &rolloutv1beta1.MetricTemplate{}} {
		gvks, _, err := scheme.ObjectKinds(obj)
		if err != nil {
			t.Fatalf("ObjectKinds(%T): %v", obj, err)
		}
		if len(gvks) != 1 || gvks[0].Version != "v1beta1" {
			t.Fatalf("ObjectKinds(%T) = %v, want v1beta1", obj, gvks)
		}
	}
}

func blueGreenCanaryRollout() *CanaryRollout {
	cut := metav1.NewTime(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))
	down := metav1.NewTime(time.Date(2026, 12, 2, 9, 0, 30, 0, time.UTC))
	return &CanaryRollout{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "CanaryRollout"},
		ObjectMeta: metav1.ObjectMeta{Name: "bg", Namespace: "shop"},
		Spec: CanaryRolloutSpec{
			TargetRef:   TargetDeploymentRef{Name: "bg"},
			CanaryImage: "bg:v2",
			TrafficRouting: &TrafficRoutingSpec{
				HTTPRouteRef:      &HTTPRouteRef{Name: "bg-route"},
				StableServiceName: "bg",
				CanaryServiceName: "bg-preview",
			},
			BlueGreen: &BlueGreenSpec{
				ActiveService:         "bg",
				PreviewService:        "bg-preview",
				AutoPromotionEnabled:  true,
				AutoPromotionSeconds:  ptrTo(int32(15)),
				ScaleDownDelaySeconds: ptrTo(int32(45)),
				PrePromotionAnalysis: &AnalysisSpec{
					Templates:    []MetricTemplateRef{{Name: "smoke"}},
					FailureLimit: 2,
				},
				PostPromotionAnalysis: &AnalysisSpec{
					Templates:         []MetricTemplateRef{{Name: "error-rate"}},
					FailureLimit:      1,
					InconclusiveLimit: 3,
				},
			},
		},
		Status: CanaryRolloutStatus{
			Phase: PhaseAnalyzing,
			BlueGreen: &BlueGreenStatus{
				State:             BlueGreenScaleDownDelay,
				ActiveService:     "bg",
				PreviewService:    "bg-preview",
				ActiveSelector:    "green",
				PreviewSelector:   "green",
				PreviewReady:      true,
				PreviewReadyAt:    &cut,
				PromotionApproved: true,
				CutoverAt:         &cut,
				ScaleDownAt:       &down,
			},
		},
	}
}

func TestBlueGreenConversionRoundTrip(t *testing.T) {
	src := blueGreenCanaryRollout()
	before := snapshot(t, src)
	hub := &rolloutv1beta1.CanaryRollout{}
	if err := src.ConvertTo(hub); err != nil {
		t.Fatalf("ConvertTo: %v", err)
	}
	assertSameFields(t, src, hub)
	if hub.Spec.BlueGreen == nil || hub.Spec.BlueGreen.PreviewService != "bg-preview" ||
		hub.Status.BlueGreen == nil || hub.Status.BlueGreen.State != rolloutv1beta1.BlueGreenScaleDownDelay {
		t.Fatalf("hub lost blue-green fields: spec=%+v status=%+v", hub.Spec.BlueGreen, hub.Status.BlueGreen)
	}
	back := &CanaryRollout{}
	if err := back.ConvertFrom(hub); err != nil {
		t.Fatalf("ConvertFrom: %v", err)
	}
	assertSameFields(t, src, back)
	if got := snapshot(t, src); got != before {
		t.Fatal("source mutated by conversion")
	}
	hub.Spec.BlueGreen.PreviewService = "changed"
	hub.Status.BlueGreen.ActiveSelector = "blue"
	if got := snapshot(t, src); got != before {
		t.Fatal("mutating converted hub changed the source object")
	}
}

func TestWeightedScoringConversionRoundTrip(t *testing.T) {
	pass, marginal, weight := int32(85), int32(65), int32(4)
	evaluated := metav1.NewTime(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC))
	scoring := &ScoringSpec{PassScore: &pass, MarginalScore: &marginal, InconclusivePolicy: InconclusivePolicyCountAsZero}
	src := &CanaryRollout{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "CanaryRollout"},
		ObjectMeta: metav1.ObjectMeta{Name: "scored", Namespace: "shop"},
		Spec: CanaryRolloutSpec{
			TargetRef:   TargetDeploymentRef{Name: "scored"},
			CanaryImage: "app:v2",
			Steps:       []CanaryStep{{SetWeight: 100}},
			Analysis: &AnalysisSpec{
				Templates: []MetricTemplateRef{
					{Name: "latency", Weight: &weight},
					{Name: "smoke", Critical: true},
				},
				Scoring: scoring,
			},
			BlueGreen: &BlueGreenSpec{
				PrePromotionAnalysis:  &AnalysisSpec{Templates: []MetricTemplateRef{{Name: "smoke", Critical: true}}, Scoring: scoring},
				PostPromotionAnalysis: &AnalysisSpec{Templates: []MetricTemplateRef{{Name: "latency", Weight: &weight}}, Scoring: scoring},
			},
		},
		Status: CanaryRolloutStatus{
			LastAnalysisScore: &AnalysisScoreStatus{
				Score: "80", Verdict: ScoreVerdictMarginal, PassScore: 85, MarginalScore: 65, CriticalFailure: false,
				EvaluatedAt: evaluated,
				Metrics: []MetricScoreStatus{
					{Name: "latency", Weight: 4, Outcome: "Pass", Contribution: 4, Message: "ok"},
					{Name: "smoke", Weight: 1, Critical: true, Outcome: "Fail", Contribution: 0},
				},
			},
		},
	}
	before := snapshot(t, src)
	hub := &rolloutv1beta1.CanaryRollout{}
	if err := src.ConvertTo(hub); err != nil {
		t.Fatalf("ConvertTo: %v", err)
	}
	assertSameFields(t, src, hub)
	if hub.Spec.Analysis == nil || hub.Spec.Analysis.Scoring == nil || *hub.Spec.Analysis.Scoring.PassScore != 85 ||
		hub.Spec.Analysis.Templates[0].Weight == nil || *hub.Spec.Analysis.Templates[0].Weight != 4 ||
		!hub.Spec.Analysis.Templates[1].Critical {
		t.Fatalf("hub lost scoring spec fields: %+v", hub.Spec.Analysis)
	}
	if hub.Spec.BlueGreen.PostPromotionAnalysis.Scoring == nil ||
		hub.Spec.BlueGreen.PrePromotionAnalysis.Scoring.InconclusivePolicy != rolloutv1beta1.InconclusivePolicyCountAsZero {
		t.Fatalf("hub lost blue-green scoring: %+v", hub.Spec.BlueGreen)
	}
	if st := hub.Status.LastAnalysisScore; st == nil || st.Score != "80" || st.Verdict != rolloutv1beta1.ScoreVerdictMarginal || len(st.Metrics) != 2 || !st.Metrics[1].Critical {
		t.Fatalf("hub lost lastAnalysisScore: %+v", st)
	}
	back := &CanaryRollout{}
	if err := back.ConvertFrom(hub); err != nil {
		t.Fatalf("ConvertFrom: %v", err)
	}
	assertSameFields(t, src, back)
	if got := snapshot(t, src); got != before {
		t.Fatal("source mutated by conversion")
	}
	hub.Status.LastAnalysisScore.Metrics[0].Name = "changed"
	hub.Spec.Analysis.Scoring.InconclusivePolicy = rolloutv1beta1.InconclusivePolicyExclude
	if got := snapshot(t, src); got != before {
		t.Fatal("mutating converted hub changed the source object")
	}
}
