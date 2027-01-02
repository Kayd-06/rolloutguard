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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MetricProvider defines the backend used to evaluate a MetricTemplate.
// +kubebuilder:validation:Enum=prometheus;http;job
type MetricProvider string

// Supported metric evaluation providers for MetricTemplate.Spec.Provider.
const (
	MetricProviderPrometheus MetricProvider = "prometheus"
	MetricProviderHTTP       MetricProvider = "http"
	// MetricProviderJob runs a Kubernetes Job (for example a smoke or load test) and gates on its exit status.
	MetricProviderJob MetricProvider = "job"
)

// PrometheusProviderSpec configures a PromQL query against a Prometheus server.
type PrometheusProviderSpec struct {
	// Address is the base URL of the Prometheus server (e.g., http://prometheus.monitoring.svc:9090).
	// +kubebuilder:validation:MinLength=1
	Address string `json:"address"`

	// Query is the PromQL expression returning a scalar or single-element vector for the canary workload.
	// +kubebuilder:validation:MinLength=1
	Query string `json:"query"`

	// BaselineQuery is an optional PromQL expression returning a scalar or single-element vector for the
	// stable/baseline workload. When set, RolloutGuard compares Query (canary) against BaselineQuery (stable)
	// using SuccessCondition.MaxDelta and/or SuccessCondition.MaxRatio.
	// +optional
	BaselineQuery string `json:"baselineQuery,omitempty"`
}

// HTTPProviderSpec configures an HTTP health/SLO probe.
type HTTPProviderSpec struct {
	// URL is the target HTTP endpoint to probe.
	// +kubebuilder:validation:MinLength=1
	URL string `json:"url"`

	// Method is the HTTP method to use. Defaults to GET.
	// +optional
	Method string `json:"method,omitempty"`

	// ExpectedStatus is the expected HTTP response status code. Defaults to 200.
	// +kubebuilder:validation:Minimum=100
	// +kubebuilder:validation:Maximum=599
	// +optional
	ExpectedStatus int32 `json:"expectedStatus,omitempty"`

	// Timeout specifies the maximum duration for each HTTP probe request.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// SuccessConditionSpec defines numeric bounds (serialized as decimal strings per Kubernetes API conventions)
// for a passing metric evaluation.
type SuccessConditionSpec struct {
	// MaxValue is the inclusive upper bound for a passing metric value (e.g. "0.05" or "250").
	// +kubebuilder:validation:Pattern=`^-?[0-9]+(\.[0-9]+)?$`
	// +optional
	MaxValue *string `json:"maxValue,omitempty"`

	// MinValue is the inclusive lower bound for a passing metric value (e.g. "0.99").
	// +kubebuilder:validation:Pattern=`^-?[0-9]+(\.[0-9]+)?$`
	// +optional
	MinValue *string `json:"minValue,omitempty"`

	// MaxDelta is the inclusive upper bound on (canaryValue - baselineValue) when Prometheus.BaselineQuery is set
	// (e.g. "0.02" allows canary error rate to exceed stable baseline by at most 0.02).
	// +kubebuilder:validation:Pattern=`^-?[0-9]+(\.[0-9]+)?$`
	// +optional
	MaxDelta *string `json:"maxDelta,omitempty"`

	// MaxRatio is the inclusive upper bound on (canaryValue / baselineValue) when Prometheus.BaselineQuery is set
	// (e.g. "1.25" allows canary latency to be at most 1.25x baseline). Evaluated as canaryValue <= baselineValue * maxRatio.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +optional
	MaxRatio *string `json:"maxRatio,omitempty"`
}

// StatisticalMethod selects the hypothesis test used by statistical canary analysis.
// +kubebuilder:validation:Enum=mannWhitneyU;welchT
type StatisticalMethod string

// Supported statistical methods.
const (
	// StatisticalMethodMannWhitneyU is the rank-based Mann-Whitney U test (effect size: Cliff's delta).
	StatisticalMethodMannWhitneyU StatisticalMethod = "mannWhitneyU"
	// StatisticalMethodWelchT is Welch's unequal-variance t-test (effect size: Cohen's d).
	StatisticalMethodWelchT StatisticalMethod = "welchT"
)

// StatisticalDirection describes which direction of change is treated as a regression.
// +kubebuilder:validation:Enum=lowerIsBetter;higherIsBetter;twoSided
type StatisticalDirection string

// Supported statistical test directions.
const (
	// StatisticalDirectionLowerIsBetter flags the canary when it is significantly higher than the baseline (latency, error rate).
	StatisticalDirectionLowerIsBetter StatisticalDirection = "lowerIsBetter"
	// StatisticalDirectionHigherIsBetter flags the canary when it is significantly lower than the baseline (success rate, throughput).
	StatisticalDirectionHigherIsBetter StatisticalDirection = "higherIsBetter"
	// StatisticalDirectionTwoSided flags a significant shift in either direction.
	StatisticalDirectionTwoSided StatisticalDirection = "twoSided"
)

// StatisticalConfig enables statistical canary analysis for a Prometheus MetricTemplate. Instead of
// comparing single instant-query values against static thresholds, RolloutGuard fetches the distribution
// of samples over RangeWindow with Prometheus query_range for Query (canary) and BaselineQuery (baseline)
// and runs a hypothesis test. Requires provider=prometheus and prometheus.baselineQuery.
// +kubebuilder:validation:XValidation:rule="!has(self.alpha) || (double(self.alpha) > 0.0 && double(self.alpha) <= 0.5)",message="alpha must be in (0, 0.5]"
type StatisticalConfig struct {
	// Method is the hypothesis test: mannWhitneyU (default) or welchT.
	// +kubebuilder:default=mannWhitneyU
	// +optional
	Method StatisticalMethod `json:"method,omitempty"`

	// Direction is lowerIsBetter (default), higherIsBetter, or twoSided.
	// +kubebuilder:default=lowerIsBetter
	// +optional
	Direction StatisticalDirection `json:"direction,omitempty"`

	// Alpha is the significance level as a decimal string in (0, 0.5]. Defaults to "0.05".
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +kubebuilder:default="0.05"
	// +optional
	Alpha *string `json:"alpha,omitempty"`

	// MinSamples is the minimum number of finite samples required in both the baseline and the canary
	// distribution. Below this, the check is inconclusive. Defaults to 10.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:default=10
	// +optional
	MinSamples int32 `json:"minSamples,omitempty"`

	// MinEffectSize is the minimum absolute effect size (Cliff's delta for mannWhitneyU, Cohen's d for welchT)
	// required, together with p < alpha, to declare a regression. This guards against statistically
	// significant but practically irrelevant shifts. "0" (default) disables the guard.
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	// +kubebuilder:default="0"
	// +optional
	MinEffectSize *string `json:"minEffectSize,omitempty"`

	// RangeWindow is how far back query_range looks from the evaluation time. Defaults to "5m".
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
	// +kubebuilder:default="5m"
	// +optional
	RangeWindow string `json:"rangeWindow,omitempty"`

	// RangeStep is the query_range resolution step. Defaults to "15s".
	// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
	// +kubebuilder:default="15s"
	// +optional
	RangeStep string `json:"rangeStep,omitempty"`
}

// MetricTemplateSpec defines a reusable SLO metric check template.
// +kubebuilder:validation:XValidation:rule="self.provider != 'prometheus' || (has(self.prometheus) && has(self.prometheus.query) && size(self.prometheus.query) > 0)",message="prometheus.query is required when provider is prometheus"
// +kubebuilder:validation:XValidation:rule="self.provider != 'http' || (has(self.http) && has(self.http.url) && size(self.http.url) > 0)",message="http.url is required when provider is http"
// +kubebuilder:validation:XValidation:rule="self.provider != 'job' || (has(self.job) && has(self.job.image) && size(self.job.image) > 0)",message="job.image is required when provider is job"
// +kubebuilder:validation:XValidation:rule="!has(self.statistical) || (self.provider == 'prometheus' && has(self.prometheus) && has(self.prometheus.baselineQuery) && size(self.prometheus.baselineQuery) > 0)",message="statistical requires provider prometheus with prometheus.baselineQuery set"
type MetricTemplateSpec struct {
	// Provider selects the metric evaluation backend ("prometheus", "http", or "job").
	Provider MetricProvider `json:"provider"`

	// Prometheus configures the Prometheus provider when Provider is "prometheus".
	// +optional
	Prometheus *PrometheusProviderSpec `json:"prometheus,omitempty"`

	// HTTP configures the HTTP probe provider when Provider is "http".
	// +optional
	HTTP *HTTPProviderSpec `json:"http,omitempty"`

	// Job configures the Kubernetes Job analysis provider when Provider is "job".
	// The check stays pending while the Job runs, passes when the Job succeeds, and fails when the Job fails.
	// +optional
	Job *JobMetricSpec `json:"job,omitempty"`

	// SuccessCondition defines numeric thresholds for evaluating metric values.
	// +optional
	SuccessCondition *SuccessConditionSpec `json:"successCondition,omitempty"`

	// Statistical optionally enables statistical canary analysis (Mann-Whitney U or Welch's t-test) over
	// Prometheus query_range distributions of the canary and baseline queries.
	// +optional
	Statistical *StatisticalConfig `json:"statistical,omitempty"`

	// Interval specifies the minimum time between evaluations of this metric during analysis.
	// Must be a positive duration. When omitted, the controller uses its default of 5 seconds.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="interval must be a positive duration"
	Interval *metav1.Duration `json:"interval,omitempty"`

	// FailureLimit is the number of consecutive failed evaluations of this metric that trigger a rollback.
	// It overrides the CanaryRollout analysis failureLimit for this metric. When omitted, failures count
	// toward the CanaryRollout analysis failureLimit. With weighted scoring, it applies only to critical metrics.
	// +kubebuilder:validation:Minimum=1
	// +optional
	FailureLimit int32 `json:"failureLimit,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:resource:shortName=mt
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=".spec.provider"
// +kubebuilder:printcolumn:name="Interval",type=string,JSONPath=".spec.interval"
// +kubebuilder:printcolumn:name="FailureLimit",type=integer,JSONPath=".spec.failureLimit"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// MetricTemplate is the Schema for the metrictemplates API.
type MetricTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec MetricTemplateSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// MetricTemplateList contains a list of MetricTemplate.
type MetricTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MetricTemplate `json:"items"`
}

// JobEnvVar is an environment variable passed to a Job analysis container.
type JobEnvVar struct {
	// Name of the environment variable.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Value of the environment variable. Supports Go template variables
	// {{.Namespace}}, {{.Rollout}}, {{.CanaryService}}, {{.StableService}}, {{.CanaryImage}}, and {{.StepIndex}}.
	// +optional
	Value string `json:"value,omitempty"`
}

// JobMetricSpec configures a Kubernetes Job executed as an analysis check (smoke tests, k6 load checks,
// integration tests). The Job runs once per rollout cycle and step; the check stays pending while the
// Job is running, passes when the Job succeeds, and fails when the Job fails.
type JobMetricSpec struct {
	// Image is the container image run by the analysis Job.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// Command optionally overrides the container entrypoint.
	// +optional
	Command []string `json:"command,omitempty"`

	// Args optionally overrides the container arguments. Supports Go template variables
	// {{.Namespace}}, {{.Rollout}}, {{.CanaryService}}, {{.StableService}}, {{.CanaryImage}}, and {{.StepIndex}}.
	// +optional
	Args []string `json:"args,omitempty"`

	// Env lists environment variables passed to the container. Values support the same Go template variables as Args.
	// +optional
	Env []JobEnvVar `json:"env,omitempty"`

	// ServiceAccountName optionally sets the ServiceAccount used by the analysis Job pods.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// BackoffLimit is the number of retries before the Job is marked failed (0-6). Defaults to 0 so a
	// failed smoke test fails fast.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=6
	// +kubebuilder:default=0
	// +optional
	BackoffLimit *int32 `json:"backoffLimit,omitempty"`

	// ActiveDeadlineSeconds bounds the Job runtime in seconds (10-3600). Defaults to 120.
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=120
	// +optional
	ActiveDeadlineSeconds *int64 `json:"activeDeadlineSeconds,omitempty"`

	// TTLSecondsAfterFinished is how long finished analysis Jobs are retained before automatic cleanup (0-86400).
	// Defaults to 300.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=86400
	// +kubebuilder:default=300
	// +optional
	TTLSecondsAfterFinished *int32 `json:"ttlSecondsAfterFinished,omitempty"`
}
