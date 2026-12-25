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

// RolloutPhase represents the current lifecycle phase of a CanaryRollout.
// +kubebuilder:validation:Enum=Initializing;Progressing;Analyzing;Promoting;RollingBack;Succeeded;Degraded
type RolloutPhase string

// Lifecycle phases for CanaryRollout.Status.Phase.
const (
	PhaseInitializing RolloutPhase = "Initializing"
	PhaseProgressing  RolloutPhase = "Progressing"
	PhaseAnalyzing    RolloutPhase = "Analyzing"
	PhasePromoting    RolloutPhase = "Promoting"
	PhaseRollingBack  RolloutPhase = "RollingBack"
	PhaseSucceeded    RolloutPhase = "Succeeded"
	PhaseDegraded     RolloutPhase = "Degraded"
)

// TargetDeploymentRef identifies the stable Kubernetes Deployment managed by a CanaryRollout.
type TargetDeploymentRef struct {
	// Name is the name of the target Deployment in the same namespace as the CanaryRollout.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// ContainerName optionally selects which container's image to roll out.
	// When omitted, the first container in the Deployment pod template is used.
	// +optional
	ContainerName string `json:"containerName,omitempty"`
}

// CanaryStep defines a single traffic-shifting stage in a canary rollout.
type CanaryStep struct {
	// SetWeight specifies the percentage of traffic (0-100) routed to the canary workload.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	SetWeight int32 `json:"setWeight"`

	// Pause specifies how long to soak at this weight while running SLO checks before advancing.
	// When omitted or zero, the step advances as soon as analysis passes.
	// +optional
	Pause *metav1.Duration `json:"pause,omitempty"`

	// ManualGate holds the rollout indefinitely at this step once any configured soak pause
	// and SLO analysis pass, waiting for explicit operator promotion via
	// `kubectl rolloutguard promote <name>` (or annotation `rollout.kayd.dev/promote: step|full`).
	// +optional
	ManualGate bool `json:"manualGate,omitempty"`
}

// HTTPRouteRef references a Gateway API HTTPRoute used for weighted traffic shifting.
type HTTPRouteRef struct {
	// Name of the HTTPRoute resource.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace of the HTTPRoute resource. Defaults to the CanaryRollout namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// HeaderMatchType specifies how an HTTP header value is matched for canary routing.
// +kubebuilder:validation:Enum=Exact;RegularExpression
type HeaderMatchType string

const (
	// HeaderMatchExact matches the HTTP header value exactly (default).
	HeaderMatchExact HeaderMatchType = "Exact"
	// HeaderMatchRegularExpression matches the HTTP header value using a regular expression.
	HeaderMatchRegularExpression HeaderMatchType = "RegularExpression"
)

// HeaderRoutingSpec configures Gateway API HTTP header-based canary routing.
// When configured, requests carrying the matching header are routed 100% to the canary
// Service while normal public traffic follows the weighted split (including 0% dark launches).
type HeaderRoutingSpec struct {
	// HeaderName is the HTTP header name to match (for example, "X-Canary").
	// +kubebuilder:validation:MinLength=1
	HeaderName string `json:"headerName"`

	// HeaderValue is the expected header value (or regex pattern when MatchType is RegularExpression).
	// +kubebuilder:validation:MinLength=1
	HeaderValue string `json:"headerValue"`

	// MatchType specifies how HeaderValue is matched: Exact (default) or RegularExpression.
	// +kubebuilder:default=Exact
	// +optional
	MatchType HeaderMatchType `json:"matchType,omitempty"`
}

// TrafficRoutingSpec configures how traffic is split between stable and canary workloads.
// When omitted, RolloutGuard defaults to replica-ratio traffic splitting.
type TrafficRoutingSpec struct {
	// HTTPRouteRef optionally references a Gateway API HTTPRoute for weighted traffic routing.
	// +optional
	HTTPRouteRef *HTTPRouteRef `json:"httpRouteRef,omitempty"`

	// StableServiceName is the backend Service name for stable traffic in the HTTPRoute.
	// Defaults to Spec.TargetRef.Name when omitted.
	// +optional
	StableServiceName string `json:"stableServiceName,omitempty"`

	// CanaryServiceName is the backend Service name for canary traffic in the HTTPRoute.
	// Defaults to "<rollout-name>-canary" when omitted.
	// +optional
	CanaryServiceName string `json:"canaryServiceName,omitempty"`

	// HeaderRouting optionally routes requests matching an HTTP header directly to the canary
	// Service (100% weight), enabling QA testing and dark launches at 0% public traffic weight.
	// Requires HTTPRouteRef to be set.
	// +optional
	HeaderRouting *HeaderRoutingSpec `json:"headerRouting,omitempty"`
}

// MetricTemplateRef references a MetricTemplate used as an SLO gate during analysis.
type MetricTemplateRef struct {
	// Name of the MetricTemplate resource.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace of the MetricTemplate resource. Defaults to the CanaryRollout namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// AnalysisSpec configures automated SLO evaluation during canary soak steps.
type AnalysisSpec struct {
	// Templates lists the MetricTemplate resources evaluated at each step.
	// +optional
	Templates []MetricTemplateRef `json:"templates,omitempty"`

	// FailureLimit is the number of failed analysis checks allowed before triggering automatic rollback.
	// +kubebuilder:validation:Minimum=1
	// +optional
	FailureLimit int32 `json:"failureLimit,omitempty"`

	// InconclusiveLimit is the number of inconclusive analysis checks (for example, empty Prometheus
	// vectors while a freshly started canary warms up) allowed before triggering automatic rollback.
	// When omitted or 0, inconclusive evaluations are counted as failures against FailureLimit.
	// +kubebuilder:validation:Minimum=0
	// +optional
	InconclusiveLimit int32 `json:"inconclusiveLimit,omitempty"`
}

// CanaryRolloutSpec defines the desired state of CanaryRollout.
type CanaryRolloutSpec struct {
	// TargetRef identifies the stable Deployment to progressively roll out.
	TargetRef TargetDeploymentRef `json:"targetRef"`

	// CanaryImage is the candidate container image to roll out progressively.
	// +kubebuilder:validation:MinLength=1
	CanaryImage string `json:"canaryImage"`

	// Steps defines the ordered traffic weights and soak durations for the rollout.
	// +kubebuilder:validation:MinItems=1
	Steps []CanaryStep `json:"steps"`

	// TrafficRouting configures the traffic splitting mechanism. Defaults to replica-ratio mode.
	// +optional
	TrafficRouting *TrafficRoutingSpec `json:"trafficRouting,omitempty"`

	// Analysis configures SLO gates evaluated during canary steps.
	// +optional
	Analysis *AnalysisSpec `json:"analysis,omitempty"`

	// Paused halts progression of an active rollout while keeping the current weight intact.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// Abort triggers an immediate rollback to the stable image and marks the rollout Degraded.
	// +optional
	Abort bool `json:"abort,omitempty"`
}

// CanaryRolloutStatus defines the observed state of CanaryRollout.
type CanaryRolloutStatus struct {
	// Phase is the current state machine phase of the rollout.
	// +optional
	Phase RolloutPhase `json:"phase,omitempty"`

	// ObservedGeneration reflects the generation of the most recently observed CanaryRollout spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// CurrentStepIndex is the zero-based index of the currently active step in Spec.Steps.
	// +optional
	CurrentStepIndex int32 `json:"currentStepIndex,omitempty"`

	// CurrentWeight is the current traffic weight percentage routed to the canary workload.
	// +optional
	CurrentWeight int32 `json:"currentWeight,omitempty"`

	// StableImage is the baseline container image captured from the target Deployment.
	// +optional
	StableImage string `json:"stableImage,omitempty"`

	// CanaryImage is the candidate container image currently being rolled out.
	// +optional
	CanaryImage string `json:"canaryImage,omitempty"`

	// StepStartedAt is the timestamp when the current step's weight was applied.
	// +optional
	StepStartedAt *metav1.Time `json:"stepStartedAt,omitempty"`

	// FailedChecks is the cumulative count of failed SLO analysis checks in the current rollout cycle.
	// +optional
	FailedChecks int32 `json:"failedChecks,omitempty"`

	// InconclusiveChecks is the cumulative count of inconclusive SLO analysis checks in the current rollout cycle.
	// +optional
	InconclusiveChecks int32 `json:"inconclusiveChecks,omitempty"`

	// LastAnalysisMessage records a human-readable summary of the most recent SLO analysis evaluation.
	// +optional
	LastAnalysisMessage string `json:"lastAnalysisMessage,omitempty"`

	// WaitingForApproval is true when the rollout is held at a step's manual approval gate
	// awaiting `kubectl rolloutguard promote`.
	// +optional
	WaitingForApproval bool `json:"waitingForApproval,omitempty"`

	// Conditions represent the latest available observations of the rollout's state.
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=cr;rollout
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Weight",type=integer,JSONPath=".status.currentWeight"
// +kubebuilder:printcolumn:name="Step",type=integer,JSONPath=".status.currentStepIndex"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// CanaryRollout is the Schema for the canaryrollouts API.
type CanaryRollout struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CanaryRolloutSpec   `json:"spec,omitempty"`
	Status CanaryRolloutStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// CanaryRolloutList contains a list of CanaryRollout.
type CanaryRolloutList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CanaryRollout `json:"items"`
}
