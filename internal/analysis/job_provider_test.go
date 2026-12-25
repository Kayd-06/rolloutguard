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

package analysis

import (
	"context"
	"regexp"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

func jobTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	if err := rolloutv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

func jobRollout() *rolloutv1alpha1.CanaryRollout {
	return &rolloutv1alpha1.CanaryRollout{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "payments",
			Namespace:   "prod",
			UID:         "uid-payments",
			Annotations: map[string]string{RolloutStartedAtAnnotation: "2026-12-25T10:00:00Z"},
		},
		Spec: rolloutv1alpha1.CanaryRolloutSpec{
			TargetRef:   rolloutv1alpha1.TargetDeploymentRef{Name: "payments"},
			CanaryImage: "payments:v2",
			Steps:       []rolloutv1alpha1.CanaryStep{{SetWeight: 0}, {SetWeight: 100}},
			Analysis: &rolloutv1alpha1.AnalysisSpec{
				Templates:    []rolloutv1alpha1.MetricTemplateRef{{Name: "smoke"}},
				FailureLimit: 1,
			},
		},
	}
}

func jobTemplate() *rolloutv1alpha1.MetricTemplate {
	return &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "smoke", Namespace: "prod"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderJob,
			Job: &rolloutv1alpha1.JobMetricSpec{
				Image:   "curlimages/curl:8.0",
				Command: []string{"sh", "-c"},
				Args:    []string{"curl -sf http://{{.CanaryService}}.{{.Namespace}}.svc/healthz && echo {{.Rollout}} {{.StableService}} {{.CanaryImage}} {{.StepIndex}}"},
				Env: []rolloutv1alpha1.JobEnvVar{
					{Name: "TARGET", Value: "http://{{.CanaryService}}"},
				},
				ServiceAccountName: "smoke-runner",
			},
		},
	}
}

func listJobs(t *testing.T, c client.Client) []batchv1.Job {
	t.Helper()
	var list batchv1.JobList
	if err := c.List(context.Background(), &list, client.InNamespace("prod")); err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	return list.Items
}

func TestJobProvider_CreatePendingSucceedPass(t *testing.T) {
	ctx := context.Background()
	rollout := jobRollout()
	tmpl := jobTemplate()
	c := jobTestClient(t, rollout, tmpl)
	a := NewTemplateAnalyzer(c)

	res, err := a.Evaluate(ctx, rollout)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !res.Pending || res.Passed || res.Inconclusive {
		t.Fatalf("expected pending after Job creation, got %+v", res)
	}
	jobs := listJobs(t, c)
	if len(jobs) != 1 {
		t.Fatalf("expected 1 analysis Job, got %d", len(jobs))
	}
	job := jobs[0]
	if job.Name != JobName(rollout, tmpl) {
		t.Fatalf("unexpected job name %q", job.Name)
	}
	if len(job.OwnerReferences) != 1 || job.OwnerReferences[0].Kind != "CanaryRollout" ||
		job.OwnerReferences[0].Name != "payments" || job.OwnerReferences[0].UID != "uid-payments" ||
		job.OwnerReferences[0].Controller == nil || !*job.OwnerReferences[0].Controller {
		t.Fatalf("expected controller ownerRef to CanaryRollout, got %+v", job.OwnerReferences)
	}
	for k, want := range map[string]string{JobRolloutLabelKey: "payments", JobTemplateLabelKey: "smoke", JobStepLabelKey: "0"} {
		if job.Labels[k] != want {
			t.Fatalf("label %s: want %q got %q", k, want, job.Labels[k])
		}
	}
	ctr := job.Spec.Template.Spec.Containers[0]
	if ctr.Image != "curlimages/curl:8.0" {
		t.Fatalf("unexpected image %q", ctr.Image)
	}
	wantArg := "curl -sf http://payments-canary.prod.svc/healthz && echo payments payments payments:v2 0"
	if len(ctr.Args) != 1 || ctr.Args[0] != wantArg {
		t.Fatalf("args not rendered: got %v want %q", ctr.Args, wantArg)
	}
	if len(ctr.Env) != 1 || ctr.Env[0].Value != "http://payments-canary" {
		t.Fatalf("env not rendered: %+v", ctr.Env)
	}
	if job.Spec.Template.Spec.ServiceAccountName != "smoke-runner" {
		t.Fatalf("serviceAccountName not set")
	}
	if job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Fatalf("expected RestartPolicy Never")
	}
	if *job.Spec.BackoffLimit != 0 || *job.Spec.ActiveDeadlineSeconds != 120 || *job.Spec.TTLSecondsAfterFinished != 300 {
		t.Fatalf("unexpected defaults: backoff=%d deadline=%d ttl=%d", *job.Spec.BackoffLimit, *job.Spec.ActiveDeadlineSeconds, *job.Spec.TTLSecondsAfterFinished)
	}

	// Still running: pending, and no new Job is created.
	res, err = a.Evaluate(ctx, rollout)
	if err != nil || !res.Pending {
		t.Fatalf("expected pending while running, got %+v err=%v", res, err)
	}
	if n := len(listJobs(t, c)); n != 1 {
		t.Fatalf("expected still 1 Job, got %d", n)
	}

	job.Status.Active = 1
	if err := c.Status().Update(ctx, &job); err != nil {
		// fake client may not have status subresource; fall back to Update.
		if uerr := c.Status().Update(ctx, &job); uerr != nil {
			t.Fatalf("update job status: %v / %v", err, uerr)
		}
	}
	res, _ = a.Evaluate(ctx, rollout)
	if !res.Pending {
		t.Fatalf("expected pending while active, got %+v", res)
	}

	var cur batchv1.Job
	if err := c.Get(ctx, types.NamespacedName{Namespace: "prod", Name: job.Name}, &cur); err != nil {
		t.Fatalf("get job: %v", err)
	}
	cur.Status.Succeeded = 1
	if err := c.Status().Update(ctx, &cur); err != nil {
		t.Fatalf("update job: %v", err)
	}
	res, err = a.Evaluate(ctx, rollout)
	if err != nil || !res.Passed || res.Pending {
		t.Fatalf("expected pass after Job succeeded, got %+v err=%v", res, err)
	}
}

func TestJobProvider_FailedJobFails(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		status batchv1.JobStatus
	}{
		{"failed condition", batchv1.JobStatus{Failed: 1, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}}}},
		{"failed pods exceed backoffLimit", batchv1.JobStatus{Failed: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rollout := jobRollout()
			tmpl := jobTemplate()
			c := jobTestClient(t, rollout, tmpl)
			a := NewTemplateAnalyzer(c)
			if res, err := a.Evaluate(ctx, rollout); err != nil || !res.Pending {
				t.Fatalf("expected pending, got %+v err=%v", res, err)
			}
			var job batchv1.Job
			if err := c.Get(ctx, types.NamespacedName{Namespace: "prod", Name: JobName(rollout, tmpl)}, &job); err != nil {
				t.Fatalf("get job: %v", err)
			}
			job.Status = tc.status
			if err := c.Status().Update(ctx, &job); err != nil {
				t.Fatalf("update job: %v", err)
			}
			res, err := a.Evaluate(ctx, rollout)
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if res.Passed || res.Pending || res.Inconclusive {
				t.Fatalf("expected failure, got %+v", res)
			}
		})
	}
}

func TestJobProvider_RetryWithinBackoffIsPending(t *testing.T) {
	ctx := context.Background()
	rollout := jobRollout()
	tmpl := jobTemplate()
	backoff := int32(2)
	tmpl.Spec.Job.BackoffLimit = &backoff
	c := jobTestClient(t, rollout, tmpl)
	a := NewTemplateAnalyzer(c)
	if _, err := a.Evaluate(ctx, rollout); err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	var job batchv1.Job
	_ = c.Get(ctx, types.NamespacedName{Namespace: "prod", Name: JobName(rollout, tmpl)}, &job)
	if *job.Spec.BackoffLimit != 2 {
		t.Fatalf("expected backoffLimit 2, got %d", *job.Spec.BackoffLimit)
	}
	job.Status.Failed = 2
	if err := c.Status().Update(ctx, &job); err != nil {
		t.Fatalf("update: %v", err)
	}
	res, _ := a.Evaluate(ctx, rollout)
	if !res.Pending {
		t.Fatalf("expected pending while retries remain, got %+v", res)
	}
}

func TestJobName_DeterministicAcrossStepsAndCycles(t *testing.T) {
	rollout := jobRollout()
	tmpl := jobTemplate()
	base := JobName(rollout, tmpl)
	if again := JobName(rollout.DeepCopy(), tmpl); again != base {
		t.Fatalf("expected stable name, got %q vs %q", again, base)
	}
	dns := regexp.MustCompile("^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
	if !dns.MatchString(base) || len(base) > 63 {
		t.Fatalf("job name %q is not a valid DNS-1123 label", base)
	}

	next := rollout.DeepCopy()
	next.Status.CurrentStepIndex = 1
	if JobName(next, tmpl) == base {
		t.Fatalf("expected different Job name for next step")
	}

	cycle := rollout.DeepCopy()
	cycle.Annotations[RolloutStartedAtAnnotation] = "2026-12-26T10:00:00Z"
	if JobName(cycle, tmpl) == base {
		t.Fatalf("expected different Job name for a new rollout cycle")
	}

	other := &rolloutv1alpha1.MetricTemplate{ObjectMeta: metav1.ObjectMeta{Name: "load", Namespace: "prod"}}
	if JobName(rollout, other) == base {
		t.Fatalf("expected different Job name for a different template")
	}

	long := rollout.DeepCopy()
	long.Name = "a-very-long-rollout-name-that-keeps-going-and-going-0123456789"
	longTmpl := tmpl.DeepCopy()
	longTmpl.Name = "Another.Very_Long.Template-Name-That-Exceeds-Limits-xyz"
	n := JobName(long, longTmpl)
	if !dns.MatchString(n) || len(n) > 63 {
		t.Fatalf("long job name %q (len %d) is not a valid DNS-1123 label", n, len(n))
	}
}

func TestJobProvider_FailureWinsOverPending(t *testing.T) {
	ctx := context.Background()
	rollout := jobRollout()
	rollout.Spec.Analysis.Templates = []rolloutv1alpha1.MetricTemplateRef{{Name: "smoke"}, {Name: "bad-http"}}
	tmpl := jobTemplate()
	bad := &rolloutv1alpha1.MetricTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-http", Namespace: "prod"},
		Spec: rolloutv1alpha1.MetricTemplateSpec{
			Provider: rolloutv1alpha1.MetricProviderHTTP,
			HTTP:     &rolloutv1alpha1.HTTPProviderSpec{URL: "http://127.0.0.1:1/"},
		},
	}
	c := jobTestClient(t, rollout, tmpl, bad)
	res, err := NewTemplateAnalyzer(c).Evaluate(ctx, rollout)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Pending || res.Passed {
		t.Fatalf("expected failure to win over pending job, got %+v", res)
	}
}

func TestJobProvider_InvalidTemplateIsError(t *testing.T) {
	ctx := context.Background()
	rollout := jobRollout()
	tmpl := jobTemplate()
	tmpl.Spec.Job.Args = []string{"{{.DoesNotExist}}"}
	c := jobTestClient(t, rollout, tmpl)
	res, err := NewTemplateAnalyzer(c).Evaluate(ctx, rollout)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Passed || res.Pending {
		t.Fatalf("expected error failure for invalid template, got %+v", res)
	}
	if n := len(listJobs(t, c)); n != 0 {
		t.Fatalf("expected no Job created for invalid template, got %d", n)
	}
}
