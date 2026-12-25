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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MetricProvider defines the backend used to evaluate a MetricTemplate.
// +kubebuilder:validation:Enum=prometheus;http
type MetricProvider string

// Supported metric evaluation providers for MetricTemplate.Spec.Provider.
const (
	MetricProviderPrometheus MetricProvider = "prometheus"
	MetricProviderHTTP       MetricProvider = "http"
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

// MetricTemplateSpec defines a reusable SLO metric check template.
type MetricTemplateSpec struct {
	// Provider selects the metric evaluation backend ("prometheus" or "http").
	Provider MetricProvider `json:"provider"`

	// Prometheus configures the Prometheus provider when Provider is "prometheus".
	// +optional
	Prometheus *PrometheusProviderSpec `json:"prometheus,omitempty"`

	// HTTP configures the HTTP probe provider when Provider is "http".
	// +optional
	HTTP *HTTPProviderSpec `json:"http,omitempty"`

	// SuccessCondition defines numeric thresholds for evaluating metric values.
	// +optional
	SuccessCondition *SuccessConditionSpec `json:"successCondition,omitempty"`

	// Interval specifies how frequently to evaluate this metric during analysis.
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`

	// FailureLimit specifies how many consecutive failures are tolerated before failing the check.
	// +kubebuilder:validation:Minimum=1
	// +optional
	FailureLimit int32 `json:"failureLimit,omitempty"`
}

// +kubebuilder:object:root=true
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
