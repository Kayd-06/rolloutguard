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
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
)

func createJobTemplate(t *testing.T, c client.Client, name string) {
	t.Helper()
	tmpl := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderJob,
			Job: &rolloutv1alpha1.JobMetricSpec{
				Image: "busybox:1.36",
				Args:  []string{"sh", "-c", "echo smoke {{.Rollout}} {{.CanaryService}} step {{.StepIndex}}"},
			},
		},
	}
	if err := c.Create(context.Background(), tmpl); err != nil {
		t.Fatalf("create MetricTemplate %s: %v", name, err)
	}
}

func mirroredRollout(name, target, route, tmpl string) *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: target},
			CanaryImage: "nginx:1.26",
			Steps: []rolloutv1alpha1.CanaryStep{
				{SetWeight: 0, ManualGate: true},
				{SetWeight: 100},
			},
			TrafficRouting: &rolloutv1alpha1.TrafficRoutingSpec{
				HTTPRouteRef: &rolloutv1alpha1.HTTPRouteRef{Name: route},
				Mirror:       &rolloutv1alpha1.TrafficMirrorSpec{Enabled: true},
			},
			Analysis: &rolloutv1alpha1.AnalysisSpec{
				Templates:         []rolloutv1alpha1.MetricTemplateRef{{Name: tmpl}},
				FailureLimit:      1,
				InconclusiveLimit: 1,
			},
		},
	}
}

func routeMirrorCount(route *gatewayv1.HTTPRoute, canarySvc string) int {
	n := 0
	for i := range route.Spec.Rules {
		for k := range route.Spec.Rules[i].Filters {
			f := &route.Spec.Rules[i].Filters[k]
			if f.Type == gatewayv1.HTTPRouteFilterRequestMirror && f.RequestMirror != nil &&
				string(f.RequestMirror.BackendRef.Name) == canarySvc {
				n++
			}
		}
	}
	return n
}

func jobsForRollout(t *testing.T, c client.Client, rollout string) []batchv1.Job {
	t.Helper()
	var list batchv1.JobList
	if err := c.List(context.Background(), &list, client.InNamespace("default"),
		client.MatchingLabels{analysis.JobRolloutLabelKey: rollout}); err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	return list.Items
}

func setJobStatus(t *testing.T, c client.Client, name string, mutate func(*batchv1.Job)) {
	t.Helper()
	var job batchv1.Job
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &job); err != nil {
		t.Fatalf("get job %s: %v", name, err)
	}
	mutate(&job)
	if err := c.Status().Update(context.Background(), &job); err != nil {
		t.Fatalf("update job %s status: %v", name, err)
	}
}

func fetchRollout(t *testing.T, c client.Client, name string) rolloutv1alpha1.CanaryRollout {
	t.Helper()
	var r rolloutv1alpha1.CanaryRollout
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &r); err != nil {
		t.Fatalf("get rollout %s: %v", name, err)
	}
	return r
}

func TestMirrorAndJobAnalysis_DarkLaunch_PendingThenSucceeded(t *testing.T) {
	c := startGatewayEnvTest(t)
	ctx := context.Background()

	createSampleDeployment(t, c, "mirror-app", "nginx:1.25", 2)
	createHTTPRoute(t, c, "mirror-route", "mirror-app", "mirror-rollout-canary")
	createJobTemplate(t, c, "mirror-smoke")
	if err := c.Create(ctx, mirroredRollout("mirror-rollout", "mirror-app", "mirror-route", "mirror-smoke")); err != nil {
		t.Fatalf("create rollout: %v", err)
	}

	// Job created and pending while the rollout sits at the 0% mirrored dark launch.
	var jobName string
	waitFor(t, 20*time.Second, "analysis Job created", func() (bool, error) {
		jobs := jobsForRollout(t, c, "mirror-rollout")
		if len(jobs) != 1 {
			return false, nil
		}
		jobName = jobs[0].Name
		return true, nil
	})
	job := jobsForRollout(t, c, "mirror-rollout")[0]
	if len(job.OwnerReferences) != 1 || job.OwnerReferences[0].Name != "mirror-rollout" || job.OwnerReferences[0].Kind != "CanaryRollout" {
		t.Fatalf("expected ownerRef to mirror-rollout, got %+v", job.OwnerReferences)
	}
	if job.Labels[analysis.JobStepLabelKey] != "0" || job.Labels[analysis.JobTemplateLabelKey] != "mirror-smoke" {
		t.Fatalf("unexpected job labels: %v", job.Labels)
	}

	// Simulate the Job running; pending must not burn failure/inconclusive limits.
	setJobStatus(t, c, jobName, func(j *batchv1.Job) { j.Status.Active = 1 })
	time.Sleep(600 * time.Millisecond)
	r := fetchRollout(t, c, "mirror-rollout")
	if r.Status.Phase != rolloutv1alpha1.PhaseAnalyzing || r.Status.CurrentStepIndex != 0 {
		t.Fatalf("expected rollout to stay analyzing at step 0 while Job pending, got phase=%s step=%d", r.Status.Phase, r.Status.CurrentStepIndex)
	}
	if r.Status.FailedChecks != 0 || r.Status.InconclusiveChecks != 0 {
		t.Fatalf("pending Job must not count as failure/inconclusive, got failed=%d inconclusive=%d", r.Status.FailedChecks, r.Status.InconclusiveChecks)
	}
	if n := len(jobsForRollout(t, c, "mirror-rollout")); n != 1 {
		t.Fatalf("expected exactly 1 Job while pending, got %d", n)
	}

	// Mirror attached on the primary rule, canary kept alive at 0%.
	var route gatewayv1.HTTPRoute
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "mirror-route"}, &route); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if routeMirrorCount(&route, "mirror-rollout-canary") != 1 {
		t.Fatalf("expected mirror filter during dark launch, rules=%+v", route.Spec.Rules)
	}
	if s, cn := getRouteWeights(t, c, "mirror-route"); s != 100 || cn != 0 {
		t.Fatalf("expected 100/0 split during dark launch, got %d/%d", s, cn)
	}
	var canary appsv1.Deployment
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: CanaryDeploymentName("mirror-rollout")}, &canary); err != nil {
		t.Fatalf("get canary: %v", err)
	}
	if canary.Spec.Replicas == nil || *canary.Spec.Replicas < 1 {
		t.Fatalf("expected canary replicas >= 1 during mirrored dark launch, got %v", canary.Spec.Replicas)
	}

	// Job succeeds -> analysis passes -> manual gate holds.
	setJobStatus(t, c, jobName, func(j *batchv1.Job) { j.Status.Active = 0; j.Status.Succeeded = 1 })
	waitFor(t, 20*time.Second, "waiting at manual gate after Job success", func() (bool, error) {
		r := fetchRollout(t, c, "mirror-rollout")
		return r.Status.WaitingForApproval && r.Status.CurrentStepIndex == 0, nil
	})

	r = fetchRollout(t, c, "mirror-rollout")
	if r.Annotations == nil {
		r.Annotations = map[string]string{}
	}
	r.Annotations[PromoteAnnotation] = PromoteModeStep
	if err := c.Update(ctx, &r); err != nil {
		t.Fatalf("promote: %v", err)
	}

	// Step 1 (100%) gets its own Job; mirror must be removed at full weight.
	var step1Job string
	waitFor(t, 20*time.Second, "step 1 analysis Job created", func() (bool, error) {
		for _, j := range jobsForRollout(t, c, "mirror-rollout") {
			if j.Labels[analysis.JobStepLabelKey] == "1" {
				step1Job = j.Name
				return true, nil
			}
		}
		return false, nil
	})
	if step1Job == jobName {
		t.Fatalf("expected a distinct Job for step 1")
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "mirror-route"}, &route); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if n := routeMirrorCount(&route, "mirror-rollout-canary"); n != 0 {
		t.Fatalf("expected mirror removed at 100%% weight, got %d", n)
	}
	setJobStatus(t, c, step1Job, func(j *batchv1.Job) { j.Status.Succeeded = 1 })

	waitFor(t, 20*time.Second, "rollout Succeeded", func() (bool, error) {
		return fetchRollout(t, c, "mirror-rollout").Status.Phase == rolloutv1alpha1.PhaseSucceeded, nil
	})
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "mirror-route"}, &route); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if n := routeMirrorCount(&route, "mirror-rollout-canary"); n != 0 {
		t.Fatalf("expected mirror cleaned up after Succeeded, got %d", n)
	}
	if s, cn := getRouteWeights(t, c, "mirror-route"); s != 100 || cn != 0 {
		t.Fatalf("expected 100/0 after Succeeded, got %d/%d", s, cn)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: CanaryDeploymentName("mirror-rollout")}, &canary); err != nil {
		t.Fatalf("get canary: %v", err)
	}
	if canary.Spec.Replicas == nil || *canary.Spec.Replicas != 0 {
		t.Fatalf("expected canary scaled to 0 after Succeeded, got %v", canary.Spec.Replicas)
	}
}

func TestMirrorAndJobAnalysis_JobFailureRollsBack(t *testing.T) {
	c := startGatewayEnvTest(t)
	ctx := context.Background()

	createSampleDeployment(t, c, "mirror-fail-app", "nginx:1.25", 2)
	createHTTPRoute(t, c, "mirror-fail-route", "mirror-fail-app", "mirror-fail-rollout-canary")
	createJobTemplate(t, c, "mirror-fail-smoke")
	if err := c.Create(ctx, mirroredRollout("mirror-fail-rollout", "mirror-fail-app", "mirror-fail-route", "mirror-fail-smoke")); err != nil {
		t.Fatalf("create rollout: %v", err)
	}

	var jobName string
	waitFor(t, 20*time.Second, "analysis Job created", func() (bool, error) {
		jobs := jobsForRollout(t, c, "mirror-fail-rollout")
		if len(jobs) != 1 {
			return false, nil
		}
		jobName = jobs[0].Name
		return true, nil
	})
	var route gatewayv1.HTTPRoute
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "mirror-fail-route"}, &route); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if routeMirrorCount(&route, "mirror-fail-rollout-canary") != 1 {
		t.Fatalf("expected mirror filter during dark launch")
	}

	setJobStatus(t, c, jobName, func(j *batchv1.Job) {
		now := metav1.Now()
		j.Status.StartTime = &now
		j.Status.Failed = 1
		j.Status.Conditions = append(j.Status.Conditions,
			batchv1.JobCondition{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"},
			batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"},
		)
	})

	waitFor(t, 20*time.Second, "rollout Degraded after Job failure", func() (bool, error) {
		return fetchRollout(t, c, "mirror-fail-rollout").Status.Phase == rolloutv1alpha1.PhaseDegraded, nil
	})
	r := fetchRollout(t, c, "mirror-fail-rollout")
	if r.Status.FailedChecks < 1 {
		t.Fatalf("expected failed Job to count as a failed check, got %d", r.Status.FailedChecks)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "mirror-fail-route"}, &route); err != nil {
		t.Fatalf("get route: %v", err)
	}
	if n := routeMirrorCount(&route, "mirror-fail-rollout-canary"); n != 0 {
		t.Fatalf("expected mirror cleaned up after rollback, got %d", n)
	}
	if s, cn := getRouteWeights(t, c, "mirror-fail-route"); s != 100 || cn != 0 {
		t.Fatalf("expected 100/0 after rollback, got %d/%d", s, cn)
	}
	var stable appsv1.Deployment
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "mirror-fail-app"}, &stable); err != nil {
		t.Fatalf("get stable: %v", err)
	}
	if stable.Spec.Template.Spec.Containers[0].Image != "nginx:1.25" {
		t.Fatalf("expected stable image unchanged after rollback, got %s", stable.Spec.Template.Spec.Containers[0].Image)
	}
	var canary appsv1.Deployment
	if err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: CanaryDeploymentName("mirror-fail-rollout")}, &canary); err != nil {
		t.Fatalf("get canary: %v", err)
	}
	if canary.Spec.Replicas == nil || *canary.Spec.Replicas != 0 {
		t.Fatalf("expected canary scaled to 0 after rollback, got %v", canary.Spec.Replicas)
	}
}
