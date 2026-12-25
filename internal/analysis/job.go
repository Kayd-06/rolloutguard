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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// JobRolloutLabelKey labels analysis Jobs with their owning CanaryRollout name.
	JobRolloutLabelKey = "rollout.kayd.dev/rollout"
	// JobTemplateLabelKey labels analysis Jobs with their MetricTemplate name.
	JobTemplateLabelKey = "rollout.kayd.dev/template"
	// JobStepLabelKey labels analysis Jobs with the zero-based rollout step index.
	JobStepLabelKey = "rollout.kayd.dev/step"

	// RolloutStartedAtAnnotation records the start time of the current rollout cycle.
	// It scopes analysis Job names so a new cycle gets fresh Jobs.
	RolloutStartedAtAnnotation = "rollout.kayd.dev/started-at"

	defaultJobBackoffLimit            = int32(0)
	defaultJobActiveDeadlineSeconds   = int64(120)
	defaultJobTTLSecondsAfterFinished = int32(300)

	jobNamePrefix = "rg-analysis-"
	maxDNSLabel   = 63
)

// JobName returns the deterministic, DNS-1123-safe name of the analysis Job for a rollout cycle, step, and template.
// The name is stable across re-reconciles of the same step and changes when the cycle, step, or template changes.
func JobName(rollout *rolloutv1alpha1.CanaryRollout, tmpl *rolloutv1alpha1.MetricTemplate) string {
	cycle := rollout.Annotations[RolloutStartedAtAnnotation]
	if cycle == "" {
		cycle = "gen-" + fmt.Sprint(rollout.Generation)
	}
	tmplNS := tmpl.Namespace
	if tmplNS == "" {
		tmplNS = rollout.Namespace
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{
		rollout.Namespace,
		rollout.Name,
		cycle,
		rollout.Spec.CanaryImage,
		fmt.Sprint(rollout.Status.CurrentStepIndex),
		tmplNS,
		tmpl.Name,
	}, "|")))
	hash := hex.EncodeToString(sum[:])[:10]

	budget := maxDNSLabel - len(jobNamePrefix) - len(hash) - 2
	rPart := dnsLabelPart(rollout.Name)
	tPart := dnsLabelPart(tmpl.Name)
	if len(rPart)+len(tPart) > budget {
		rMax := budget / 2
		if len(rPart) < rMax {
			rMax = len(rPart)
		}
		if len(tPart) > budget-rMax {
			tPart = tPart[:budget-rMax]
		}
		if len(rPart) > rMax {
			rPart = rPart[:rMax]
		}
	}
	name := jobNamePrefix + rPart + "-" + tPart + "-" + hash
	return strings.Trim(name, "-")
}

func dnsLabelPart(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func labelValue(s string) string {
	if len(s) > 63 {
		s = s[:63]
	}
	return strings.Trim(s, "-_.")
}

// BuildJob renders the analysis Job for tmpl in the rollout namespace.
func BuildJob(
	rollout *rolloutv1alpha1.CanaryRollout,
	tmpl *rolloutv1alpha1.MetricTemplate,
	vars TemplateVars,
) (*batchv1.Job, error) {
	spec := tmpl.Spec.Job
	if spec == nil {
		return nil, fmt.Errorf("job provider spec is nil")
	}
	if strings.TrimSpace(spec.Image) == "" {
		return nil, fmt.Errorf("job.image must not be empty")
	}

	args := make([]string, 0, len(spec.Args))
	for i, a := range spec.Args {
		rendered, err := RenderTemplate(a, vars)
		if err != nil {
			return nil, fmt.Errorf("render job.args[%d]: %w", i, err)
		}
		args = append(args, rendered)
	}
	env := make([]corev1.EnvVar, 0, len(spec.Env))
	for i, e := range spec.Env {
		rendered, err := RenderTemplate(e.Value, vars)
		if err != nil {
			return nil, fmt.Errorf("render job.env[%d] (%s): %w", i, e.Name, err)
		}
		env = append(env, corev1.EnvVar{Name: e.Name, Value: rendered})
	}

	backoff := defaultJobBackoffLimit
	if spec.BackoffLimit != nil {
		backoff = *spec.BackoffLimit
	}
	deadline := defaultJobActiveDeadlineSeconds
	if spec.ActiveDeadlineSeconds != nil {
		deadline = *spec.ActiveDeadlineSeconds
	}
	ttl := defaultJobTTLSecondsAfterFinished
	if spec.TTLSecondsAfterFinished != nil {
		ttl = *spec.TTLSecondsAfterFinished
	}

	labels := map[string]string{
		JobRolloutLabelKey:  labelValue(rollout.Name),
		JobTemplateLabelKey: labelValue(tmpl.Name),
		JobStepLabelKey:     fmt.Sprint(rollout.Status.CurrentStepIndex),
	}

	container := corev1.Container{
		Name:            "analysis",
		Image:           spec.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env:             env,
	}
	if len(spec.Command) > 0 {
		container.Command = append([]string(nil), spec.Command...)
	}
	if len(args) > 0 {
		container.Args = args
	}

	isController := true
	blockOwnerDeletion := true
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      JobName(rollout, tmpl),
			Namespace: rollout.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoff,
			ActiveDeadlineSeconds:   &deadline,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					ServiceAccountName: spec.ServiceAccountName,
					Containers:         []corev1.Container{container},
				},
			},
		},
	}
	if rollout.UID != "" {
		job.OwnerReferences = []metav1.OwnerReference{{
			APIVersion:         rolloutv1alpha1.GroupVersion.String(),
			Kind:               "CanaryRollout",
			Name:               rollout.Name,
			UID:                rollout.UID,
			Controller:         &isController,
			BlockOwnerDeletion: &blockOwnerDeletion,
		}}
	}
	return job, nil
}

// evaluateJob polls (never waits on) the analysis Job for tmpl.
// It returns metricResult "pending", "passed", "failed", or "error".
func (a *TemplateAnalyzer) evaluateJob(
	ctx context.Context,
	tmpl *rolloutv1alpha1.MetricTemplate,
	vars TemplateVars,
) (Result, string) {
	rollout := vars.rollout
	if rollout == nil {
		return Result{Passed: false, Message: "job provider requires rollout context"}, "error"
	}
	if a.Client == nil {
		return Result{Passed: false, Message: "job provider requires a Kubernetes client"}, "error"
	}
	name := JobName(rollout, tmpl)
	key := types.NamespacedName{Namespace: rollout.Namespace, Name: name}

	var job batchv1.Job
	err := a.Client.Get(ctx, key, &job)
	if apierrors.IsNotFound(err) {
		desired, berr := BuildJob(rollout, tmpl, vars)
		if berr != nil {
			return Result{Passed: false, Message: berr.Error()}, "error"
		}
		if cerr := a.Client.Create(ctx, desired); cerr != nil && !apierrors.IsAlreadyExists(cerr) {
			return Result{Passed: false, Message: fmt.Sprintf("create analysis Job %s: %v", name, cerr)}, "error"
		}
		return Result{Pending: true, Message: fmt.Sprintf("analysis Job %s created; waiting for completion", name), JobName: name}, "pending"
	}
	if err != nil {
		return Result{Passed: false, Message: fmt.Sprintf("get analysis Job %s: %v", name, err), JobName: name}, "error"
	}

	if job.Status.Succeeded > 0 {
		return Result{Passed: true, Message: fmt.Sprintf("analysis Job %s succeeded", name), JobName: name}, "passed"
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			msg := fmt.Sprintf("analysis Job %s failed", name)
			if c.Reason != "" {
				msg += " (" + c.Reason + ")"
			}
			if c.Message != "" {
				msg += ": " + c.Message
			}
			return Result{Passed: false, Message: msg, JobName: name}, "failed"
		}
	}
	backoff := defaultJobBackoffLimit
	if job.Spec.BackoffLimit != nil {
		backoff = *job.Spec.BackoffLimit
	}
	if job.Status.Failed > backoff {
		return Result{
			Passed:  false,
			Message: fmt.Sprintf("analysis Job %s failed (%d failed pods exceed backoffLimit %d)", name, job.Status.Failed, backoff),
			JobName: name,
		}, "failed"
	}
	return Result{Pending: true, Message: fmt.Sprintf("analysis Job %s is running", name), JobName: name}, "pending"
}

// jobTemplateVars fills the Job-specific template variables.
func jobTemplateVars(vars TemplateVars, rollout *rolloutv1alpha1.CanaryRollout) TemplateVars {
	stableSvc, canarySvc := traffic.ResolveServiceNames(rollout)
	vars.Rollout = rollout.Name
	vars.StableService = stableSvc
	vars.CanaryService = canarySvc
	vars.StepIndex = rollout.Status.CurrentStepIndex
	vars.rollout = rollout
	return vars
}
