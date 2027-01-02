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

	// Weight is the relative importance (1-100) of this metric in Kayenta-style weighted scoring.
	// Defaults to 1. Only used when the enclosing analysis configuration sets scoring;
	// otherwise every metric must pass individually.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=1
	// +optional
	Weight *int32 `json:"weight,omitempty"`

	// Critical marks this metric as critical for weighted scoring. When a critical metric fails,
	// the aggregate verdict is Fail regardless of the weighted score (Kayenta critical-metric semantics).
	// Only used when the enclosing analysis configuration sets scoring.
	// +optional
	Critical bool `json:"critical,omitempty"`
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

	// Scoring optionally enables Kayenta-style weighted multi-metric scoring across Templates.
	// When omitted, every template must pass individually (the default, backward-compatible behavior).
	// +optional
	Scoring *ScoringSpec `json:"scoring,omitempty"`
}

// InconclusivePolicy controls how inconclusive metric results affect a weighted score.
// +kubebuilder:validation:Enum=Exclude;CountAsZero
type InconclusivePolicy string

// Inconclusive policies for weighted scoring.
const (
	// InconclusivePolicyExclude omits inconclusive metrics from both the numerator and the
	// denominator of the weighted score (default).
	InconclusivePolicyExclude InconclusivePolicy = "Exclude"
	// InconclusivePolicyCountAsZero keeps an inconclusive metric's weight in the denominator
	// but adds nothing to the numerator, lowering the score.
	InconclusivePolicyCountAsZero InconclusivePolicy = "CountAsZero"
)

// ScoringSpec configures Kayenta-style weighted multi-metric canary scoring.
// Each metric contributes its weight when it passes and nothing when it fails; the score is
// 100 * (sum of weights of passing metrics) / (sum of weights of scored metrics).
// +kubebuilder:validation:XValidation:rule="!has(self.marginalScore) || !has(self.passScore) || self.marginalScore <= self.passScore",message="marginalScore must be <= passScore"
type ScoringSpec struct {
	// PassScore is the minimum weighted score (0-100) required to pass the analysis. Defaults to 80.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=80
	// +optional
	PassScore *int32 `json:"passScore,omitempty"`

	// MarginalScore is the minimum weighted score (0-100) treated as marginal instead of failed.
	// A marginal verdict holds the current step and counts against inconclusiveLimit (or against
	// failureLimit when inconclusiveLimit is unset), exactly like an inconclusive check.
	// Must be <= passScore. Defaults to 60.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=60
	// +optional
	MarginalScore *int32 `json:"marginalScore,omitempty"`

	// InconclusivePolicy controls how inconclusive metrics (for example empty Prometheus vectors)
	// affect the score: Exclude (default) removes them from the denominator, CountAsZero keeps
	// their weight in the denominator with zero contribution. When every metric is inconclusive,
	// the evaluation is inconclusive regardless of policy.
	// +kubebuilder:default=Exclude
	// +optional
	InconclusivePolicy InconclusivePolicy `json:"inconclusivePolicy,omitempty"`
}

// ScoreVerdict is the aggregate verdict of a weighted multi-metric analysis evaluation.
// +kubebuilder:validation:Enum=Pass;Marginal;Fail
type ScoreVerdict string

// Aggregate weighted scoring verdicts.
const (
	// ScoreVerdictPass means the weighted score is >= passScore and no critical metric failed.
	ScoreVerdictPass ScoreVerdict = "Pass"
	// ScoreVerdictMarginal means the weighted score is >= marginalScore but < passScore,
	// or every metric was inconclusive.
	ScoreVerdictMarginal ScoreVerdict = "Marginal"
	// ScoreVerdictFail means the weighted score is < marginalScore or a critical metric failed.
	ScoreVerdictFail ScoreVerdict = "Fail"
)

// MetricScoreStatus records one metric's contribution to a weighted analysis score.
type MetricScoreStatus struct {
	// Name is the MetricTemplate name.
	Name string `json:"name"`

	// Weight is the effective weight of the metric (default 1).
	Weight int32 `json:"weight"`

	// Critical is true when the metric is marked critical.
	// +optional
	Critical bool `json:"critical,omitempty"`

	// Outcome is Pass, Fail, Inconclusive, or Pending.
	Outcome string `json:"outcome"`

	// Contribution is the number of weighted points (0..weight) this metric added to the score numerator.
	Contribution int32 `json:"contribution"`

	// Message is the metric evaluation message.
	// +optional
	Message string `json:"message,omitempty"`
}

// AnalysisScoreStatus records the most recent weighted multi-metric analysis score.
type AnalysisScoreStatus struct {
	// Score is the weighted score (0-100), formatted as a decimal string with up to two decimals.
	Score string `json:"score"`

	// Verdict is Pass, Marginal, or Fail.
	Verdict ScoreVerdict `json:"verdict"`

	// PassScore is the effective pass threshold used for this evaluation.
	PassScore int32 `json:"passScore"`

	// MarginalScore is the effective marginal threshold used for this evaluation.
	MarginalScore int32 `json:"marginalScore"`

	// CriticalFailure is true when a critical metric failed and forced the verdict to Fail.
	// +optional
	CriticalFailure bool `json:"criticalFailure,omitempty"`

	// EvaluatedAt is the time of the evaluation.
	// +optional
	EvaluatedAt metav1.Time `json:"evaluatedAt,omitempty"`

	// Metrics lists each metric's weight, outcome, and contribution, in spec order.
	// +optional
	Metrics []MetricScoreStatus `json:"metrics,omitempty"`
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
// +kubebuilder:validation:XValidation:rule="has(self.blueGreen) || (has(self.steps) && size(self.steps) > 0)",message="steps is required unless spec.blueGreen is set"
// +kubebuilder:validation:XValidation:rule="!has(self.blueGreen) || !has(self.steps) || size(self.steps) == 0",message="spec.blueGreen and spec.steps are mutually exclusive"
type CanaryRolloutSpec struct {
	// TargetRef identifies the stable Deployment to progressively roll out.
	TargetRef TargetDeploymentRef `json:"targetRef"`

	// CanaryImage is the candidate container image to roll out progressively.
	// +kubebuilder:validation:MinLength=1
	CanaryImage string `json:"canaryImage"`

	// Steps defines the ordered traffic weights and soak durations for the canary rollout.
	// Required unless spec.blueGreen is set; must be empty when spec.blueGreen is set.
	// +kubebuilder:validation:MinItems=1
	// +optional
	Steps []CanaryStep `json:"steps,omitempty"`

	// TrafficRouting configures the traffic splitting mechanism. Defaults to replica-ratio mode.
	// +optional
	TrafficRouting *TrafficRoutingSpec `json:"trafficRouting,omitempty"`

	// BlueGreen optionally selects the Blue-Green deployment strategy instead of canary steps.
	// Mutually exclusive with spec.steps. When omitted, the rollout uses the canary strategy.
	// +optional
	BlueGreen *BlueGreenSpec `json:"blueGreen,omitempty"`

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

	// LastAnalysisScore records the weighted multi-metric score of the most recent analysis evaluation
	// when the evaluated analysis configuration sets scoring. It is cleared when a new rollout cycle starts.
	// +optional
	LastAnalysisScore *AnalysisScoreStatus `json:"lastAnalysisScore,omitempty"`

	// WaitingForApproval is true when the rollout is held at a step's manual approval gate
	// awaiting `kubectl rolloutguard promote`.
	// +optional
	WaitingForApproval bool `json:"waitingForApproval,omitempty"`
	// History records the most recent terminal rollout cycles (Completed, RolledBack, or Aborted),
	// oldest first, bounded by spec.revisionHistoryLimit.
	// +optional
	History []RolloutHistoryEntry `json:"history,omitempty"`

	// BlueGreen records the observed Blue-Green state when spec.blueGreen is set.
	// +optional
	BlueGreen *BlueGreenStatus `json:"blueGreen,omitempty"`

	// MetricAnalysis records the last evaluated result and consecutive failures of each
	// MetricTemplate in the current analysis stage. It is used when at least one referenced
	// MetricTemplate sets spec.interval or spec.failureLimit.
	// +optional
	MetricAnalysis *MetricAnalysisStatus `json:"metricAnalysis,omitempty"`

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

// BlueGreenSpec configures the Blue-Green deployment strategy (spec.blueGreen).
// When set, the rollout ignores canary steps: the new (green) revision runs as the preview
// Deployment while 100% of live traffic stays on the active (blue) revision. After the preview
// is ready and optional pre-promotion analysis passes, traffic is cut over atomically to green
// (manually via kubectl rolloutguard promote or automatically). The previous active revision
// stays warm for scaleDownDelaySeconds so a failed post-promotion analysis or an abort can
// instantly switch traffic back.
// +kubebuilder:validation:XValidation:rule="!has(self.autoPromotionSeconds) || self.autoPromotionSeconds == 0 || (has(self.autoPromotionEnabled) && self.autoPromotionEnabled)",message="autoPromotionSeconds requires autoPromotionEnabled"
type BlueGreenSpec struct {
	// ActiveService is the Service that receives live production traffic.
	// Defaults to trafficRouting.stableServiceName, or spec.targetRef.name when omitted.
	// Without a Gateway API HTTPRoute, RolloutGuard switches this Service's selector between
	// the active and preview revisions.
	// +optional
	ActiveService string `json:"activeService,omitempty"`

	// PreviewService is the Service used to reach the preview (green) revision before cutover,
	// so operators can test the new revision without exposing it to live traffic.
	// Defaults to trafficRouting.canaryServiceName, or "<rollout-name>-canary" when omitted.
	// +optional
	PreviewService string `json:"previewService,omitempty"`

	// AutoPromotionEnabled automatically cuts traffic over to the preview revision once it is
	// ready and pre-promotion analysis passes. When false (default), the rollout waits for
	// manual promotion via kubectl rolloutguard promote (or annotation
	// rollout.kayd.dev/promote: step|full).
	// +optional
	AutoPromotionEnabled bool `json:"autoPromotionEnabled,omitempty"`

	// AutoPromotionSeconds delays automatic promotion by this many seconds after the preview is
	// ready and pre-promotion analysis passes. Only valid when autoPromotionEnabled is true.
	// +kubebuilder:validation:Minimum=0
	// +optional
	AutoPromotionSeconds *int32 `json:"autoPromotionSeconds,omitempty"`

	// ScaleDownDelaySeconds keeps the previous active revision warm after cutover so an abort or
	// a failed post-promotion analysis can switch traffic back without a cold start. The previous
	// revision is scaled down once the delay elapses. Defaults to 30.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=30
	// +optional
	ScaleDownDelaySeconds *int32 `json:"scaleDownDelaySeconds,omitempty"`

	// PrePromotionAnalysis optionally runs MetricTemplate checks against the preview revision
	// before cutover. On failure the rollout is rolled back without ever sending live traffic
	// to the preview revision.
	// +optional
	PrePromotionAnalysis *AnalysisSpec `json:"prePromotionAnalysis,omitempty"`

	// PostPromotionAnalysis optionally runs MetricTemplate checks during the scaleDownDelaySeconds
	// window after cutover. On failure traffic is instantly switched back to the still-warm
	// previous revision and the rollout is marked Degraded.
	// +optional
	PostPromotionAnalysis *AnalysisSpec `json:"postPromotionAnalysis,omitempty"`
}

// BlueGreenState is the detailed Blue-Green lifecycle state recorded in status.blueGreen.state.
// +kubebuilder:validation:Enum=PreviewProvisioning;PreviewReady;PrePromotionAnalysis;WaitingApproval;AutoPromotionDelay;ScaleDownDelay;Finalizing;Completed;RolledBack
type BlueGreenState string

// Blue-Green lifecycle states.
const (
	// BlueGreenPreviewProvisioning means the preview Deployment is being created or scaled up.
	BlueGreenPreviewProvisioning BlueGreenState = "PreviewProvisioning"
	// BlueGreenPreviewReady means the preview Deployment is available and live traffic is still on active.
	BlueGreenPreviewReady BlueGreenState = "PreviewReady"
	// BlueGreenPrePromotionAnalysis means pre-promotion analysis is running against the preview revision.
	BlueGreenPrePromotionAnalysis BlueGreenState = "PrePromotionAnalysis"
	// BlueGreenWaitingApproval means the rollout is waiting for manual promotion before cutover.
	BlueGreenWaitingApproval BlueGreenState = "WaitingApproval"
	// BlueGreenAutoPromotionDelay means automatic promotion is waiting for autoPromotionSeconds.
	BlueGreenAutoPromotionDelay BlueGreenState = "AutoPromotionDelay"
	// BlueGreenScaleDownDelay means traffic was cut over to green and the previous revision is kept warm.
	BlueGreenScaleDownDelay BlueGreenState = "ScaleDownDelay"
	// BlueGreenFinalizing means the target Deployment is being updated to the new revision before scale-down.
	BlueGreenFinalizing BlueGreenState = "Finalizing"
	// BlueGreenCompleted means the cutover finished and the previous revision was scaled down.
	BlueGreenCompleted BlueGreenState = "Completed"
	// BlueGreenRolledBack means live traffic is back on (or never left) the previous active revision.
	BlueGreenRolledBack BlueGreenState = "RolledBack"
)

// BlueGreenStatus records the observed Blue-Green state of a rollout.
type BlueGreenStatus struct {
	// State is the detailed Blue-Green lifecycle state.
	// +optional
	State BlueGreenState `json:"state,omitempty"`

	// ActiveService is the resolved Service receiving live traffic.
	// +optional
	ActiveService string `json:"activeService,omitempty"`

	// PreviewService is the resolved Service that reaches the preview revision.
	// +optional
	PreviewService string `json:"previewService,omitempty"`

	// ActiveSelector describes which revision the active Service currently selects
	// ("blue" for the previous revision, "green" for the new revision).
	// +optional
	ActiveSelector string `json:"activeSelector,omitempty"`

	// PreviewSelector describes which revision the preview Service selects.
	// +optional
	PreviewSelector string `json:"previewSelector,omitempty"`

	// PreviewReady is true once the preview Deployment is available with the new revision.
	// +optional
	PreviewReady bool `json:"previewReady,omitempty"`

	// PreviewReadyAt is the time the preview Deployment first became available.
	// +optional
	PreviewReadyAt *metav1.Time `json:"previewReadyAt,omitempty"`

	// PromotionApproved is true once manual promotion was requested for this cycle.
	// +optional
	PromotionApproved bool `json:"promotionApproved,omitempty"`

	// CutoverAt is the time live traffic was switched to the preview (green) revision.
	// +optional
	CutoverAt *metav1.Time `json:"cutoverAt,omitempty"`

	// ScaleDownAt is the earliest time the previous active revision may be scaled down.
	// +optional
	ScaleDownAt *metav1.Time `json:"scaleDownAt,omitempty"`
}

// MetricAnalysisStatus stores per-template analysis state for one rollout stage.
type MetricAnalysisStatus struct {
	// Scope identifies the rollout cycle, step, and analysis stage.
	Scope string `json:"scope"`
	// Metrics contains one entry per analysis template reference, in the same order.
	// +optional
	Metrics []MetricCheckStatus `json:"metrics,omitempty"`
}

// MetricCheckStatus stores the latest result and failure count for one MetricTemplate reference.
type MetricCheckStatus struct {
	Name string `json:"name"`
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +optional
	TemplateUID string `json:"templateUID,omitempty"`
	// +optional
	TemplateGeneration int64 `json:"templateGeneration,omitempty"`
	// LastEvaluatedAt is when this metric was last evaluated.
	LastEvaluatedAt metav1.MicroTime `json:"lastEvaluatedAt"`
	// Outcome is Pass, Fail, Inconclusive, or Pending.
	Outcome string `json:"outcome"`
	// +optional
	Message string `json:"message,omitempty"`
	// ConsecutiveFailures counts consecutive failed evaluations for a metric with its own failureLimit.
	// +optional
	ConsecutiveFailures int32 `json:"consecutiveFailures,omitempty"`
	// FailureLimit is the metric's independent failure limit. Zero means the rollout-level limit applies.
	// +optional
	FailureLimit int32 `json:"failureLimit,omitempty"`
	// +optional
	Statistical *StatisticalAnalysisResult `json:"statistical,omitempty"`
}
