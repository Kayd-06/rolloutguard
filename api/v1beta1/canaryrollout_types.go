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
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="targetRef is immutable once created"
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
// +kubebuilder:validation:XValidation:rule="!has(self.headerRouting) || has(self.httpRouteRef)",message="headerRouting requires httpRouteRef"
// +kubebuilder:validation:XValidation:rule="!has(self.mirror) || !has(self.mirror.enabled) || !self.mirror.enabled || has(self.httpRouteRef)",message="mirror requires httpRouteRef"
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

	// Mirror optionally configures Gateway API traffic mirroring (RequestMirror), copying a
	// percentage of live requests to the canary Service without changing the weighted split.
	// Combined with a 0% step this enables dark launches that exercise the canary with real
	// production traffic before any user receives a canary response. Requires HTTPRouteRef.
	// +optional
	Mirror *TrafficMirrorSpec `json:"mirror,omitempty"`

	// HeaderRouting optionally routes requests matching an HTTP header directly to the canary
	// Service (100% weight), enabling QA testing and dark launches at 0% public traffic weight.
	// Requires HTTPRouteRef to be set.
	// +optional
	HeaderRouting *HeaderRoutingSpec `json:"headerRouting,omitempty"`
}

// TrafficMirrorSpec configures Gateway API RequestMirror filters that shadow live traffic to the canary Service.
type TrafficMirrorSpec struct {
	// Enabled turns traffic mirroring on. When false, any RolloutGuard-managed RequestMirror filter is removed.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Percent is the percentage of requests (1-100) mirrored to the canary Service.
	// When omitted, 100% of requests are mirrored.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=100
	// +optional
	Percent *int32 `json:"percent,omitempty"`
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

// NotificationEvent is a rollout lifecycle event that can be delivered to a notification webhook.
// +kubebuilder:validation:Enum=RolloutStarted;StepPromoted;ManualGateWaiting;RolloutCompleted;RolloutRolledBack;RolloutAborted
type NotificationEvent string

// Lifecycle events delivered to notification webhooks.
const (
	// EventRolloutStarted is emitted when a rollout cycle finishes initialization and begins shifting traffic.
	EventRolloutStarted NotificationEvent = "RolloutStarted"
	// EventStepPromoted is emitted when a rollout advances past a step.
	EventStepPromoted NotificationEvent = "StepPromoted"
	// EventManualGateWaiting is emitted when a rollout starts waiting at a manual approval gate.
	EventManualGateWaiting NotificationEvent = "ManualGateWaiting"
	// EventRolloutCompleted is emitted when a rollout completes and the canary image is promoted.
	EventRolloutCompleted NotificationEvent = "RolloutCompleted"
	// EventRolloutRolledBack is emitted when a rollout is automatically rolled back (for example, on SLO breach).
	EventRolloutRolledBack NotificationEvent = "RolloutRolledBack"
	// EventRolloutAborted is emitted when a rollout is rolled back because of spec.abort.
	EventRolloutAborted NotificationEvent = "RolloutAborted"
)

// WebhookSecretRef references a key in a Secret in the CanaryRollout namespace used to HMAC-sign webhook deliveries.
type WebhookSecretRef struct {
	// Name of the Secret containing the signing key.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key within the Secret data containing the HMAC-SHA256 signing key.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// WebhookNotificationSpec configures a single HTTP webhook endpoint receiving rollout lifecycle events.
// +kubebuilder:validation:XValidation:rule="self.url.startsWith('http://') || self.url.startsWith('https://')",message="webhook url must start with http:// or https://"
type WebhookNotificationSpec struct {
	// Name uniquely identifies this webhook within the CanaryRollout.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// URL is the http:// or https:// endpoint that receives HTTP POST deliveries.
	// +kubebuilder:validation:MinLength=1
	URL string `json:"url"`

	// SecretRef optionally references the HMAC-SHA256 signing key. When omitted, deliveries are unsigned.
	// +optional
	SecretRef *WebhookSecretRef `json:"secretRef,omitempty"`

	// Events lists the lifecycle events this webhook subscribes to. When empty, all events are delivered.
	// +optional
	// +listType=set
	Events []NotificationEvent `json:"events,omitempty"`

	// TimeoutSeconds is the per-attempt HTTP timeout for this webhook (1-30). Defaults to 5.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=30
	// +kubebuilder:default=5
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`
}

// NotificationsSpec configures outbound notifications for rollout lifecycle events.
type NotificationsSpec struct {
	// Webhooks lists HTTP webhook endpoints notified on rollout lifecycle events.
	// +optional
	Webhooks []WebhookNotificationSpec `json:"webhooks,omitempty"`
}

// RolloutOutcome is the terminal outcome of a completed rollout cycle recorded in revision history.
// +kubebuilder:validation:Enum=Completed;RolledBack;Aborted
type RolloutOutcome string

// Terminal rollout outcomes recorded in status.history.
const (
	// OutcomeCompleted indicates the canary image was promoted to the stable Deployment.
	OutcomeCompleted RolloutOutcome = "Completed"
	// OutcomeRolledBack indicates the rollout was automatically rolled back to the stable image.
	OutcomeRolledBack RolloutOutcome = "RolledBack"
	// OutcomeAborted indicates the rollout was rolled back because spec.abort was set.
	OutcomeAborted RolloutOutcome = "Aborted"
)

// RolloutHistoryEntry records one terminal rollout cycle in status.history.
type RolloutHistoryEntry struct {
	// Revision is the monotonically increasing revision number of this rollout cycle (starting at 1).
	Revision int64 `json:"revision"`

	// Image is the canary (target) image of this rollout cycle.
	Image string `json:"image"`

	// PreviousImage is the stable image that was running before this rollout cycle.
	// +optional
	PreviousImage string `json:"previousImage,omitempty"`

	// Outcome is the terminal outcome of the rollout cycle.
	Outcome RolloutOutcome `json:"outcome"`

	// StartedAt is the time the rollout cycle started.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// FinishedAt is the time the rollout cycle reached its terminal outcome.
	FinishedAt metav1.Time `json:"finishedAt"`

	// FinalStepIndex is the zero-based step index at which the rollout cycle finished.
	FinalStepIndex int32 `json:"finalStepIndex"`

	// Reason is a short machine-readable reason for the outcome.
	// +optional
	Reason string `json:"reason,omitempty"`

	// Message is a human-readable description of the outcome.
	// +optional
	Message string `json:"message,omitempty"`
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

	// Notifications optionally configures HTTP webhook alerts for rollout lifecycle events.
	// +optional
	Notifications *NotificationsSpec `json:"notifications,omitempty"`

	// RevisionHistoryLimit is the maximum number of terminal rollout cycles retained in status.history (1-50).
	// Defaults to 10. The most recent entries are kept.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50
	// +kubebuilder:default=10
	// +optional
	RevisionHistoryLimit *int32 `json:"revisionHistoryLimit,omitempty"`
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

	// LastStatisticalAnalysis records the statistical canary analysis details of the most recent evaluation
	// of a MetricTemplate with spec.statistical set. It is cleared when a new rollout cycle starts.
	// +optional
	LastStatisticalAnalysis *StatisticalAnalysisResult `json:"lastStatisticalAnalysis,omitempty"`

	// WaitingForApproval is true when the rollout is held at a step's manual approval gate
	// awaiting `kubectl rolloutguard promote`.
	// +optional
	WaitingForApproval bool `json:"waitingForApproval,omitempty"`
	// History records the most recent terminal rollout cycles (Completed, RolledBack, or Aborted),
	// oldest first, bounded by spec.revisionHistoryLimit.
	// +optional
	History []RolloutHistoryEntry `json:"history,omitempty"`

	// Conditions represent the latest available observations of the rollout's state.
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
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

// StatisticalAnalysisResult records the outcome of a statistical canary analysis evaluation.
type StatisticalAnalysisResult struct {
	// Template is the MetricTemplate that produced this result.
	// +optional
	Template string `json:"template,omitempty"`

	// Method is the hypothesis test used (mannWhitneyU or welchT).
	// +optional
	Method string `json:"method,omitempty"`

	// Direction is the tested direction (lowerIsBetter, higherIsBetter, or twoSided).
	// +optional
	Direction string `json:"direction,omitempty"`

	// Verdict is Pass, Fail, or Inconclusive.
	// +optional
	Verdict string `json:"verdict,omitempty"`

	// PValue is the p-value of the test, formatted as a decimal string.
	// +optional
	PValue string `json:"pValue,omitempty"`

	// EffectSize is Cliff's delta (mannWhitneyU) or Cohen's d (welchT), formatted as a decimal string.
	// Positive means the canary tends to be higher than the baseline.
	// +optional
	EffectSize string `json:"effectSize,omitempty"`

	// BaselineSamples is the number of finite baseline samples compared.
	// +optional
	BaselineSamples int32 `json:"baselineSamples,omitempty"`

	// CanarySamples is the number of finite canary samples compared.
	// +optional
	CanarySamples int32 `json:"canarySamples,omitempty"`
}
