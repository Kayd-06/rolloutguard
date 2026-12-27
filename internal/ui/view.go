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

package ui

import (
	"context"
	"sort"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	rolloutv1beta1 "github.com/Kayd-06/rolloutguard/api/v1beta1"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

// baselineReplicasAnnotation mirrors controller.BaselineReplicasAnnotation. It is duplicated
// here so the UI package does not depend on the controller package.
const baselineReplicasAnnotation = "rollout.kayd.dev/baseline-replicas"

// Snapshot is the JSON document served by /api/rollouts and streamed over /api/events.
type Snapshot struct {
	// GeneratedAt is when the snapshot was built. It is excluded from change detection.
	GeneratedAt time.Time `json:"generatedAt"`
	// Summary holds counts over the rollouts returned after filtering.
	Summary Summary `json:"summary"`
	// Namespaces lists every namespace that contains a CanaryRollout, before filtering,
	// so the dashboard can populate its namespace filter.
	Namespaces []string `json:"namespaces"`
	// Rollouts is sorted by namespace, then name.
	Rollouts []RolloutView `json:"rollouts"`
}

// Summary counts rollouts by lifecycle state. A rollout can be counted in more than one
// bucket (for example Paused and WaitingApproval).
type Summary struct {
	Total           int            `json:"total"`
	Progressing     int            `json:"progressing"`
	WaitingApproval int            `json:"waitingApproval"`
	Paused          int            `json:"paused"`
	Succeeded       int            `json:"succeeded"`
	RolledBack      int            `json:"rolledBack"`
	ByPhase         map[string]int `json:"byPhase"`
}

// StepView is one canary step from spec.steps.
type StepView struct {
	Index      int    `json:"index"`
	SetWeight  int32  `json:"setWeight"`
	Pause      string `json:"pause,omitempty"`
	ManualGate bool   `json:"manualGate,omitempty"`
}

// TrafficView describes the configured traffic routing mechanism.
type TrafficView struct {
	// Mode is "gateway" when spec.trafficRouting.httpRouteRef is set, otherwise "replica".
	Mode            string `json:"mode"`
	Weighted        bool   `json:"weighted"`
	HTTPRoute       string `json:"httpRoute,omitempty"`
	StableService   string `json:"stableService,omitempty"`
	CanaryService   string `json:"canaryService,omitempty"`
	HeaderRouting   bool   `json:"headerRouting"`
	HeaderName      string `json:"headerName,omitempty"`
	HeaderValue     string `json:"headerValue,omitempty"`
	HeaderMatchType string `json:"headerMatchType,omitempty"`
	Mirror          bool   `json:"mirror"`
	MirrorPercent   *int32 `json:"mirrorPercent,omitempty"`
}

// ReplicasView reports replica counts read from the cached stable and canary Deployments.
type ReplicasView struct {
	Stable   *int32 `json:"stable,omitempty"`
	Canary   *int32 `json:"canary,omitempty"`
	Baseline *int32 `json:"baseline,omitempty"`
}

// ConditionView is a compact Kubernetes condition.
type ConditionView struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason,omitempty"`
	Message            string    `json:"message,omitempty"`
	LastTransitionTime time.Time `json:"lastTransitionTime"`
}

// HistoryView is one terminal rollout cycle from status.history.
type HistoryView struct {
	Revision       int64      `json:"revision"`
	Image          string     `json:"image"`
	PreviousImage  string     `json:"previousImage,omitempty"`
	Outcome        string     `json:"outcome"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	FinishedAt     time.Time  `json:"finishedAt"`
	FinalStepIndex int32      `json:"finalStepIndex"`
	Reason         string     `json:"reason,omitempty"`
	Message        string     `json:"message,omitempty"`
}

// StatisticalView mirrors status.lastStatisticalAnalysis.
type StatisticalView struct {
	Template        string `json:"template,omitempty"`
	Method          string `json:"method,omitempty"`
	Direction       string `json:"direction,omitempty"`
	Verdict         string `json:"verdict,omitempty"`
	PValue          string `json:"pValue,omitempty"`
	EffectSize      string `json:"effectSize,omitempty"`
	BaselineSamples int32  `json:"baselineSamples"`
	CanarySamples   int32  `json:"canarySamples"`
}

// BlueGreenView describes the Blue-Green strategy and observed state of a rollout.
type BlueGreenView struct {
	State            string     `json:"state,omitempty"`
	StateLabel       string     `json:"stateLabel,omitempty"`
	ActiveService    string     `json:"activeService,omitempty"`
	PreviewService   string     `json:"previewService,omitempty"`
	ActiveSelector   string     `json:"activeSelector,omitempty"`
	PreviewSelector  string     `json:"previewSelector,omitempty"`
	PreviewReady     bool       `json:"previewReady"`
	AutoPromotion    bool       `json:"autoPromotion"`
	CutoverAt        *time.Time `json:"cutoverAt,omitempty"`
	ScaleDownAt      *time.Time `json:"scaleDownAt,omitempty"`
	ScaleDownSeconds int32      `json:"scaleDownSeconds"`
}

// MetricScoreView is one metric's contribution to a weighted analysis score.
type MetricScoreView struct {
	Name         string `json:"name"`
	Weight       int32  `json:"weight"`
	Critical     bool   `json:"critical,omitempty"`
	Outcome      string `json:"outcome"`
	Contribution int32  `json:"contribution"`
	Message      string `json:"message,omitempty"`
}

// AnalysisScoreView mirrors status.lastAnalysisScore.
type AnalysisScoreView struct {
	Score           string            `json:"score"`
	Verdict         string            `json:"verdict"`
	PassScore       int32             `json:"passScore"`
	MarginalScore   int32             `json:"marginalScore"`
	CriticalFailure bool              `json:"criticalFailure,omitempty"`
	EvaluatedAt     *time.Time        `json:"evaluatedAt,omitempty"`
	Metrics         []MetricScoreView `json:"metrics"`
}

// RolloutView is the compact structured view of one CanaryRollout.
type RolloutView struct {
	Namespace               string             `json:"namespace"`
	Strategy                string             `json:"strategy"`
	BlueGreen               *BlueGreenView     `json:"blueGreen,omitempty"`
	Name                    string             `json:"name"`
	Phase                   string             `json:"phase"`
	TargetDeployment        string             `json:"targetDeployment"`
	StableImage             string             `json:"stableImage,omitempty"`
	CanaryImage             string             `json:"canaryImage"`
	Paused                  bool               `json:"paused"`
	Abort                   bool               `json:"abort"`
	WaitingForApproval      bool               `json:"waitingForApproval"`
	CurrentStepIndex        int32              `json:"currentStepIndex"`
	CurrentWeight           int32              `json:"currentWeight"`
	StepStartedAt           *time.Time         `json:"stepStartedAt,omitempty"`
	FailedChecks            int32              `json:"failedChecks"`
	InconclusiveChecks      int32              `json:"inconclusiveChecks"`
	LastAnalysisMessage     string             `json:"lastAnalysisMessage,omitempty"`
	Steps                   []StepView         `json:"steps"`
	Traffic                 TrafficView        `json:"traffic"`
	Replicas                ReplicasView       `json:"replicas"`
	LastStatisticalAnalysis *StatisticalView   `json:"lastStatisticalAnalysis,omitempty"`
	LastAnalysisScore       *AnalysisScoreView `json:"lastAnalysisScore,omitempty"`
	Conditions              []ConditionView    `json:"conditions"`
	History                 []HistoryView      `json:"history"`
	CreatedAt               time.Time          `json:"createdAt"`
}

func timePtr(t *metav1.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func replicasOf(dep *appsv1.Deployment) *int32 {
	if dep.Spec.Replicas == nil {
		one := int32(1)
		return &one
	}
	v := *dep.Spec.Replicas
	return &v
}

func (s *Server) deploymentReplicas(ctx context.Context, namespace, name string) *int32 {
	var dep appsv1.Deployment
	if err := s.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &dep); err != nil {
		if !apierrors.IsNotFound(err) {
			s.log.V(1).Info("unable to read Deployment replicas for UI", "namespace", namespace, "deployment", name, "error", err.Error())
		}
		return nil
	}
	return replicasOf(&dep)
}

// buildRolloutView converts a CanaryRollout into its UI view.
func (s *Server) buildRolloutView(ctx context.Context, ro *rolloutv1beta1.CanaryRollout) RolloutView {
	v := RolloutView{
		Namespace:           ro.Namespace,
		Name:                ro.Name,
		Phase:               string(ro.Status.Phase),
		Strategy:            "Canary",
		TargetDeployment:    ro.Spec.TargetRef.Name,
		StableImage:         ro.Status.StableImage,
		CanaryImage:         ro.Spec.CanaryImage,
		Paused:              ro.Spec.Paused,
		Abort:               ro.Spec.Abort,
		WaitingForApproval:  ro.Status.WaitingForApproval,
		CurrentStepIndex:    ro.Status.CurrentStepIndex,
		CurrentWeight:       ro.Status.CurrentWeight,
		StepStartedAt:       timePtr(ro.Status.StepStartedAt),
		FailedChecks:        ro.Status.FailedChecks,
		InconclusiveChecks:  ro.Status.InconclusiveChecks,
		LastAnalysisMessage: ro.Status.LastAnalysisMessage,
		Steps:               make([]StepView, 0, len(ro.Spec.Steps)),
		Conditions:          make([]ConditionView, 0, len(ro.Status.Conditions)),
		History:             make([]HistoryView, 0, len(ro.Status.History)),
		CreatedAt:           ro.CreationTimestamp.UTC(),
	}
	if ro.Status.CanaryImage != "" {
		v.CanaryImage = ro.Status.CanaryImage
	}
	for i, st := range ro.Spec.Steps {
		sv := StepView{Index: i, SetWeight: st.SetWeight, ManualGate: st.ManualGate}
		if st.Pause != nil && st.Pause.Duration > 0 {
			sv.Pause = st.Pause.Duration.String()
		}
		v.Steps = append(v.Steps, sv)
	}

	v.Traffic = TrafficView{Mode: "replica"}
	if tr := ro.Spec.TrafficRouting; tr != nil && tr.HTTPRouteRef != nil {
		v.Traffic.Mode = "gateway"
		v.Traffic.Weighted = true
		ns := tr.HTTPRouteRef.Namespace
		if ns == "" {
			ns = ro.Namespace
		}
		v.Traffic.HTTPRoute = ns + "/" + tr.HTTPRouteRef.Name
		v.Traffic.StableService = tr.StableServiceName
		if v.Traffic.StableService == "" {
			v.Traffic.StableService = ro.Spec.TargetRef.Name
		}
		v.Traffic.CanaryService = tr.CanaryServiceName
		if v.Traffic.CanaryService == "" {
			v.Traffic.CanaryService = ro.Name + "-canary"
		}
		if hr := tr.HeaderRouting; hr != nil {
			v.Traffic.HeaderRouting = true
			v.Traffic.HeaderName = hr.HeaderName
			v.Traffic.HeaderValue = hr.HeaderValue
			v.Traffic.HeaderMatchType = string(hr.MatchType)
			if v.Traffic.HeaderMatchType == "" {
				v.Traffic.HeaderMatchType = string(rolloutv1beta1.HeaderMatchExact)
			}
		}
		if m := tr.Mirror; m != nil && m.Enabled {
			v.Traffic.Mirror = true
			pct := int32(100)
			if m.Percent != nil {
				pct = *m.Percent
			}
			v.Traffic.MirrorPercent = &pct
		}
	}

	if bg := ro.Spec.BlueGreen; bg != nil {
		v.Strategy = "BlueGreen"
		active, preview := traffic.ResolveServiceNames(alphaView(ro))
		if bg.ActiveService != "" {
			active = bg.ActiveService
		}
		if bg.PreviewService != "" {
			preview = bg.PreviewService
		}
		delay := int32(30)
		if bg.ScaleDownDelaySeconds != nil {
			delay = *bg.ScaleDownDelaySeconds
		}
		bv := &BlueGreenView{
			ActiveService:    active,
			PreviewService:   preview,
			AutoPromotion:    bg.AutoPromotionEnabled,
			ScaleDownSeconds: delay,
		}
		if st := ro.Status.BlueGreen; st != nil {
			bv.State = string(st.State)
			bv.StateLabel = blueGreenStateLabel(st.State)
			bv.ActiveSelector = st.ActiveSelector
			bv.PreviewSelector = st.PreviewSelector
			bv.PreviewReady = st.PreviewReady
			bv.CutoverAt = timePtr(st.CutoverAt)
			bv.ScaleDownAt = timePtr(st.ScaleDownAt)
		}
		v.BlueGreen = bv
	}

	v.Replicas.Stable = s.deploymentReplicas(ctx, ro.Namespace, ro.Spec.TargetRef.Name)
	v.Replicas.Canary = s.deploymentReplicas(ctx, ro.Namespace, ro.Name+"-canary")
	if raw, ok := ro.Annotations[baselineReplicasAnnotation]; ok {
		if n, err := strconv.ParseInt(raw, 10, 32); err == nil && n >= 0 {
			b := int32(n)
			v.Replicas.Baseline = &b
		}
	}

	if st := ro.Status.LastStatisticalAnalysis; st != nil {
		v.LastStatisticalAnalysis = &StatisticalView{
			Template:        st.Template,
			Method:          st.Method,
			Direction:       st.Direction,
			Verdict:         st.Verdict,
			PValue:          st.PValue,
			EffectSize:      st.EffectSize,
			BaselineSamples: st.BaselineSamples,
			CanarySamples:   st.CanarySamples,
		}
	}

	if st := ro.Status.LastAnalysisScore; st != nil {
		sv := &AnalysisScoreView{
			Score:           st.Score,
			Verdict:         string(st.Verdict),
			PassScore:       st.PassScore,
			MarginalScore:   st.MarginalScore,
			CriticalFailure: st.CriticalFailure,
			Metrics:         make([]MetricScoreView, 0, len(st.Metrics)),
		}
		if !st.EvaluatedAt.IsZero() {
			t := st.EvaluatedAt.UTC()
			sv.EvaluatedAt = &t
		}
		for _, m := range st.Metrics {
			sv.Metrics = append(sv.Metrics, MetricScoreView{
				Name:         m.Name,
				Weight:       m.Weight,
				Critical:     m.Critical,
				Outcome:      m.Outcome,
				Contribution: m.Contribution,
				Message:      m.Message,
			})
		}
		v.LastAnalysisScore = sv
	}

	conds := append([]metav1.Condition(nil), ro.Status.Conditions...)
	sort.Slice(conds, func(i, j int) bool { return conds[i].Type < conds[j].Type })
	for _, c := range conds {
		v.Conditions = append(v.Conditions, ConditionView{
			Type:               c.Type,
			Status:             string(c.Status),
			Reason:             c.Reason,
			Message:            c.Message,
			LastTransitionTime: c.LastTransitionTime.UTC(),
		})
	}

	// Newest revision first for the timeline.
	for i := len(ro.Status.History) - 1; i >= 0; i-- {
		h := ro.Status.History[i]
		v.History = append(v.History, HistoryView{
			Revision:       h.Revision,
			Image:          h.Image,
			PreviousImage:  h.PreviousImage,
			Outcome:        string(h.Outcome),
			StartedAt:      timePtr(h.StartedAt),
			FinishedAt:     h.FinishedAt.UTC(),
			FinalStepIndex: h.FinalStepIndex,
			Reason:         h.Reason,
			Message:        h.Message,
		})
	}
	return v
}

func summarize(views []RolloutView) Summary {
	sum := Summary{Total: len(views), ByPhase: map[string]int{}}
	for _, v := range views {
		phase := v.Phase
		if phase == "" {
			phase = "Unknown"
		}
		sum.ByPhase[phase]++
		switch rolloutv1beta1.RolloutPhase(v.Phase) {
		case rolloutv1beta1.PhaseInitializing, rolloutv1beta1.PhaseProgressing, rolloutv1beta1.PhaseAnalyzing,
			rolloutv1beta1.PhasePromoting, rolloutv1beta1.PhaseRollingBack:
			sum.Progressing++
		case rolloutv1beta1.PhaseSucceeded:
			sum.Succeeded++
		case rolloutv1beta1.PhaseDegraded:
			sum.RolledBack++
		}
		if v.WaitingForApproval {
			sum.WaitingApproval++
		}
		if v.Paused {
			sum.Paused++
		}
	}
	return sum
}

// buildSnapshot lists CanaryRollouts from the reader and builds a filtered snapshot.
func (s *Server) buildSnapshot(ctx context.Context, namespace, phase string) (*Snapshot, error) {
	var list rolloutv1beta1.CanaryRolloutList
	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := s.reader.List(ctx, &list, opts...); err != nil {
		return nil, err
	}
	sort.Slice(list.Items, func(i, j int) bool {
		a, b := &list.Items[i], &list.Items[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})

	nsSet := map[string]struct{}{}
	snap := &Snapshot{Namespaces: []string{}, Rollouts: []RolloutView{}}
	for i := range list.Items {
		ro := &list.Items[i]
		nsSet[ro.Namespace] = struct{}{}
		if phase != "" && !equalFold(string(ro.Status.Phase), phase) {
			continue
		}
		snap.Rollouts = append(snap.Rollouts, s.buildRolloutView(ctx, ro))
	}
	if namespace != "" {
		// Namespace filtering happens in the List call; collect namespaces cluster-wide for the filter.
		var all rolloutv1beta1.CanaryRolloutList
		if err := s.reader.List(ctx, &all); err != nil {
			return nil, err
		}
		for i := range all.Items {
			nsSet[all.Items[i].Namespace] = struct{}{}
		}
	}
	for ns := range nsSet {
		snap.Namespaces = append(snap.Namespaces, ns)
	}
	sort.Strings(snap.Namespaces)
	snap.Summary = summarize(snap.Rollouts)
	snap.GeneratedAt = s.now().UTC()
	return snap, nil
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func blueGreenStateLabel(state rolloutv1beta1.BlueGreenState) string {
	switch state {
	case rolloutv1beta1.BlueGreenPreviewProvisioning:
		return "Preview Provisioning"
	case rolloutv1beta1.BlueGreenPreviewReady:
		return "Preview Ready"
	case rolloutv1beta1.BlueGreenPrePromotionAnalysis:
		return "Pre-Promotion Analysis"
	case rolloutv1beta1.BlueGreenWaitingApproval:
		return "Waiting Approval"
	case rolloutv1beta1.BlueGreenAutoPromotionDelay:
		return "Auto-Promotion Delay"
	case rolloutv1beta1.BlueGreenScaleDownDelay:
		return "Cutover (Scale-Down Delay)"
	case rolloutv1beta1.BlueGreenFinalizing:
		return "Finalizing"
	case rolloutv1beta1.BlueGreenCompleted:
		return "Completed"
	case rolloutv1beta1.BlueGreenRolledBack:
		return "Rolled Back"
	default:
		return string(state)
	}
}

// alphaView adapts a v1beta1 rollout for helpers defined on the identical v1alpha1 schema.
func alphaView(ro *rolloutv1beta1.CanaryRollout) *rolloutv1alpha1.CanaryRollout {
	out := &rolloutv1alpha1.CanaryRollout{}
	out.Name, out.Namespace = ro.Name, ro.Namespace
	out.Spec.TargetRef.Name = ro.Spec.TargetRef.Name
	if tr := ro.Spec.TrafficRouting; tr != nil {
		out.Spec.TrafficRouting = &rolloutv1alpha1.TrafficRoutingSpec{
			StableServiceName: tr.StableServiceName,
			CanaryServiceName: tr.CanaryServiceName,
		}
	}
	return out
}
