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
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
)

const (
	defaultHTTPProbeTimeout = 5 * time.Second

	defaultJobBackoffLimit            = int32(0)
	maxJobBackoffLimit                = int32(6)
	defaultJobActiveDeadlineSeconds   = int64(120)
	minJobActiveDeadlineSeconds       = int64(10)
	maxJobActiveDeadlineSeconds       = int64(3600)
	defaultJobTTLSecondsAfterFinished = int32(300)
	maxJobTTLSecondsAfterFinished     = int32(86400)
)

var templatePlaceholderRe = regexp.MustCompile(`\{\{[^}]+\}\}`)

// SetupMetricTemplateWebhookWithManager registers defaulting and validating webhooks for MetricTemplate.
func SetupMetricTemplateWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &rolloutv1alpha1.MetricTemplate{}).
		WithDefaulter(&MetricTemplateCustomDefaulter{}).
		WithValidator(&MetricTemplateCustomValidator{}).
		Complete()
}

// +kubebuilder:webhook:path=/mutate-rollout-kayd-dev-v1alpha1-metrictemplate,mutating=true,failurePolicy=fail,sideEffects=None,groups=rollout.kayd.dev,resources=metrictemplates,verbs=create;update,versions=v1alpha1,name=mmetrictemplate-v1alpha1.kb.io,admissionReviewVersions=v1

// MetricTemplateCustomDefaulter sets default Job and HTTP probe settings.
type MetricTemplateCustomDefaulter struct{}

var _ admission.Defaulter[*rolloutv1alpha1.MetricTemplate] = &MetricTemplateCustomDefaulter{}

// Default mutates a MetricTemplate with standard defaults.
func (d *MetricTemplateCustomDefaulter) Default(_ context.Context, obj *rolloutv1alpha1.MetricTemplate) error {
	// Leave interval and failureLimit unset when omitted so the controller applies its
	// defaults: 5 seconds, and the CanaryRollout-level failure limit.
	if obj.Spec.Provider == rolloutv1alpha1.MetricProviderJob && obj.Spec.Job != nil {
		job := obj.Spec.Job
		if job.BackoffLimit == nil {
			v := defaultJobBackoffLimit
			job.BackoffLimit = &v
		}
		if job.ActiveDeadlineSeconds == nil {
			v := defaultJobActiveDeadlineSeconds
			job.ActiveDeadlineSeconds = &v
		}
		if job.TTLSecondsAfterFinished == nil {
			v := defaultJobTTLSecondsAfterFinished
			job.TTLSecondsAfterFinished = &v
		}
	}
	if obj.Spec.Provider == rolloutv1alpha1.MetricProviderHTTP && obj.Spec.HTTP != nil {
		if obj.Spec.HTTP.Method == "" {
			obj.Spec.HTTP.Method = http.MethodGet
		}
		if obj.Spec.HTTP.ExpectedStatus == 0 {
			obj.Spec.HTTP.ExpectedStatus = http.StatusOK
		}
		if obj.Spec.HTTP.Timeout == nil {
			obj.Spec.HTTP.Timeout = &metav1.Duration{Duration: defaultHTTPProbeTimeout}
		}
	}
	return nil
}

// +kubebuilder:webhook:path=/validate-rollout-kayd-dev-v1alpha1-metrictemplate,mutating=false,failurePolicy=fail,sideEffects=None,groups=rollout.kayd.dev,resources=metrictemplates,verbs=create;update,versions=v1alpha1,name=vmetrictemplate-v1alpha1.kb.io,admissionReviewVersions=v1

// MetricTemplateCustomValidator validates provider configuration and numeric SLO bounds.
type MetricTemplateCustomValidator struct{}

var _ admission.Validator[*rolloutv1alpha1.MetricTemplate] = &MetricTemplateCustomValidator{}

// ValidateCreate validates a newly created MetricTemplate.
func (v *MetricTemplateCustomValidator) ValidateCreate(_ context.Context, obj *rolloutv1alpha1.MetricTemplate) (admission.Warnings, error) {
	return v.validate(obj)
}

// ValidateUpdate validates an updated MetricTemplate.
func (v *MetricTemplateCustomValidator) ValidateUpdate(_ context.Context, _, newObj *rolloutv1alpha1.MetricTemplate) (admission.Warnings, error) {
	return v.validate(newObj)
}

// ValidateDelete allows deletion of MetricTemplate resources.
func (v *MetricTemplateCustomValidator) ValidateDelete(_ context.Context, _ *rolloutv1alpha1.MetricTemplate) (admission.Warnings, error) {
	return nil, nil
}

func (v *MetricTemplateCustomValidator) validate(obj *rolloutv1alpha1.MetricTemplate) (admission.Warnings, error) {
	var allErrs field.ErrorList
	specPath := field.NewPath("spec")

	if obj.Spec.Interval != nil && obj.Spec.Interval.Duration <= 0 {
		allErrs = append(allErrs, field.Invalid(specPath.Child("interval"), obj.Spec.Interval.Duration.String(), "interval must be a positive duration"))
	}
	if obj.Spec.FailureLimit < 0 {
		allErrs = append(allErrs, field.Invalid(specPath.Child("failureLimit"), obj.Spec.FailureLimit, "failureLimit must be >= 1"))
	}

	switch obj.Spec.Provider {
	case rolloutv1alpha1.MetricProviderPrometheus:
		promPath := specPath.Child("prometheus")
		if obj.Spec.Prometheus == nil {
			allErrs = append(allErrs, field.Required(promPath, "prometheus configuration is required when provider is prometheus"))
		} else {
			if err := validateHTTPURL(obj.Spec.Prometheus.Address, false); err != nil {
				allErrs = append(allErrs, field.Invalid(promPath.Child("address"), obj.Spec.Prometheus.Address, err.Error()))
			}
			if strings.TrimSpace(obj.Spec.Prometheus.Query) == "" {
				allErrs = append(allErrs, field.Required(promPath.Child("query"), "prometheus query must not be empty"))
			}
		}
	case rolloutv1alpha1.MetricProviderHTTP:
		httpPath := specPath.Child("http")
		if obj.Spec.HTTP == nil {
			allErrs = append(allErrs, field.Required(httpPath, "http configuration is required when provider is http"))
		} else {
			if err := validateHTTPURL(obj.Spec.HTTP.URL, true); err != nil {
				allErrs = append(allErrs, field.Invalid(httpPath.Child("url"), obj.Spec.HTTP.URL, err.Error()))
			}
			if obj.Spec.HTTP.ExpectedStatus != 0 && (obj.Spec.HTTP.ExpectedStatus < 100 || obj.Spec.HTTP.ExpectedStatus > 599) {
				allErrs = append(allErrs, field.Invalid(httpPath.Child("expectedStatus"), obj.Spec.HTTP.ExpectedStatus,
					"expectedStatus must be a valid HTTP status code (100-599)"))
			}
		}
	case rolloutv1alpha1.MetricProviderJob:
		allErrs = append(allErrs, validateJobMetric(obj.Spec.Job, specPath.Child("job"))...)
		if obj.Spec.Prometheus != nil {
			allErrs = append(allErrs, field.Forbidden(specPath.Child("prometheus"),
				"prometheus configuration is not allowed when provider is job"))
		}
		if obj.Spec.HTTP != nil {
			allErrs = append(allErrs, field.Forbidden(specPath.Child("http"),
				"http configuration is not allowed when provider is job"))
		}
	default:
		allErrs = append(allErrs, field.NotSupported(specPath.Child("provider"), obj.Spec.Provider,
			[]string{
				string(rolloutv1alpha1.MetricProviderPrometheus),
				string(rolloutv1alpha1.MetricProviderHTTP),
				string(rolloutv1alpha1.MetricProviderJob),
			}))
	}

	if obj.Spec.Provider != rolloutv1alpha1.MetricProviderJob && obj.Spec.Job != nil {
		allErrs = append(allErrs, field.Forbidden(specPath.Child("job"),
			fmt.Sprintf("job configuration is only allowed when provider is job (got %q)", obj.Spec.Provider)))
	}

	hasBaseline := obj.Spec.Provider == rolloutv1alpha1.MetricProviderPrometheus &&
		obj.Spec.Prometheus != nil &&
		strings.TrimSpace(obj.Spec.Prometheus.BaselineQuery) != ""

	var hasBaselineBound bool
	if obj.Spec.SuccessCondition != nil {
		condPath := specPath.Child("successCondition")
		var minVal, maxVal float64
		var hasMin, hasMax bool

		if obj.Spec.SuccessCondition.MinValue != nil {
			parsed, err := parseFiniteFloat(*obj.Spec.SuccessCondition.MinValue)
			if err != nil {
				allErrs = append(allErrs, field.Invalid(condPath.Child("minValue"), *obj.Spec.SuccessCondition.MinValue, err.Error()))
			} else {
				minVal = parsed
				hasMin = true
			}
		}
		if obj.Spec.SuccessCondition.MaxValue != nil {
			parsed, err := parseFiniteFloat(*obj.Spec.SuccessCondition.MaxValue)
			if err != nil {
				allErrs = append(allErrs, field.Invalid(condPath.Child("maxValue"), *obj.Spec.SuccessCondition.MaxValue, err.Error()))
			} else {
				maxVal = parsed
				hasMax = true
			}
		}
		if hasMin && hasMax && minVal > maxVal {
			allErrs = append(allErrs, field.Invalid(condPath.Child("minValue"), *obj.Spec.SuccessCondition.MinValue,
				fmt.Sprintf("minValue (%g) must be less than or equal to maxValue (%g)", minVal, maxVal)))
		}
		if obj.Spec.SuccessCondition.MaxDelta != nil {
			hasBaselineBound = true
			if _, err := parseFiniteFloat(*obj.Spec.SuccessCondition.MaxDelta); err != nil {
				allErrs = append(allErrs, field.Invalid(condPath.Child("maxDelta"), *obj.Spec.SuccessCondition.MaxDelta, err.Error()))
			}
			if !hasBaseline {
				allErrs = append(allErrs, field.Invalid(condPath.Child("maxDelta"), *obj.Spec.SuccessCondition.MaxDelta,
					"maxDelta requires provider=prometheus with prometheus.baselineQuery set"))
			}
		}
		if obj.Spec.SuccessCondition.MaxRatio != nil {
			hasBaselineBound = true
			parsed, err := parseFiniteFloat(*obj.Spec.SuccessCondition.MaxRatio)
			if err != nil {
				allErrs = append(allErrs, field.Invalid(condPath.Child("maxRatio"), *obj.Spec.SuccessCondition.MaxRatio, err.Error()))
			} else if parsed <= 0 {
				allErrs = append(allErrs, field.Invalid(condPath.Child("maxRatio"), *obj.Spec.SuccessCondition.MaxRatio,
					"maxRatio must be greater than 0"))
			}
			if !hasBaseline {
				allErrs = append(allErrs, field.Invalid(condPath.Child("maxRatio"), *obj.Spec.SuccessCondition.MaxRatio,
					"maxRatio requires provider=prometheus with prometheus.baselineQuery set"))
			}
		}
	}

	// Statistical analysis compares baseline and canary distributions, so it does not need maxDelta/maxRatio.
	if hasBaseline && !hasBaselineBound && obj.Spec.Statistical == nil {
		allErrs = append(allErrs, field.Required(specPath.Child("successCondition"),
			"maxDelta or maxRatio is required when prometheus.baselineQuery is set"))
	}

	allErrs = append(allErrs, validateStatistical(obj, specPath.Child("statistical"))...)

	if len(allErrs) == 0 {
		return nil, nil
	}
	return nil, apierrors.NewInvalid(
		schema.GroupKind{Group: rolloutv1alpha1.GroupVersion.Group, Kind: "MetricTemplate"},
		obj.Name,
		allErrs,
	)
}

func validateJobMetric(job *rolloutv1alpha1.JobMetricSpec, jobPath *field.Path) field.ErrorList {
	var errs field.ErrorList
	if job == nil {
		return append(errs, field.Required(jobPath, "job configuration is required when provider is job"))
	}
	if strings.TrimSpace(job.Image) == "" {
		errs = append(errs, field.Required(jobPath.Child("image"), "job.image must not be empty"))
	}
	for i, arg := range job.Args {
		if err := validateGoTemplate(arg); err != nil {
			errs = append(errs, field.Invalid(jobPath.Child("args").Index(i), arg, fmt.Sprintf("invalid Go template: %v", err)))
		}
	}
	seen := map[string]int{}
	for i, e := range job.Env {
		ePath := jobPath.Child("env").Index(i)
		name := strings.TrimSpace(e.Name)
		if name == "" {
			errs = append(errs, field.Required(ePath.Child("name"), "env name must not be empty"))
		} else if prev, dup := seen[name]; dup {
			errs = append(errs, field.Duplicate(ePath.Child("name"),
				fmt.Sprintf("env name %q is already used by job.env[%d]", name, prev)))
		} else {
			seen[name] = i
		}
		if err := validateGoTemplate(e.Value); err != nil {
			errs = append(errs, field.Invalid(ePath.Child("value"), e.Value, fmt.Sprintf("invalid Go template: %v", err)))
		}
	}
	if v := job.BackoffLimit; v != nil && (*v < 0 || *v > maxJobBackoffLimit) {
		errs = append(errs, field.Invalid(jobPath.Child("backoffLimit"), *v,
			fmt.Sprintf("backoffLimit must be between 0 and %d", maxJobBackoffLimit)))
	}
	if v := job.ActiveDeadlineSeconds; v != nil && (*v < minJobActiveDeadlineSeconds || *v > maxJobActiveDeadlineSeconds) {
		errs = append(errs, field.Invalid(jobPath.Child("activeDeadlineSeconds"), *v,
			fmt.Sprintf("activeDeadlineSeconds must be between %d and %d", minJobActiveDeadlineSeconds, maxJobActiveDeadlineSeconds)))
	}
	if v := job.TTLSecondsAfterFinished; v != nil && (*v < 0 || *v > maxJobTTLSecondsAfterFinished) {
		errs = append(errs, field.Invalid(jobPath.Child("ttlSecondsAfterFinished"), *v,
			fmt.Sprintf("ttlSecondsAfterFinished must be between 0 and %d", maxJobTTLSecondsAfterFinished)))
	}
	return errs
}

// validateGoTemplate checks template syntax and that every referenced field exists on analysis.TemplateVars.
func validateGoTemplate(raw string) error {
	if !strings.Contains(raw, "{{") {
		return nil
	}
	_, err := analysis.RenderTemplate(raw, analysis.TemplateVars{})
	return err
}

func validateHTTPURL(raw string, allowTemplates bool) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("URL must not be empty")
	}
	candidate := raw
	if allowTemplates {
		candidate = templatePlaceholderRe.ReplaceAllString(raw, "placeholder")
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("URL scheme must be http or https (got %q)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("URL host must not be empty")
	}
	return nil
}

func parseFiniteFloat(raw string) (float64, error) {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("must be a valid number: %w", err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("must be a finite number")
	}
	return v, nil
}

func validateStatistical(obj *rolloutv1alpha1.MetricTemplate, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	st := obj.Spec.Statistical
	if st == nil {
		return nil
	}
	if obj.Spec.Provider != rolloutv1alpha1.MetricProviderPrometheus || obj.Spec.Prometheus == nil ||
		strings.TrimSpace(obj.Spec.Prometheus.BaselineQuery) == "" {
		errs = append(errs, field.Forbidden(path, "statistical requires provider=prometheus with prometheus.baselineQuery set"))
	}
	switch st.Method {
	case "", rolloutv1alpha1.StatisticalMethodMannWhitneyU, rolloutv1alpha1.StatisticalMethodWelchT:
	default:
		errs = append(errs, field.NotSupported(path.Child("method"), st.Method, []string{
			string(rolloutv1alpha1.StatisticalMethodMannWhitneyU), string(rolloutv1alpha1.StatisticalMethodWelchT),
		}))
	}
	switch st.Direction {
	case "", rolloutv1alpha1.StatisticalDirectionLowerIsBetter, rolloutv1alpha1.StatisticalDirectionHigherIsBetter,
		rolloutv1alpha1.StatisticalDirectionTwoSided:
	default:
		errs = append(errs, field.NotSupported(path.Child("direction"), st.Direction, []string{
			string(rolloutv1alpha1.StatisticalDirectionLowerIsBetter),
			string(rolloutv1alpha1.StatisticalDirectionHigherIsBetter),
			string(rolloutv1alpha1.StatisticalDirectionTwoSided),
		}))
	}
	if st.Alpha != nil {
		if v, err := parseFiniteFloat(*st.Alpha); err != nil {
			errs = append(errs, field.Invalid(path.Child("alpha"), *st.Alpha, err.Error()))
		} else if v <= 0 || v > 0.5 {
			errs = append(errs, field.Invalid(path.Child("alpha"), *st.Alpha, "alpha must be in (0, 0.5]"))
		}
	}
	if st.MinSamples != 0 && st.MinSamples < 2 {
		errs = append(errs, field.Invalid(path.Child("minSamples"), st.MinSamples, "minSamples must be at least 2"))
	}
	if st.MinEffectSize != nil {
		if v, err := parseFiniteFloat(*st.MinEffectSize); err != nil {
			errs = append(errs, field.Invalid(path.Child("minEffectSize"), *st.MinEffectSize, err.Error()))
		} else if v < 0 {
			errs = append(errs, field.Invalid(path.Child("minEffectSize"), *st.MinEffectSize, "minEffectSize must be >= 0"))
		}
	}
	for name, raw := range map[string]string{"rangeWindow": st.RangeWindow, "rangeStep": st.RangeStep} {
		if raw == "" {
			continue
		}
		if d, err := time.ParseDuration(raw); err != nil || d <= 0 {
			errs = append(errs, field.Invalid(path.Child(name), raw, "must be a positive Go duration such as 5m or 15s"))
		}
	}
	return errs
}
