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

// Package v1alpha1 implements admission defaulting and validating webhooks for rollout.kayd.dev/v1alpha1.
package v1alpha1

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
)

const (
	defaultAnalysisFailureLimit = int32(3)
	defaultStepPauseDuration    = 30 * time.Second

	defaultRevisionHistoryLimit  = int32(10)
	minRevisionHistoryLimit      = int32(1)
	maxRevisionHistoryLimit      = int32(50)
	defaultWebhookTimeoutSeconds = int32(5)
	minWebhookTimeoutSeconds     = int32(1)
	maxWebhookTimeoutSeconds     = int32(30)
)

// SetupCanaryRolloutWebhookWithManager registers defaulting and validating webhooks for CanaryRollout.
func SetupCanaryRolloutWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &rolloutv1alpha1.CanaryRollout{}).
		WithDefaulter(&CanaryRolloutCustomDefaulter{}).
		WithValidator(&CanaryRolloutCustomValidator{Reader: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-rollout-kayd-dev-v1alpha1-canaryrollout,mutating=true,failurePolicy=fail,sideEffects=None,groups=rollout.kayd.dev,resources=canaryrollouts,verbs=create;update,versions=v1alpha1,name=mcanaryrollout-v1alpha1.kb.io,admissionReviewVersions=v1

// CanaryRolloutCustomDefaulter sets sensible defaults on CanaryRollout resources.
type CanaryRolloutCustomDefaulter struct{}

var _ admission.Defaulter[*rolloutv1alpha1.CanaryRollout] = &CanaryRolloutCustomDefaulter{}

// Default mutates a CanaryRollout with default failure limits, header match type, and intermediate step soak pauses.
func (d *CanaryRolloutCustomDefaulter) Default(_ context.Context, obj *rolloutv1alpha1.CanaryRollout) error {
	if obj.Spec.Analysis != nil && len(obj.Spec.Analysis.Templates) > 0 && obj.Spec.Analysis.FailureLimit <= 0 {
		obj.Spec.Analysis.FailureLimit = defaultAnalysisFailureLimit
	}
	if obj.Spec.TrafficRouting != nil && obj.Spec.TrafficRouting.HeaderRouting != nil &&
		obj.Spec.TrafficRouting.HeaderRouting.MatchType == "" {
		obj.Spec.TrafficRouting.HeaderRouting.MatchType = rolloutv1alpha1.HeaderMatchExact
	}
	if obj.Spec.RevisionHistoryLimit == nil {
		limit := defaultRevisionHistoryLimit
		obj.Spec.RevisionHistoryLimit = &limit
	}
	if obj.Spec.Notifications != nil {
		for i := range obj.Spec.Notifications.Webhooks {
			if obj.Spec.Notifications.Webhooks[i].TimeoutSeconds == nil {
				timeout := defaultWebhookTimeoutSeconds
				obj.Spec.Notifications.Webhooks[i].TimeoutSeconds = &timeout
			}
		}
	}
	defaultBlueGreen(obj)
	for i := 0; i < len(obj.Spec.Steps)-1; i++ {
		if obj.Spec.Steps[i].Pause == nil && !obj.Spec.Steps[i].ManualGate {
			obj.Spec.Steps[i].Pause = &metav1.Duration{Duration: defaultStepPauseDuration}
		}
	}
	return nil
}

// +kubebuilder:webhook:path=/validate-rollout-kayd-dev-v1alpha1-canaryrollout,mutating=false,failurePolicy=fail,sideEffects=None,groups=rollout.kayd.dev,resources=canaryrollouts,verbs=create;update,versions=v1alpha1,name=vcanaryrollout-v1alpha1.kb.io,admissionReviewVersions=v1

// CanaryRolloutCustomValidator validates CanaryRollout specs and prevents target/HTTPRoute conflicts.
type CanaryRolloutCustomValidator struct {
	Reader client.Reader
}

var _ admission.Validator[*rolloutv1alpha1.CanaryRollout] = &CanaryRolloutCustomValidator{}

// ValidateCreate validates a newly created CanaryRollout.
func (v *CanaryRolloutCustomValidator) ValidateCreate(ctx context.Context, obj *rolloutv1alpha1.CanaryRollout) (admission.Warnings, error) {
	return v.validate(ctx, obj)
}

// ValidateUpdate validates an updated CanaryRollout.
func (v *CanaryRolloutCustomValidator) ValidateUpdate(ctx context.Context, _, newObj *rolloutv1alpha1.CanaryRollout) (admission.Warnings, error) {
	return v.validate(ctx, newObj)
}

// ValidateDelete allows deletion of CanaryRollout resources.
func (v *CanaryRolloutCustomValidator) ValidateDelete(_ context.Context, _ *rolloutv1alpha1.CanaryRollout) (admission.Warnings, error) {
	return nil, nil
}

func (v *CanaryRolloutCustomValidator) validate(ctx context.Context, obj *rolloutv1alpha1.CanaryRollout) (admission.Warnings, error) {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	if obj.Spec.TargetRef.Name == "" {
		allErrs = append(allErrs, field.Required(specPath.Child("targetRef", "name"), "target Deployment name must not be empty"))
	}
	if obj.Spec.CanaryImage == "" {
		allErrs = append(allErrs, field.Required(specPath.Child("canaryImage"), "canaryImage must not be empty"))
	}
	if obj.Spec.Paused && obj.Spec.Abort {
		allErrs = append(allErrs, field.Invalid(specPath.Child("paused"), obj.Spec.Paused, "spec.paused and spec.abort cannot both be true simultaneously"))
	}

	hasHeaderRouting := obj.Spec.TrafficRouting != nil && obj.Spec.TrafficRouting.HeaderRouting != nil
	if hasHeaderRouting {
		allErrs = append(allErrs, validateHeaderRouting(obj.Spec.TrafficRouting, specPath.Child("trafficRouting"))...)
	}
	hasMirror := obj.Spec.TrafficRouting != nil && obj.Spec.TrafficRouting.Mirror != nil
	if hasMirror {
		allErrs = append(allErrs, validateMirror(obj.Spec.TrafficRouting, specPath.Child("trafficRouting"))...)
	}
	mirrorEnabled := hasMirror && obj.Spec.TrafficRouting.Mirror.Enabled

	stepsPath := specPath.Child("steps")
	if obj.Spec.BlueGreen != nil {
		if len(obj.Spec.Steps) > 0 {
			allErrs = append(allErrs, field.Forbidden(stepsPath, "spec.blueGreen and spec.steps are mutually exclusive"))
		}
		allErrs = append(allErrs, validateBlueGreen(obj.Spec.BlueGreen, specPath.Child("blueGreen"))...)
	} else if len(obj.Spec.Steps) == 0 {
		allErrs = append(allErrs, field.Required(stepsPath, "at least one canary step is required unless spec.blueGreen is set"))
	} else {
		var prevWeight int32
		for i, step := range obj.Spec.Steps {
			stepPath := stepsPath.Index(i).Child("setWeight")
			if step.SetWeight < 0 || step.SetWeight > 100 {
				allErrs = append(allErrs, field.Invalid(stepPath, step.SetWeight, "setWeight must be between 0 and 100"))
			}
			if i > 0 && step.SetWeight < prevWeight {
				allErrs = append(allErrs, field.Invalid(stepPath, step.SetWeight,
					fmt.Sprintf("step weights must be monotonically non-decreasing (got %d after %d)", step.SetWeight, prevWeight)))
			}
			prevWeight = step.SetWeight
		}
		lastIdx := len(obj.Spec.Steps) - 1
		lastStep := obj.Spec.Steps[lastIdx]
		// Allow a 0% final step only when paired with headerRouting or enabled traffic mirroring,
		// plus manualGate (dark-launch QA gate).
		allowZeroFinal := (hasHeaderRouting || mirrorEnabled) && lastStep.ManualGate
		if lastStep.SetWeight <= 0 && !allowZeroFinal {
			allErrs = append(allErrs, field.Invalid(stepsPath.Index(lastIdx).Child("setWeight"),
				lastStep.SetWeight, "final step setWeight must be greater than 0"))
		}
	}

	if limit := obj.Spec.RevisionHistoryLimit; limit != nil && (*limit < minRevisionHistoryLimit || *limit > maxRevisionHistoryLimit) {
		allErrs = append(allErrs, field.Invalid(specPath.Child("revisionHistoryLimit"), *limit,
			fmt.Sprintf("revisionHistoryLimit must be between %d and %d", minRevisionHistoryLimit, maxRevisionHistoryLimit)))
	}
	if obj.Spec.Notifications != nil {
		allErrs = append(allErrs, validateNotifications(obj.Spec.Notifications, specPath.Child("notifications"))...)
	}

	if obj.Spec.Analysis != nil {
		if obj.Spec.Analysis.FailureLimit < 0 {
			allErrs = append(allErrs, field.Invalid(specPath.Child("analysis", "failureLimit"),
				obj.Spec.Analysis.FailureLimit, "failureLimit must be >= 1"))
		}
		if obj.Spec.Analysis.InconclusiveLimit < 0 {
			allErrs = append(allErrs, field.Invalid(specPath.Child("analysis", "inconclusiveLimit"),
				obj.Spec.Analysis.InconclusiveLimit, "inconclusiveLimit must be >= 0"))
		}
		allErrs = append(allErrs, validateAnalysisScoring(obj.Spec.Analysis, specPath.Child("analysis"))...)
	}
	if bg := obj.Spec.BlueGreen; bg != nil {
		for name, a := range map[string]*rolloutv1alpha1.AnalysisSpec{
			"prePromotionAnalysis":  bg.PrePromotionAnalysis,
			"postPromotionAnalysis": bg.PostPromotionAnalysis,
		} {
			if a != nil {
				allErrs = append(allErrs, validateAnalysisScoring(a, specPath.Child("blueGreen", name))...)
			}
		}
	}

	if v.Reader != nil && obj.Namespace != "" {
		conflictErrs, err := v.checkConflicts(ctx, obj, specPath)
		if err != nil {
			return nil, fmt.Errorf("check rollout conflicts: %w", err)
		}
		allErrs = append(allErrs, conflictErrs...)
	}

	if len(allErrs) == 0 {
		return nil, nil
	}
	return nil, apierrors.NewInvalid(
		schema.GroupKind{Group: rolloutv1alpha1.GroupVersion.Group, Kind: "CanaryRollout"},
		obj.Name,
		allErrs,
	)
}

func validateHeaderRouting(tr *rolloutv1alpha1.TrafficRoutingSpec, trPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	hr := tr.HeaderRouting
	hrPath := trPath.Child("headerRouting")

	if tr.HTTPRouteRef == nil || strings.TrimSpace(tr.HTTPRouteRef.Name) == "" {
		errs = append(errs, field.Required(trPath.Child("httpRouteRef"),
			"headerRouting requires trafficRouting.httpRouteRef to be configured"))
	}
	if strings.TrimSpace(hr.HeaderName) == "" {
		errs = append(errs, field.Required(hrPath.Child("headerName"), "headerName must not be empty"))
	}
	if strings.TrimSpace(hr.HeaderValue) == "" {
		errs = append(errs, field.Required(hrPath.Child("headerValue"), "headerValue must not be empty"))
	}

	switch hr.MatchType {
	case "", rolloutv1alpha1.HeaderMatchExact:
		// valid
	case rolloutv1alpha1.HeaderMatchRegularExpression:
		if strings.TrimSpace(hr.HeaderValue) != "" {
			if _, err := regexp.Compile(hr.HeaderValue); err != nil {
				errs = append(errs, field.Invalid(hrPath.Child("headerValue"), hr.HeaderValue,
					fmt.Sprintf("invalid regular expression: %v", err)))
			}
		}
	default:
		errs = append(errs, field.NotSupported(hrPath.Child("matchType"), hr.MatchType,
			[]string{string(rolloutv1alpha1.HeaderMatchExact), string(rolloutv1alpha1.HeaderMatchRegularExpression)}))
	}

	return errs
}

func validateMirror(tr *rolloutv1alpha1.TrafficRoutingSpec, trPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	m := tr.Mirror
	mPath := trPath.Child("mirror")

	if m.Enabled && (tr.HTTPRouteRef == nil || strings.TrimSpace(tr.HTTPRouteRef.Name) == "") {
		errs = append(errs, field.Required(trPath.Child("httpRouteRef"),
			"mirror.enabled requires trafficRouting.httpRouteRef to be configured"))
	}
	if m.Percent != nil && (*m.Percent < 1 || *m.Percent > 100) {
		errs = append(errs, field.Invalid(mPath.Child("percent"), *m.Percent, "percent must be between 1 and 100"))
	}
	return errs
}

func validateNotifications(n *rolloutv1alpha1.NotificationsSpec, nPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	seen := map[string]int{}
	for i, wh := range n.Webhooks {
		whPath := nPath.Child("webhooks").Index(i)
		name := strings.TrimSpace(wh.Name)
		if name == "" {
			errs = append(errs, field.Required(whPath.Child("name"), "webhook name must not be empty"))
		} else if prev, dup := seen[name]; dup {
			errs = append(errs, field.Duplicate(whPath.Child("name"),
				fmt.Sprintf("webhook name %q is already used by notifications.webhooks[%d]", name, prev)))
		} else {
			seen[name] = i
		}

		if strings.TrimSpace(wh.URL) == "" {
			errs = append(errs, field.Required(whPath.Child("url"), "webhook url must not be empty"))
		} else if u, err := url.Parse(wh.URL); err != nil {
			errs = append(errs, field.Invalid(whPath.Child("url"), wh.URL, fmt.Sprintf("invalid URL: %v", err)))
		} else if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			errs = append(errs, field.Invalid(whPath.Child("url"), wh.URL, "url must be a valid http:// or https:// URL with a non-empty host"))
		}

		if ref := wh.SecretRef; ref != nil {
			if strings.TrimSpace(ref.Name) == "" {
				errs = append(errs, field.Required(whPath.Child("secretRef", "name"), "secretRef.name must not be empty"))
			}
			if strings.TrimSpace(ref.Key) == "" {
				errs = append(errs, field.Required(whPath.Child("secretRef", "key"), "secretRef.key must not be empty"))
			}
		}

		for j, ev := range wh.Events {
			switch ev {
			case rolloutv1alpha1.EventRolloutStarted, rolloutv1alpha1.EventStepPromoted, rolloutv1alpha1.EventManualGateWaiting,
				rolloutv1alpha1.EventRolloutCompleted, rolloutv1alpha1.EventRolloutRolledBack, rolloutv1alpha1.EventRolloutAborted:
			default:
				errs = append(errs, field.NotSupported(whPath.Child("events").Index(j), ev, []string{
					string(rolloutv1alpha1.EventRolloutStarted),
					string(rolloutv1alpha1.EventStepPromoted),
					string(rolloutv1alpha1.EventManualGateWaiting),
					string(rolloutv1alpha1.EventRolloutCompleted),
					string(rolloutv1alpha1.EventRolloutRolledBack),
					string(rolloutv1alpha1.EventRolloutAborted),
				}))
			}
		}

		if t := wh.TimeoutSeconds; t != nil && (*t < minWebhookTimeoutSeconds || *t > maxWebhookTimeoutSeconds) {
			errs = append(errs, field.Invalid(whPath.Child("timeoutSeconds"), *t,
				fmt.Sprintf("timeoutSeconds must be between %d and %d", minWebhookTimeoutSeconds, maxWebhookTimeoutSeconds)))
		}
	}
	return errs
}

func (v *CanaryRolloutCustomValidator) checkConflicts(
	ctx context.Context,
	obj *rolloutv1alpha1.CanaryRollout,
	specPath *field.Path,
) (field.ErrorList, error) {
	var list rolloutv1alpha1.CanaryRolloutList
	if err := v.Reader.List(ctx, &list, client.InNamespace(obj.Namespace)); err != nil {
		return nil, err
	}

	var errs field.ErrorList
	routeKey := httpRouteKey(obj)

	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == obj.Name {
			continue
		}
		if !other.DeletionTimestamp.IsZero() {
			continue
		}
		if obj.Spec.TargetRef.Name != "" && other.Spec.TargetRef.Name == obj.Spec.TargetRef.Name {
			errs = append(errs, field.Duplicate(specPath.Child("targetRef", "name"),
				fmt.Sprintf("Deployment %q is already managed by CanaryRollout %q", obj.Spec.TargetRef.Name, other.Name)))
		}
		if routeKey != "" && httpRouteKey(other) == routeKey {
			errs = append(errs, field.Duplicate(specPath.Child("trafficRouting", "httpRouteRef", "name"),
				fmt.Sprintf("HTTPRoute %q is already managed by CanaryRollout %q", routeKey, other.Name)))
		}
	}
	return errs, nil
}

func httpRouteKey(r *rolloutv1alpha1.CanaryRollout) string {
	if r == nil || r.Spec.TrafficRouting == nil || r.Spec.TrafficRouting.HTTPRouteRef == nil || r.Spec.TrafficRouting.HTTPRouteRef.Name == "" {
		return ""
	}
	ns := r.Spec.TrafficRouting.HTTPRouteRef.Namespace
	if ns == "" {
		ns = r.Namespace
	}
	return ns + "/" + r.Spec.TrafficRouting.HTTPRouteRef.Name
}

// validateAnalysisScoring validates weighted scoring thresholds and per-metric weights.
func validateAnalysisScoring(a *rolloutv1alpha1.AnalysisSpec, aPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	for i, ref := range a.Templates {
		if ref.Weight != nil && (*ref.Weight < 1 || *ref.Weight > 100) {
			errs = append(errs, field.Invalid(aPath.Child("templates").Index(i).Child("weight"), *ref.Weight,
				"weight must be between 1 and 100"))
		}
	}
	s := a.Scoring
	if s == nil {
		return errs
	}
	sPath := aPath.Child("scoring")
	for name, v := range map[string]*int32{"passScore": s.PassScore, "marginalScore": s.MarginalScore} {
		if v != nil && (*v < 0 || *v > 100) {
			errs = append(errs, field.Invalid(sPath.Child(name), *v, name+" must be between 0 and 100"))
		}
	}
	pass, marginal := analysis.ScoringThresholds(s)
	if marginal > pass {
		errs = append(errs, field.Invalid(sPath.Child("marginalScore"), marginal,
			fmt.Sprintf("marginalScore must be <= passScore (effective passScore %d)", pass)))
	}
	switch s.InconclusivePolicy {
	case "", rolloutv1alpha1.InconclusivePolicyExclude, rolloutv1alpha1.InconclusivePolicyCountAsZero:
	default:
		errs = append(errs, field.NotSupported(sPath.Child("inconclusivePolicy"), s.InconclusivePolicy,
			[]string{string(rolloutv1alpha1.InconclusivePolicyExclude), string(rolloutv1alpha1.InconclusivePolicyCountAsZero)}))
	}
	return errs
}

const defaultScaleDownDelaySeconds = int32(30)

// defaultBlueGreen applies Blue-Green defaults that mirror the CRD schema defaults.
func defaultBlueGreen(obj *rolloutv1alpha1.CanaryRollout) {
	bg := obj.Spec.BlueGreen
	if bg == nil {
		return
	}
	if bg.ScaleDownDelaySeconds == nil {
		delay := defaultScaleDownDelaySeconds
		bg.ScaleDownDelaySeconds = &delay
	}
	for _, a := range []*rolloutv1alpha1.AnalysisSpec{bg.PrePromotionAnalysis, bg.PostPromotionAnalysis} {
		if a != nil && len(a.Templates) > 0 && a.FailureLimit <= 0 {
			a.FailureLimit = defaultAnalysisFailureLimit
		}
	}
}

func validateBlueGreen(bg *rolloutv1alpha1.BlueGreenSpec, bgPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	if bg.AutoPromotionSeconds != nil {
		if *bg.AutoPromotionSeconds < 0 {
			errs = append(errs, field.Invalid(bgPath.Child("autoPromotionSeconds"), *bg.AutoPromotionSeconds,
				"autoPromotionSeconds must be >= 0"))
		} else if *bg.AutoPromotionSeconds > 0 && !bg.AutoPromotionEnabled {
			errs = append(errs, field.Invalid(bgPath.Child("autoPromotionSeconds"), *bg.AutoPromotionSeconds,
				"autoPromotionSeconds requires autoPromotionEnabled to be true"))
		}
	}
	if bg.ScaleDownDelaySeconds != nil && *bg.ScaleDownDelaySeconds < 0 {
		errs = append(errs, field.Invalid(bgPath.Child("scaleDownDelaySeconds"), *bg.ScaleDownDelaySeconds,
			"scaleDownDelaySeconds must be >= 0"))
	}
	for name, a := range map[string]*rolloutv1alpha1.AnalysisSpec{
		"prePromotionAnalysis":  bg.PrePromotionAnalysis,
		"postPromotionAnalysis": bg.PostPromotionAnalysis,
	} {
		if a == nil {
			continue
		}
		if a.FailureLimit < 0 {
			errs = append(errs, field.Invalid(bgPath.Child(name, "failureLimit"), a.FailureLimit, "failureLimit must be >= 1"))
		}
		if a.InconclusiveLimit < 0 {
			errs = append(errs, field.Invalid(bgPath.Child(name, "inconclusiveLimit"), a.InconclusiveLimit, "inconclusiveLimit must be >= 0"))
		}
	}
	return errs
}
