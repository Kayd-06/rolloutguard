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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/webhook/conversion"
	"sigs.k8s.io/yaml"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
)

func celScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := rolloutv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1alpha1 scheme: %v", err)
	}
	if err := rolloutv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("add v1beta1 scheme: %v", err)
	}
	return scheme
}

func startCELEnv(t *testing.T) (client.Client, dynamic.Interface) {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		if binDir := detectLocalEnvtestAssets(); binDir != "" {
			env.BinaryAssetsDirectory = binDir
		}
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	scheme := celScheme(t)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("create dynamic client: %v", err)
	}
	return c, dyn
}

func baseRollout(name string) *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: name + "-deploy"},
			CanaryImage: "app:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 20}, {SetWeight: 100}},
		},
	}
}

// TestCRDCELValidationWithoutWebhooks proves the kube-apiserver enforces the CEL rules natively
// when no admission webhook is installed or running.
func TestCRDCELValidationWithoutWebhooks(t *testing.T) {
	c, dyn := startCELEnv(t)
	ctx := context.Background()

	crds := dyn.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})
	for _, name := range []string{"canaryrollouts.rollout.kayd.dev", "metrictemplates.rollout.kayd.dev"} {
		crd, err := crds.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get CRD %s: %v", name, err)
		}
		strategy, _, _ := unstructured.NestedString(crd.Object, "spec", "conversion", "strategy")
		if strategy != "" && strategy != "None" {
			t.Fatalf("CRD %s conversion strategy = %q, want None by default", name, strategy)
		}
		versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
		stored := map[string]bool{}
		for _, v := range versions {
			vm := v.(map[string]any)
			if served, _ := vm["served"].(bool); !served {
				t.Fatalf("CRD %s version %v is not served", name, vm["name"])
			}
			stored[vm["name"].(string)] = vm["storage"].(bool)
		}
		if len(stored) != 2 || stored["v1alpha1"] || !stored["v1beta1"] {
			t.Fatalf("CRD %s versions/storage = %v, want v1alpha1 served and v1beta1 storage", name, stored)
		}
	}

	expectRejected := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil {
			t.Fatalf("expected rejection containing %q, got nil", want)
		}
		if !apierrors.IsInvalid(err) {
			t.Fatalf("expected Invalid error containing %q, got: %v", want, err)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error containing %q, got: %v", want, err)
		}
	}

	t.Run("valid objects are accepted", func(t *testing.T) {
		ok := baseRollout("cel-valid")
		ok.Spec.TrafficRouting = &rolloutv1alpha1.TrafficRoutingSpec{
			HTTPRouteRef:  &rolloutv1alpha1.HTTPRouteRef{Name: "cel-valid-route"},
			HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{HeaderName: "X-Canary", HeaderValue: "always"},
			Mirror:        &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true},
		}
		ok.Spec.Notifications = &rolloutv1alpha1.NotificationsSpec{Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{
			{Name: "a", URL: "https://hooks.example.com/a"},
			{Name: "b", URL: "http://hooks.example.com/b"},
		}}
		if err := c.Create(ctx, ok); err != nil {
			t.Fatalf("create valid CanaryRollout: %v", err)
		}
		// A disabled mirror without httpRouteRef is allowed (replica-ratio mode).
		disabled := baseRollout("cel-mirror-disabled")
		disabled.Spec.TrafficRouting = &rolloutv1alpha1.TrafficRoutingSpec{Mirror: &rolloutv1alpha1.TrafficMirrorSpec{Enabled: false}}
		if err := c.Create(ctx, disabled); err != nil {
			t.Fatalf("create CanaryRollout with disabled mirror: %v", err)
		}
		for _, mt := range []*rolloutv1alpha1.MetricTemplate{
			{ObjectMeta: metav1.ObjectMeta{Name: "cel-prom", Namespace: "default"}, Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderPrometheus, Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{Address: "http://prom:9090", Query: "up"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "cel-http", Namespace: "default"}, Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderHTTP, HTTP: &rolloutv1alpha1.HTTPProviderSpec{URL: "http://svc/healthz"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "cel-job", Namespace: "default"}, Spec: rolloutv1alpha1.MetricTemplateSpec{
				Provider: rolloutv1alpha1.MetricProviderJob, Job: &rolloutv1alpha1.JobMetricSpec{Image: "smoke:latest"}}},
		} {
			if err := c.Create(ctx, mt); err != nil {
				t.Fatalf("create valid MetricTemplate %s: %v", mt.Name, err)
			}
		}
	})

	t.Run("targetRef is immutable", func(t *testing.T) {
		cr := baseRollout("cel-immutable")
		if err := c.Create(ctx, cr); err != nil {
			t.Fatalf("create: %v", err)
		}
		var cur rolloutv1alpha1.CanaryRollout
		if err := c.Get(ctx, client.ObjectKeyFromObject(cr), &cur); err != nil {
			t.Fatalf("get: %v", err)
		}
		// Updating other spec fields while keeping targetRef is allowed.
		cur.Spec.CanaryImage = "app:v3"
		if err := c.Update(ctx, &cur); err != nil {
			t.Fatalf("update canaryImage with unchanged targetRef: %v", err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(cr), &cur); err != nil {
			t.Fatalf("get: %v", err)
		}
		cur.Spec.TargetRef.Name = "other-deploy"
		expectRejected(t, c.Update(ctx, &cur), "targetRef is immutable once created")

		if err := c.Get(ctx, client.ObjectKeyFromObject(cr), &cur); err != nil {
			t.Fatalf("get: %v", err)
		}
		cur.Spec.TargetRef.ContainerName = "sidecar"
		expectRejected(t, c.Update(ctx, &cur), "targetRef is immutable once created")

		// The same rule applies when writing through v1beta1.
		beta := &rolloutv1beta1.CanaryRollout{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(cr), beta); err != nil {
			t.Fatalf("get v1beta1: %v", err)
		}
		beta.Spec.TargetRef.Name = "another-deploy"
		expectRejected(t, c.Update(ctx, beta), "targetRef is immutable once created")
	})

	t.Run("headerRouting requires httpRouteRef", func(t *testing.T) {
		cr := baseRollout("cel-header")
		cr.Spec.TrafficRouting = &rolloutv1alpha1.TrafficRoutingSpec{
			HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{HeaderName: "X-Canary", HeaderValue: "always"},
		}
		expectRejected(t, c.Create(ctx, cr), "headerRouting requires httpRouteRef")
	})

	t.Run("mirror.enabled requires httpRouteRef", func(t *testing.T) {
		cr := baseRollout("cel-mirror")
		cr.Spec.TrafficRouting = &rolloutv1alpha1.TrafficRoutingSpec{Mirror: &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true}}
		expectRejected(t, c.Create(ctx, cr), "mirror requires httpRouteRef")
	})

	t.Run("webhook url scheme", func(t *testing.T) {
		for i, bad := range []string{"ftp://hooks.example.com/x", "hooks.example.com/x", "HTTP://hooks.example.com"} {
			cr := baseRollout(fmt.Sprintf("cel-url-%d", i))
			cr.Spec.Notifications = &rolloutv1alpha1.NotificationsSpec{Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{{Name: "bad", URL: bad}}}
			expectRejected(t, c.Create(ctx, cr), "webhook url must start with http:// or https://")
		}
	})

	t.Run("MetricTemplate provider requirements", func(t *testing.T) {
		cases := []struct {
			name string
			spec rolloutv1alpha1.MetricTemplateSpec
			want string
		}{
			{"cel-prom-missing", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus}, "prometheus.query is required"},
			{"cel-prom-empty-query", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus,
				Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{Address: "http://prom:9090"}}, "spec.prometheus.query"},
			{"cel-http-missing", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderHTTP}, "http.url is required"},
			{"cel-job-missing", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderJob}, "job.image is required"},
			{"cel-job-wrong-block", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderJob,
				HTTP: &rolloutv1alpha1.HTTPProviderSpec{URL: "http://svc"}}, "job.image is required"},
		}
		for _, tc := range cases {
			mt := &rolloutv1alpha1.MetricTemplate{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: "default"}, Spec: tc.spec}
			expectRejected(t, c.Create(ctx, mt), tc.want)
		}
	})

	t.Run("MetricTemplate statistical validation and defaults", func(t *testing.T) {
		statisticalCELTests(t, c, ctx, expectRejected)
	})
}

func statisticalCELTests(t *testing.T, c client.Client, ctx context.Context, expectRejected func(t *testing.T, err error, want string)) {
	t.Helper()
	prom := func(baseline string) *rolloutv1alpha1.PrometheusProviderSpec {
		return &rolloutv1alpha1.PrometheusProviderSpec{Address: "http://prom:9090", Query: "canary", BaselineQuery: baseline}
	}
	rejected := []struct {
		name string
		spec rolloutv1alpha1.MetricTemplateSpec
		want string
	}{
		{"cel-stat-no-baseline", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: prom(""), Statistical: &rolloutv1alpha1.StatisticalConfig{}}, "statistical requires provider prometheus"},
		{"cel-stat-http", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderHTTP,
			HTTP: &rolloutv1alpha1.HTTPProviderSpec{URL: "http://svc"}, Statistical: &rolloutv1alpha1.StatisticalConfig{}}, "statistical requires provider prometheus"},
		{"cel-stat-alpha-high", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: prom("stable"), Statistical: &rolloutv1alpha1.StatisticalConfig{Alpha: strPtrCEL("0.6")}}, "alpha must be in (0, 0.5]"},
		{"cel-stat-alpha-zero", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: prom("stable"), Statistical: &rolloutv1alpha1.StatisticalConfig{Alpha: strPtrCEL("0")}}, "alpha must be in (0, 0.5]"},
		{"cel-stat-minsamples", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: prom("stable"), Statistical: &rolloutv1alpha1.StatisticalConfig{MinSamples: 1}}, "minSamples"},
		{"cel-stat-effect-negative", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: prom("stable"), Statistical: &rolloutv1alpha1.StatisticalConfig{MinEffectSize: strPtrCEL("-0.1")}}, "minEffectSize"},
		{"cel-stat-bad-method", rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: prom("stable"), Statistical: &rolloutv1alpha1.StatisticalConfig{Method: "anova"}}, "method"},
	}
	for _, tc := range rejected {
		mt := &rolloutv1alpha1.MetricTemplate{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: "default"}, Spec: tc.spec}
		expectRejected(t, c.Create(ctx, mt), tc.want)
	}

	valid := &rolloutv1alpha1.MetricTemplate{ObjectMeta: metav1.ObjectMeta{Name: "cel-stat-valid", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: prom("stable"), Statistical: &rolloutv1alpha1.StatisticalConfig{Alpha: strPtrCEL("0.05")}}}
	if err := c.Create(ctx, valid); err != nil {
		t.Fatalf("create valid statistical MetricTemplate: %v", err)
	}
	var got rolloutv1alpha1.MetricTemplate
	if err := c.Get(ctx, client.ObjectKeyFromObject(valid), &got); err != nil {
		t.Fatalf("get statistical MetricTemplate: %v", err)
	}
	st := got.Spec.Statistical
	if st == nil || st.Method != rolloutv1alpha1.StatisticalMethodMannWhitneyU || st.Direction != rolloutv1alpha1.StatisticalDirectionLowerIsBetter ||
		st.MinSamples != 10 || st.RangeWindow != "5m" || st.RangeStep != "15s" || st.MinEffectSize == nil || *st.MinEffectSize != "0" {
		t.Fatalf("CRD defaults not applied to statistical config: %+v", st)
	}

	beta := &rolloutv1beta1.MetricTemplate{ObjectMeta: metav1.ObjectMeta{Name: "cel-stat-beta-no-baseline", Namespace: "default"},
		Spec: rolloutv1beta1.MetricTemplateSpec{Provider: rolloutv1beta1.MetricProviderPrometheus,
			Prometheus:  &rolloutv1beta1.PrometheusProviderSpec{Address: "http://prom:9090", Query: "canary"},
			Statistical: &rolloutv1beta1.StatisticalConfig{}}}
	expectRejected(t, c.Create(ctx, beta), "statistical requires provider prometheus")
}

func stripTypeMeta(t *testing.T, obj client.Object) map[string]any {
	t.Helper()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatalf("to unstructured: %v", err)
	}
	delete(u, "apiVersion")
	delete(u, "kind")
	if md, ok := u["metadata"].(map[string]any); ok {
		delete(md, "managedFields")
	}
	return u
}

func assertObjectsEqual(t *testing.T, label string, want, got client.Object) {
	t.Helper()
	w, _ := json.Marshal(stripTypeMeta(t, want))
	g, _ := json.Marshal(stripTypeMeta(t, got))
	if !bytes.Equal(w, g) {
		t.Fatalf("%s: objects differ\nwant: %s\ngot:  %s", label, w, g)
	}
}

// TestMultiVersionRoundTripThroughAPIServer writes and reads both versions through the real
// envtest kube-apiserver with the default conversion strategy None (no conversion webhook).
func TestMultiVersionRoundTripThroughAPIServer(t *testing.T) {
	c, dyn := startCELEnv(t)
	ctx := context.Background()

	alpha := baseRollout("mv-rollout")
	alpha.Spec.Steps = []rolloutv1alpha1.CanaryStep{
		{SetWeight: 0, Pause: &metav1.Duration{Duration: 30 * time.Second}, ManualGate: true},
		{SetWeight: 50},
		{SetWeight: 100},
	}
	pct := int32(25)
	limit := int32(5)
	timeout := int32(7)
	alpha.Spec.TrafficRouting = &rolloutv1alpha1.TrafficRoutingSpec{
		HTTPRouteRef:  &rolloutv1alpha1.HTTPRouteRef{Name: "mv-route", Namespace: "default"},
		Mirror:        &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true, Percent: &pct},
		HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{HeaderName: "X-Canary", HeaderValue: "yes", MatchType: rolloutv1alpha1.HeaderMatchExact},
	}
	alpha.Spec.Analysis = &rolloutv1alpha1.AnalysisSpec{Templates: []rolloutv1alpha1.MetricTemplateRef{{Name: "mv-template"}}, FailureLimit: 2, InconclusiveLimit: 3}
	alpha.Spec.Notifications = &rolloutv1alpha1.NotificationsSpec{Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{{
		Name: "ops", URL: "https://hooks.example.com/rg", SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "sig", Key: "k"},
		Events: []rolloutv1alpha1.NotificationEvent{rolloutv1alpha1.EventRolloutCompleted}, TimeoutSeconds: &timeout,
	}}}
	alpha.Spec.RevisionHistoryLimit = &limit
	if err := c.Create(ctx, alpha); err != nil {
		t.Fatalf("create v1alpha1 CanaryRollout: %v", err)
	}

	key := client.ObjectKeyFromObject(alpha)
	var storedAlpha rolloutv1alpha1.CanaryRollout
	if err := c.Get(ctx, key, &storedAlpha); err != nil {
		t.Fatalf("get v1alpha1: %v", err)
	}
	beta := &rolloutv1beta1.CanaryRollout{}
	if err := c.Get(ctx, key, beta); err != nil {
		t.Fatalf("get v1beta1: %v", err)
	}
	betaRaw, err := dyn.Resource(schema.GroupVersionResource{Group: "rollout.kayd.dev", Version: "v1beta1", Resource: "canaryrollouts"}).
		Namespace("default").Get(ctx, alpha.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("raw get v1beta1: %v", err)
	}
	if betaRaw.GetAPIVersion() != "rollout.kayd.dev/v1beta1" {
		t.Fatalf("v1beta1 read apiVersion = %q", betaRaw.GetAPIVersion())
	}
	assertObjectsEqual(t, "v1alpha1 create -> v1beta1 read", &storedAlpha, beta)

	// Update status through v1beta1 and read it back through v1alpha1.
	now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	beta.Status.Phase = rolloutv1beta1.PhaseAnalyzing
	beta.Status.CurrentWeight = 50
	beta.Status.WaitingForApproval = true
	beta.Status.History = []rolloutv1beta1.RolloutHistoryEntry{{
		Revision: 1, Image: "app:v2", PreviousImage: "app:v1", Outcome: rolloutv1beta1.OutcomeCompleted, FinishedAt: now,
	}}
	if err := c.Status().Update(ctx, beta); err != nil {
		t.Fatalf("update status via v1beta1: %v", err)
	}
	var alphaAfter rolloutv1alpha1.CanaryRollout
	if err := c.Get(ctx, key, &alphaAfter); err != nil {
		t.Fatalf("get v1alpha1 after status update: %v", err)
	}
	if alphaAfter.Status.Phase != rolloutv1alpha1.PhaseAnalyzing || !alphaAfter.Status.WaitingForApproval ||
		len(alphaAfter.Status.History) != 1 || alphaAfter.Status.History[0].Outcome != rolloutv1alpha1.OutcomeCompleted {
		t.Fatalf("status written via v1beta1 not visible via v1alpha1: %+v", alphaAfter.Status)
	}

	// Update spec through v1beta1 and read it back through v1alpha1.
	beta.Spec.CanaryImage = "app:v3"
	if err := c.Update(ctx, beta); err != nil {
		t.Fatalf("update spec via v1beta1: %v", err)
	}
	if err := c.Get(ctx, key, &alphaAfter); err != nil {
		t.Fatalf("get v1alpha1 after spec update: %v", err)
	}
	if alphaAfter.Spec.CanaryImage != "app:v3" {
		t.Fatalf("spec written via v1beta1 not visible via v1alpha1: %q", alphaAfter.Spec.CanaryImage)
	}
	betaAfter := &rolloutv1beta1.CanaryRollout{}
	if err := c.Get(ctx, key, betaAfter); err != nil {
		t.Fatalf("get v1beta1: %v", err)
	}
	assertObjectsEqual(t, "v1beta1 update -> v1alpha1 read", betaAfter, &alphaAfter)

	// Create through v1beta1 and read through v1alpha1.
	betaCreated := &rolloutv1beta1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: "mv-beta-created", Namespace: "default"},
		Spec: rolloutv1beta1.CanaryRolloutSpec{
			TargetRef:   rolloutv1beta1.TargetDeploymentRef{Name: "beta-deploy"},
			CanaryImage: "beta:v1",
			Steps:       []rolloutv1beta1.CanaryStep{{SetWeight: 100, ManualGate: true}},
		},
	}
	if err := c.Create(ctx, betaCreated); err != nil {
		t.Fatalf("create v1beta1 CanaryRollout: %v", err)
	}
	var alphaRead rolloutv1alpha1.CanaryRollout
	if err := c.Get(ctx, client.ObjectKeyFromObject(betaCreated), &alphaRead); err != nil {
		t.Fatalf("read v1beta1-created object as v1alpha1: %v", err)
	}
	if !alphaRead.Spec.Steps[0].ManualGate || alphaRead.Spec.TargetRef.Name != "beta-deploy" {
		t.Fatalf("unexpected v1alpha1 read of v1beta1-created object: steps=%+v", alphaRead.Spec.Steps)
	}

	// MetricTemplate across versions.
	backoff := int32(2)
	mtBeta := &rolloutv1beta1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "mv-job", Namespace: "default"},
		Spec: rolloutv1beta1.MetricTemplateSpec{
			Provider: rolloutv1beta1.MetricProviderJob,
			Job: &rolloutv1beta1.JobMetricSpec{
				Image: "smoke:v1", Args: []string{"{{.Namespace}}"},
				Env: []rolloutv1beta1.JobEnvVar{{Name: "STEP", Value: "{{.StepIndex}}"}}, BackoffLimit: &backoff,
			},
			Interval: &metav1.Duration{Duration: 10 * time.Second},
		},
	}
	if err := c.Create(ctx, mtBeta); err != nil {
		t.Fatalf("create v1beta1 MetricTemplate: %v", err)
	}
	var mtAlpha rolloutv1alpha1.MetricTemplate
	if err := c.Get(ctx, client.ObjectKeyFromObject(mtBeta), &mtAlpha); err != nil {
		t.Fatalf("get MetricTemplate as v1alpha1: %v", err)
	}
	var mtBetaRead rolloutv1beta1.MetricTemplate
	if err := c.Get(ctx, client.ObjectKeyFromObject(mtBeta), &mtBetaRead); err != nil {
		t.Fatalf("get MetricTemplate as v1beta1: %v", err)
	}
	assertObjectsEqual(t, "MetricTemplate v1beta1 create -> v1alpha1 read", &mtBetaRead, &mtAlpha)

	promAlpha := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "mv-prom", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderPrometheus,
			Prometheus: &rolloutv1alpha1.PrometheusProviderSpec{
				Address: "http://prom:9090", Query: "canary", BaselineQuery: "stable",
			},
			SuccessCondition: &rolloutv1alpha1.SuccessConditionSpec{MaxDelta: strPtrCEL("0.02"), MaxRatio: strPtrCEL("1.5")},
			Statistical: &rolloutv1alpha1.StatisticalConfig{
				Method: rolloutv1alpha1.StatisticalMethodWelchT, Direction: rolloutv1alpha1.StatisticalDirectionHigherIsBetter,
				Alpha: strPtrCEL("0.01"), MinSamples: 15, MinEffectSize: strPtrCEL("0.2"), RangeWindow: "10m", RangeStep: "30s",
			},
		},
	}
	if err := c.Create(ctx, promAlpha); err != nil {
		t.Fatalf("create v1alpha1 MetricTemplate: %v", err)
	}
	var promAlphaRead rolloutv1alpha1.MetricTemplate
	if err := c.Get(ctx, client.ObjectKeyFromObject(promAlpha), &promAlphaRead); err != nil {
		t.Fatalf("get prom as v1alpha1: %v", err)
	}
	var promBeta rolloutv1beta1.MetricTemplate
	if err := c.Get(ctx, client.ObjectKeyFromObject(promAlpha), &promBeta); err != nil {
		t.Fatalf("get prom as v1beta1: %v", err)
	}
	assertObjectsEqual(t, "MetricTemplate v1alpha1 create -> v1beta1 read", &promAlphaRead, &promBeta)

	// Listing through each version returns both objects.
	rollouts := dyn.Resource(schema.GroupVersionResource{Group: "rollout.kayd.dev", Version: "v1beta1", Resource: "canaryrollouts"})
	list, err := rollouts.Namespace("default").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list v1beta1: %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("v1beta1 list returned %d items, want 2", len(list.Items))
	}
	if err := c.Patch(ctx, &alphaAfter, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"paused":true}}`))); err != nil {
		t.Fatalf("merge patch via v1alpha1: %v", err)
	}
}

func strPtrCEL(s string) *string { return &s }

// TestLiveTLSConversionWebhook sends real apiextensions.k8s.io/v1 ConversionReview requests over
// HTTPS to conversion.NewWebhookHandler and verifies lossless v1alpha1 <-> v1beta1 conversion.
func TestLiveTLSConversionWebhook(t *testing.T) {
	scheme := celScheme(t)
	srv := httptest.NewTLSServer(conversion.NewWebhookHandler(scheme, conversion.NewRegistry()))
	defer srv.Close()
	httpClient := srv.Client()
	if !strings.HasPrefix(srv.URL, "https://") {
		t.Fatalf("conversion webhook test server is not TLS: %s", srv.URL)
	}

	convert := func(t *testing.T, desired string, objs ...runtime.Object) [][]byte {
		t.Helper()
		review := apiextensionsv1.ConversionReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "ConversionReview"},
			Request:  &apiextensionsv1.ConversionRequest{UID: "req-1", DesiredAPIVersion: desired},
		}
		for _, o := range objs {
			raw, err := json.Marshal(o)
			if err != nil {
				t.Fatalf("marshal source: %v", err)
			}
			review.Request.Objects = append(review.Request.Objects, runtime.RawExtension{Raw: raw})
		}
		body, err := json.Marshal(review)
		if err != nil {
			t.Fatalf("marshal review: %v", err)
		}
		resp, err := httpClient.Post(srv.URL+"/convert", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("post conversion review: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("conversion webhook status %d: %s", resp.StatusCode, respBody)
		}
		var out apiextensionsv1.ConversionReview
		if err := json.Unmarshal(respBody, &out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if out.Response == nil {
			t.Fatalf("conversion response missing: %s", respBody)
		}
		if out.Response.UID != "req-1" {
			t.Fatalf("response UID = %q, want req-1", out.Response.UID)
		}
		if out.Response.Result.Status != metav1.StatusSuccess {
			t.Fatalf("conversion failed: %s", out.Response.Result.Message)
		}
		if len(out.Response.ConvertedObjects) != len(objs) {
			t.Fatalf("got %d converted objects, want %d", len(out.Response.ConvertedObjects), len(objs))
		}
		raws := make([][]byte, 0, len(objs))
		for _, o := range out.Response.ConvertedObjects {
			raws = append(raws, o.Raw)
		}
		return raws
	}

	alpha := baseRollout("tls-rollout")
	alpha.APIVersion, alpha.Kind = "rollout.kayd.dev/v1alpha1", "CanaryRollout"
	alpha.Spec.Steps[0].ManualGate = true
	p := int32(40)
	alpha.Spec.TrafficRouting = &rolloutv1alpha1.TrafficRoutingSpec{
		HTTPRouteRef:  &rolloutv1alpha1.HTTPRouteRef{Name: "tls-route"},
		Mirror:        &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true, Percent: &p},
		HeaderRouting: &rolloutv1alpha1.HeaderRoutingSpec{HeaderName: "X-Canary", HeaderValue: "on"},
	}
	alpha.Spec.Notifications = &rolloutv1alpha1.NotificationsSpec{Webhooks: []rolloutv1alpha1.WebhookNotificationSpec{{
		Name: "ops", URL: "https://hooks.example.com", SecretRef: &rolloutv1alpha1.WebhookSecretRef{Name: "s", Key: "k"},
	}}}
	alpha.Status.WaitingForApproval = true
	alpha.Status.History = []rolloutv1alpha1.RolloutHistoryEntry{{Revision: 1, Image: "app:v2", Outcome: rolloutv1alpha1.OutcomeAborted, FinishedAt: metav1.Now()}}

	mt := &rolloutv1alpha1.MetricTemplate{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rollout.kayd.dev/v1alpha1", Kind: "MetricTemplate"},
		ObjectMeta: metav1.ObjectMeta{Name: "tls-job", Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderJob,
			Job:      &rolloutv1alpha1.JobMetricSpec{Image: "smoke:v1", Env: []rolloutv1alpha1.JobEnvVar{{Name: "A", Value: "b"}}},
		},
	}

	// v1alpha1 -> v1beta1
	betaRaws := convert(t, "rollout.kayd.dev/v1beta1", alpha)
	var beta rolloutv1beta1.CanaryRollout
	if err := json.Unmarshal(betaRaws[0], &beta); err != nil {
		t.Fatalf("decode converted v1beta1: %v", err)
	}
	if beta.APIVersion != "rollout.kayd.dev/v1beta1" || beta.Kind != "CanaryRollout" {
		t.Fatalf("converted TypeMeta = %s %s", beta.APIVersion, beta.Kind)
	}
	assertObjectsEqual(t, "webhook v1alpha1 -> v1beta1 CanaryRollout", alpha, &beta)

	// v1beta1 -> v1alpha1
	alphaRaws := convert(t, "rollout.kayd.dev/v1alpha1", &beta)
	var alphaBack rolloutv1alpha1.CanaryRollout
	if err := json.Unmarshal(alphaRaws[0], &alphaBack); err != nil {
		t.Fatalf("decode converted v1alpha1: %v", err)
	}
	if alphaBack.APIVersion != "rollout.kayd.dev/v1alpha1" || alphaBack.Kind != "CanaryRollout" {
		t.Fatalf("converted TypeMeta = %s %s", alphaBack.APIVersion, alphaBack.Kind)
	}
	assertObjectsEqual(t, "webhook v1beta1 -> v1alpha1 CanaryRollout", alpha, &alphaBack)

	mtBetaRaws := convert(t, "rollout.kayd.dev/v1beta1", mt)
	var mtBeta rolloutv1beta1.MetricTemplate
	if err := json.Unmarshal(mtBetaRaws[0], &mtBeta); err != nil {
		t.Fatalf("decode converted MetricTemplate: %v", err)
	}
	if mtBeta.APIVersion != "rollout.kayd.dev/v1beta1" {
		t.Fatalf("converted MetricTemplate apiVersion = %q", mtBeta.APIVersion)
	}
	assertObjectsEqual(t, "webhook v1alpha1 -> v1beta1 MetricTemplate", mt, &mtBeta)

	mtAlphaRaws := convert(t, "rollout.kayd.dev/v1alpha1", &mtBeta)
	var mtAlpha rolloutv1alpha1.MetricTemplate
	if err := json.Unmarshal(mtAlphaRaws[0], &mtAlpha); err != nil {
		t.Fatalf("decode converted MetricTemplate: %v", err)
	}
	if mtAlpha.APIVersion != "rollout.kayd.dev/v1alpha1" {
		t.Fatalf("converted MetricTemplate apiVersion = %q", mtAlpha.APIVersion)
	}
	assertObjectsEqual(t, "webhook v1beta1 -> v1alpha1 MetricTemplate", mt, &mtAlpha)
}

// TestConversionWebhookPatches checks the optional CRD patches enable strategy=Webhook on /convert.
func TestConversionWebhookPatches(t *testing.T) {
	for _, f := range []string{"webhook_in_canaryrollouts.yaml", "webhook_in_metrictemplates.yaml"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "patches", f))
		if err != nil {
			t.Fatalf("read patch %s: %v", f, err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(data, &crd); err != nil {
			t.Fatalf("parse patch %s: %v", f, err)
		}
		if crd.Spec.Conversion == nil || crd.Spec.Conversion.Strategy != apiextensionsv1.WebhookConverter {
			t.Fatalf("patch %s does not set conversion strategy Webhook", f)
		}
		if crd.Spec.Conversion.Webhook == nil || crd.Spec.Conversion.Webhook.ClientConfig == nil ||
			crd.Spec.Conversion.Webhook.ClientConfig.Service == nil ||
			crd.Spec.Conversion.Webhook.ClientConfig.Service.Path == nil ||
			*crd.Spec.Conversion.Webhook.ClientConfig.Service.Path != "/convert" {
			t.Fatalf("patch %s does not point the conversion webhook at /convert", f)
		}
	}
	for _, f := range []string{"cainjection_in_canaryrollouts.yaml", "cainjection_in_metrictemplates.yaml"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "patches", f))
		if err != nil {
			t.Fatalf("read patch %s: %v", f, err)
		}
		if !strings.Contains(string(data), "cert-manager.io/inject-ca-from") {
			t.Fatalf("patch %s missing cert-manager CA injection annotation", f)
		}
	}
}
