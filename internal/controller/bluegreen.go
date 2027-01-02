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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/metrics"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

const (
	// ActiveSelectorAnnotation stores the original selector of the active Service before
	// selector-based Blue-Green switching mutates it, so it can be restored later.
	ActiveSelectorAnnotation = "rollout.kayd.dev/active-service-selector"
	// PreviewSelectorAnnotation stores the original selector of the preview Service.
	PreviewSelectorAnnotation = "rollout.kayd.dev/preview-service-selector"

	// RoleStable is the role label value used by stable workloads in selector-based Blue-Green.
	RoleStable = "stable"

	// RevisionBlue identifies the previous active (blue) revision.
	RevisionBlue = "blue"
	// RevisionGreen identifies the new preview (green) revision.
	RevisionGreen = "green"

	defaultBlueGreenScaleDownDelay = 30 * time.Second
)

// IsBlueGreen reports whether the rollout uses the Blue-Green strategy.
func IsBlueGreen(rollout *rolloutv1alpha1.CanaryRollout) bool {
	return rollout != nil && rollout.Spec.BlueGreen != nil
}

// ResolveBlueGreenServices returns the active and preview Service names for a Blue-Green rollout.
func ResolveBlueGreenServices(rollout *rolloutv1alpha1.CanaryRollout) (active, preview string) {
	stableSvc, canarySvc := traffic.ResolveServiceNames(rollout)
	active, preview = stableSvc, canarySvc
	if bg := rollout.Spec.BlueGreen; bg != nil {
		if bg.ActiveService != "" {
			active = bg.ActiveService
		}
		if bg.PreviewService != "" {
			preview = bg.PreviewService
		}
	}
	return active, preview
}

func blueGreenUsesGateway(rollout *rolloutv1alpha1.CanaryRollout) bool {
	tr := rollout.Spec.TrafficRouting
	return tr != nil && tr.HTTPRouteRef != nil && tr.HTTPRouteRef.Name != ""
}

func scaleDownDelay(rollout *rolloutv1alpha1.CanaryRollout) time.Duration {
	if bg := rollout.Spec.BlueGreen; bg != nil && bg.ScaleDownDelaySeconds != nil && *bg.ScaleDownDelaySeconds >= 0 {
		return time.Duration(*bg.ScaleDownDelaySeconds) * time.Second
	}
	return defaultBlueGreenScaleDownDelay
}

func autoPromotionDelay(rollout *rolloutv1alpha1.CanaryRollout) time.Duration {
	if bg := rollout.Spec.BlueGreen; bg != nil && bg.AutoPromotionSeconds != nil && *bg.AutoPromotionSeconds > 0 {
		return time.Duration(*bg.AutoPromotionSeconds) * time.Second
	}
	return 0
}

func bgStatus(rollout *rolloutv1alpha1.CanaryRollout) *rolloutv1alpha1.BlueGreenStatus {
	if rollout.Status.BlueGreen == nil {
		rollout.Status.BlueGreen = &rolloutv1alpha1.BlueGreenStatus{}
	}
	active, preview := ResolveBlueGreenServices(rollout)
	rollout.Status.BlueGreen.ActiveService = active
	rollout.Status.BlueGreen.PreviewService = preview
	return rollout.Status.BlueGreen
}

func setBGState(rollout *rolloutv1alpha1.CanaryRollout, state rolloutv1alpha1.BlueGreenState) {
	bgStatus(rollout).State = state
}

func bgState(rollout *rolloutv1alpha1.CanaryRollout) rolloutv1alpha1.BlueGreenState {
	if rollout.Status.BlueGreen == nil {
		return ""
	}
	return rollout.Status.BlueGreen.State
}

// bgCutOver reports whether live traffic was switched to green in the current cycle.
func bgCutOver(rollout *rolloutv1alpha1.CanaryRollout) bool {
	return rollout.Status.BlueGreen != nil && rollout.Status.BlueGreen.CutoverAt != nil
}

func (r *CanaryRolloutReconciler) getDeployment(ctx context.Context, namespace, name string) (*appsv1.Deployment, error) {
	var dep appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &dep); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &dep, nil
}

func (r *CanaryRolloutReconciler) scaleDeployment(ctx context.Context, dep *appsv1.Deployment, replicas int32) error {
	if dep == nil || (dep.Spec.Replicas != nil && *dep.Spec.Replicas == replicas) {
		return nil
	}
	updated := dep.DeepCopy()
	updated.Spec.Replicas = &replicas
	if err := r.Update(ctx, updated); err != nil {
		return fmt.Errorf("scale deployment %s/%s to %d: %w", dep.Namespace, dep.Name, replicas, err)
	}
	dep.Spec.Replicas = &replicas
	dep.ResourceVersion = updated.ResourceVersion
	dep.Generation = updated.Generation
	return nil
}

// deploymentAvailable reports whether a Deployment has rolled out and made available the desired replicas.
func deploymentAvailable(dep *appsv1.Deployment, desired int32) bool {
	if dep == nil || desired <= 0 {
		return false
	}
	if dep.Status.ObservedGeneration < dep.Generation {
		return false
	}
	return dep.Status.UpdatedReplicas >= desired &&
		dep.Status.AvailableReplicas >= desired &&
		dep.Status.Replicas == dep.Status.UpdatedReplicas
}

func desiredReplicas(dep *appsv1.Deployment) int32 {
	if dep == nil || dep.Spec.Replicas == nil {
		return 1
	}
	return *dep.Spec.Replicas
}

// ---- Traffic switching ----

// setBlueGreenRouteWeights sets the live HTTPRoute split and keeps header routing pointed at the
// preview Service until the rollout finishes.
func (r *CanaryRolloutReconciler) setBlueGreenRouteWeights(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, greenWeight int32) error {
	ref := rollout.Spec.TrafficRouting.HTTPRouteRef
	ns := ref.Namespace
	if ns == "" {
		ns = rollout.Namespace
	}
	key := types.NamespacedName{Namespace: ns, Name: ref.Name}
	var route gatewayv1.HTTPRoute
	if err := r.Get(ctx, key, &route); err != nil {
		return fmt.Errorf("get HTTPRoute %s: %w", key.String(), err)
	}
	stableSvc, canarySvc := traffic.ResolveServiceNames(rollout)
	routeCopy := route.DeepCopy()
	matchedStable, matchedCanary := traffic.ApplyHTTPRouteWeights(routeCopy, stableSvc, canarySvc, 100-greenWeight, greenWeight)
	if !matchedStable || !matchedCanary {
		return fmt.Errorf("HTTPRoute %s missing expected backendRefs (stable=%q matched=%v, canary=%q matched=%v)",
			key.String(), stableSvc, matchedStable, canarySvc, matchedCanary)
	}
	traffic.ApplyHTTPRouteHeaderRule(routeCopy, canarySvc, rollout.Spec.TrafficRouting.HeaderRouting)
	if greenWeight < 100 && rollout.Spec.TrafficRouting.Mirror != nil && rollout.Spec.TrafficRouting.Mirror.Enabled {
		traffic.ApplyHTTPRouteMirror(routeCopy, canarySvc, rollout.Spec.TrafficRouting.Mirror)
	} else {
		traffic.RemoveHTTPRouteMirror(routeCopy, canarySvc)
	}
	if reflect.DeepEqual(route.Spec, routeCopy.Spec) {
		return nil
	}
	if err := r.Update(ctx, routeCopy); err != nil {
		return fmt.Errorf("update HTTPRoute %s weights: %w", key.String(), err)
	}
	return nil
}

func (r *CanaryRolloutReconciler) getService(ctx context.Context, namespace, name string) (*corev1.Service, error) {
	var svc corev1.Service
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &svc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &svc, nil
}

// saveSelectorAnnotation stores a Service selector once on the rollout metadata.
func (r *CanaryRolloutReconciler) saveSelectorAnnotation(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, key string, selector map[string]string) error {
	if rollout.Annotations[key] != "" {
		return nil
	}
	if selector == nil {
		selector = map[string]string{}
	}
	data, err := json.Marshal(selector)
	if err != nil {
		return err
	}
	if rollout.Annotations == nil {
		rollout.Annotations = map[string]string{}
	}
	rollout.Annotations[key] = string(data)
	if err := r.Update(ctx, rollout); err != nil {
		return err
	}
	return nil
}

func savedSelector(rollout *rolloutv1alpha1.CanaryRollout, key string) (map[string]string, bool) {
	raw := rollout.Annotations[key]
	if raw == "" {
		return nil, false
	}
	var sel map[string]string
	if err := json.Unmarshal([]byte(raw), &sel); err != nil {
		return nil, false
	}
	return sel, true
}

func (r *CanaryRolloutReconciler) setServiceSelector(ctx context.Context, svc *corev1.Service, selector map[string]string) error {
	if svc == nil || reflect.DeepEqual(svc.Spec.Selector, selector) {
		return nil
	}
	updated := svc.DeepCopy()
	updated.Spec.Selector = selector
	if err := r.Update(ctx, updated); err != nil {
		return fmt.Errorf("update Service %s/%s selector: %w", svc.Namespace, svc.Name, err)
	}
	svc.Spec.Selector = selector
	svc.ResourceVersion = updated.ResourceVersion
	return nil
}

func copySelector(in map[string]string) map[string]string {
	out := make(map[string]string, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}

// selectorForRevision returns the active Service selector that selects only the given revision.
func selectorForRevision(original map[string]string, revision string) map[string]string {
	sel := copySelector(original)
	if revision == RevisionGreen {
		sel[RoleLabelKey] = RoleCanary
	} else {
		sel[RoleLabelKey] = RoleStable
	}
	return sel
}

// errBlueGreenIsolation is returned when selector-based Blue-Green cannot isolate revisions.
type errBlueGreenIsolation struct{ msg string }

func (e *errBlueGreenIsolation) Error() string { return e.msg }

// switchActiveService points the active Service at the given revision (selector mode).
func (r *CanaryRolloutReconciler) switchActiveService(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment, revision string) error {
	activeName, previewName := ResolveBlueGreenServices(rollout)
	active, err := r.getService(ctx, rollout.Namespace, activeName)
	if err != nil {
		return err
	}
	if active == nil {
		return &errBlueGreenIsolation{msg: fmt.Sprintf("active Service %q not found; Blue-Green without trafficRouting.httpRouteRef switches the active Service selector", activeName)}
	}
	if err := r.saveSelectorAnnotation(ctx, rollout, ActiveSelectorAnnotation, active.Spec.Selector); err != nil {
		return err
	}
	original, _ := savedSelector(rollout, ActiveSelectorAnnotation)
	if stable != nil && stable.Spec.Template.Labels[RoleLabelKey] != RoleStable {
		return &errBlueGreenIsolation{msg: fmt.Sprintf("stable Deployment pods must be labeled %s=%s for selector-based Blue-Green, or configure trafficRouting.httpRouteRef", RoleLabelKey, RoleStable)}
	}
	if err := r.setServiceSelector(ctx, active, selectorForRevision(original, revision)); err != nil {
		return err
	}

	if previewName != "" && previewName != activeName {
		preview, err := r.getService(ctx, rollout.Namespace, previewName)
		if err != nil {
			return err
		}
		if preview != nil {
			if err := r.saveSelectorAnnotation(ctx, rollout, PreviewSelectorAnnotation, preview.Spec.Selector); err != nil {
				return err
			}
			porig, _ := savedSelector(rollout, PreviewSelectorAnnotation)
			if err := r.setServiceSelector(ctx, preview, selectorForRevision(porig, RevisionGreen)); err != nil {
				return err
			}
			bgStatus(rollout).PreviewSelector = RevisionGreen
		}
	}
	bgStatus(rollout).ActiveSelector = revision
	return nil
}

// restoreBlueGreenServices restores original Service selectors saved by selector-based switching.
func (r *CanaryRolloutReconciler) restoreBlueGreenServices(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) error {
	activeName, previewName := ResolveBlueGreenServices(rollout)
	if original, ok := savedSelector(rollout, ActiveSelectorAnnotation); ok {
		active, err := r.getService(ctx, rollout.Namespace, activeName)
		if err != nil {
			return err
		}
		if err := r.setServiceSelector(ctx, active, original); err != nil {
			return err
		}
	}
	if original, ok := savedSelector(rollout, PreviewSelectorAnnotation); ok {
		preview, err := r.getService(ctx, rollout.Namespace, previewName)
		if err != nil {
			return err
		}
		if err := r.setServiceSelector(ctx, preview, original); err != nil {
			return err
		}
	}
	return nil
}

// routeBlueGreenLive sends live traffic to the given revision and keeps both revisions at baseline capacity.
func (r *CanaryRolloutReconciler) routeBlueGreenLive(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable, preview *appsv1.Deployment,
	revision string,
) error {
	baseline := BaselineReplicas(rollout, stable)
	if baseline < 1 {
		baseline = 1
	}
	if err := r.scaleDeployment(ctx, stable, baseline); err != nil {
		return err
	}
	if preview != nil {
		if err := r.scaleDeployment(ctx, preview, baseline); err != nil {
			return err
		}
	}
	if blueGreenUsesGateway(rollout) {
		weight := int32(0)
		if revision == RevisionGreen {
			weight = 100
		}
		if err := r.setBlueGreenRouteWeights(ctx, rollout, weight); err != nil {
			return err
		}
		bgStatus(rollout).ActiveSelector = revision
		bgStatus(rollout).PreviewSelector = RevisionGreen
		return nil
	}
	return r.switchActiveService(ctx, rollout, stable, revision)
}

// finishBlueGreenTraffic returns live traffic to the stable Service/Deployment (which now runs the
// desired image) and scales the preview Deployment to zero.
func (r *CanaryRolloutReconciler) finishBlueGreenTraffic(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable, preview *appsv1.Deployment) error {
	if blueGreenUsesGateway(rollout) {
		if err := r.router().Reset(ctx, rollout, stable, preview); err != nil {
			return err
		}
	} else {
		baseline := BaselineReplicas(rollout, stable)
		if err := r.scaleDeployment(ctx, stable, baseline); err != nil {
			return err
		}
		// Point the active Service back at the stable Deployment before scaling the preview down.
		activeName, _ := ResolveBlueGreenServices(rollout)
		active, err := r.getService(ctx, rollout.Namespace, activeName)
		if err != nil {
			return err
		}
		if original, ok := savedSelector(rollout, ActiveSelectorAnnotation); ok && active != nil {
			if err := r.setServiceSelector(ctx, active, selectorForRevision(original, RevisionBlue)); err != nil {
				return err
			}
		}
		if err := r.scaleDeployment(ctx, preview, 0); err != nil {
			return err
		}
		if err := r.restoreBlueGreenServices(ctx, rollout); err != nil {
			return err
		}
	}
	if rollout.Status.BlueGreen != nil {
		rollout.Status.BlueGreen.ActiveSelector = RevisionBlue
	}
	return nil
}

// ---- State machine ----

func (r *CanaryRolloutReconciler) reconcileBlueGreen(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) (ctrl.Result, error) {
	switch rollout.Status.Phase {
	case rolloutv1alpha1.PhaseInitializing:
		return r.bgInitializing(ctx, rollout, stable)
	case rolloutv1alpha1.PhaseProgressing:
		return r.bgProgressing(ctx, rollout, stable)
	case rolloutv1alpha1.PhaseAnalyzing:
		if bgState(rollout) == rolloutv1alpha1.BlueGreenScaleDownDelay {
			return r.bgScaleDownDelay(ctx, rollout, stable)
		}
		return r.bgPrePromotionAnalysis(ctx, rollout, stable)
	case rolloutv1alpha1.PhasePromoting:
		return r.bgPromoting(ctx, rollout, stable)
	case rolloutv1alpha1.PhaseRollingBack:
		return r.bgRollingBack(ctx, rollout, stable)
	case rolloutv1alpha1.PhaseSucceeded, rolloutv1alpha1.PhaseDegraded:
		return ctrl.Result{}, nil
	default:
		rollout.Status.Phase = rolloutv1alpha1.PhaseInitializing
		if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}
}

func (r *CanaryRolloutReconciler) bgIsolationFailure(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, err error) (ctrl.Result, error) {
	if _, ok := err.(*errBlueGreenIsolation); !ok {
		return ctrl.Result{}, err
	}
	setCondition(rollout, ConditionDegraded, metav1.ConditionTrue, "BlueGreenIsolationUnavailable", err.Error())
	rollout.Status.ObservedGeneration = rollout.Generation
	r.recordEvent(rollout, corev1.EventTypeWarning, "BlueGreenIsolationUnavailable", err.Error())
	if res, uerr := r.updateStatus(ctx, rollout); uerr != nil {
		return res, uerr
	}
	return ctrl.Result{RequeueAfter: missingTargetRequeue}, nil
}

func (r *CanaryRolloutReconciler) bgInitializing(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) (ctrl.Result, error) {
	stableImage, err := getContainerImage(stable, rollout.Spec.TargetRef.ContainerName)
	if err != nil {
		setCondition(rollout, ConditionDegraded, metav1.ConditionTrue, "ContainerNotFound", err.Error())
		rollout.Status.ObservedGeneration = rollout.Generation
		return r.updateStatus(ctx, rollout)
	}
	if rollout.Annotations[BaselineReplicasAnnotation] == "" {
		baseline := int32(1)
		if stable.Spec.Replicas != nil {
			baseline = *stable.Spec.Replicas
		}
		if rollout.Annotations == nil {
			rollout.Annotations = map[string]string{}
		}
		rollout.Annotations[BaselineReplicasAnnotation] = fmt.Sprintf("%d", baseline)
		if err := r.Update(ctx, rollout); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}
	if rollout.Annotations[RolloutStartedAtAnnotation] == "" {
		if marked, err := r.markRolloutCycleStart(ctx, rollout); err != nil {
			return ctrl.Result{}, err
		} else if marked {
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	preview, err := r.ensureCanaryDeployment(ctx, rollout, stable)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Keep live traffic on blue and scale the preview (green) revision up to baseline capacity.
	if err := r.routeBlueGreenLive(ctx, rollout, stable, preview, RevisionBlue); err != nil {
		return r.bgIsolationFailure(ctx, rollout, err)
	}

	rollout.Status.StableImage = stableImage
	rollout.Status.CanaryImage = rollout.Spec.CanaryImage
	rollout.Status.CurrentStepIndex = 0
	rollout.Status.CurrentWeight = 0
	rollout.Status.FailedChecks = 0
	rollout.Status.InconclusiveChecks = 0
	rollout.Status.LastStatisticalAnalysis = nil
	rollout.Status.LastAnalysisScore = nil
	rollout.Status.StepStartedAt = nil
	rollout.Status.BlueGreen = nil
	bgStatus(rollout)
	setBGState(rollout, rolloutv1alpha1.BlueGreenPreviewProvisioning)
	bgStatus(rollout).PreviewReady = false
	clearManualGate(rollout, "Initialized", "Preview Deployment initialized")
	rollout.Status.Phase = rolloutv1alpha1.PhaseProgressing
	rollout.Status.ObservedGeneration = rollout.Generation
	setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "PreviewProvisioning", "Preview Deployment provisioned; live traffic on active revision")
	setCondition(rollout, ConditionReady, metav1.ConditionFalse, "Progressing", "Blue-Green rollout in progress")
	setCondition(rollout, ConditionDegraded, metav1.ConditionFalse, "Healthy", "Rollout is healthy")
	msg := fmt.Sprintf("Initialized preview Deployment %s with image %s; live traffic remains on the active revision", CanaryDeploymentName(rollout.Name), rollout.Spec.CanaryImage)
	r.recordEvent(rollout, corev1.EventTypeNormal, "RolloutInitialized", msg)
	if res, err := r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
		event:   rolloutv1alpha1.EventRolloutStarted,
		reason:  "Initialized",
		message: fmt.Sprintf("Started Blue-Green rollout of %s (active image %s)", rollout.Spec.CanaryImage, stableImage),
	}); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}

func (r *CanaryRolloutReconciler) bgProgressing(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) (ctrl.Result, error) {
	preview, err := r.ensureCanaryDeployment(ctx, rollout, stable)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.routeBlueGreenLive(ctx, rollout, stable, preview, RevisionBlue); err != nil {
		return r.bgIsolationFailure(ctx, rollout, err)
	}
	// Re-read the preview Deployment so its status reflects the latest scale-up.
	if preview, err = r.getDeployment(ctx, rollout.Namespace, CanaryDeploymentName(rollout.Name)); err != nil {
		return ctrl.Result{}, err
	}
	if !deploymentAvailable(preview, desiredReplicas(preview)) {
		if bgState(rollout) != rolloutv1alpha1.BlueGreenPreviewProvisioning {
			setBGState(rollout, rolloutv1alpha1.BlueGreenPreviewProvisioning)
			rollout.Status.ObservedGeneration = rollout.Generation
			if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
				return res, uerr
			}
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	st := bgStatus(rollout)
	st.PreviewReady = true
	if st.PreviewReadyAt == nil {
		now := metav1.NewTime(r.now())
		st.PreviewReadyAt = &now
	}
	r.recordEvent(rollout, corev1.EventTypeNormal, "PreviewReady",
		fmt.Sprintf("Preview revision %s is available via Service/%s", rollout.Spec.CanaryImage, st.PreviewService))

	if bg := rollout.Spec.BlueGreen; bg.PrePromotionAnalysis != nil && len(bg.PrePromotionAnalysis.Templates) > 0 {
		setBGState(rollout, rolloutv1alpha1.BlueGreenPrePromotionAnalysis)
		rollout.Status.Phase = rolloutv1alpha1.PhaseAnalyzing
		rollout.Status.FailedChecks = 0
		rollout.Status.InconclusiveChecks = 0
		now := metav1.NewTime(r.now())
		rollout.Status.StepStartedAt = &now
		rollout.Status.ObservedGeneration = rollout.Generation
		setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "PrePromotionAnalysis", "Running pre-promotion analysis against the preview revision")
		if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
			return res, uerr
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}
	setBGState(rollout, rolloutv1alpha1.BlueGreenPreviewReady)
	return r.bgDecidePromotion(ctx, rollout)
}

// bgDecidePromotion moves a ready preview toward cutover, approval, or the auto-promotion delay.
func (r *CanaryRolloutReconciler) bgDecidePromotion(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) (ctrl.Result, error) {
	bg := rollout.Spec.BlueGreen
	st := bgStatus(rollout)
	rollout.Status.ObservedGeneration = rollout.Generation

	if !bg.AutoPromotionEnabled && !st.PromotionApproved {
		rollout.Status.Phase = rolloutv1alpha1.PhaseAnalyzing
		setBGState(rollout, rolloutv1alpha1.BlueGreenWaitingApproval)
		if !rollout.Status.WaitingForApproval {
			rollout.Status.WaitingForApproval = true
			msg := fmt.Sprintf("Preview revision is ready; waiting for manual promotion via 'kubectl rolloutguard promote %s'", rollout.Name)
			setCondition(rollout, ConditionManualGate, metav1.ConditionTrue, "WaitingForApproval", msg)
			setCondition(rollout, ConditionProgressing, metav1.ConditionFalse, "WaitingForApproval", "Waiting for manual promotion before Blue-Green cutover")
			r.recordEvent(rollout, corev1.EventTypeNormal, "ManualGateWaiting", msg)
			if res, err := r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
				event:   rolloutv1alpha1.EventManualGateWaiting,
				reason:  "WaitingForApproval",
				message: msg,
			}); err != nil || res.RequeueAfter > 0 {
				return res, err
			}
		} else if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		return ctrl.Result{}, nil
	}

	if bg.AutoPromotionEnabled && !st.PromotionApproved {
		if delay := autoPromotionDelay(rollout); delay > 0 {
			if st.State != rolloutv1alpha1.BlueGreenAutoPromotionDelay || rollout.Status.StepStartedAt == nil {
				now := metav1.NewTime(r.now())
				rollout.Status.StepStartedAt = &now
			}
			if elapsed := r.now().Sub(rollout.Status.StepStartedAt.Time); elapsed < delay {
				rollout.Status.Phase = rolloutv1alpha1.PhaseAnalyzing
				setBGState(rollout, rolloutv1alpha1.BlueGreenAutoPromotionDelay)
				if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
					return res, err
				}
				return ctrl.Result{RequeueAfter: delay - elapsed}, nil
			}
		}
	}

	clearManualGate(rollout, "CutoverApproved", "Blue-Green cutover approved")
	rollout.Status.Phase = rolloutv1alpha1.PhasePromoting
	if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}

func analysisFailureLimit(cfg *rolloutv1alpha1.AnalysisSpec) int32 {
	if cfg != nil && cfg.FailureLimit > 0 {
		return cfg.FailureLimit
	}
	return 1
}

func analysisInconclusiveLimit(cfg *rolloutv1alpha1.AnalysisSpec) int32 {
	if cfg != nil && cfg.InconclusiveLimit > 0 {
		return cfg.InconclusiveLimit
	}
	return 0
}

// bgAnalysisOutcome classifies one evaluation: "pass", "fail", or "retry".
func (r *CanaryRolloutReconciler) bgAnalysisOutcome(rollout *rolloutv1alpha1.CanaryRollout, cfg *rolloutv1alpha1.AnalysisSpec, result AnalysisResult, stage string) string {
	if result.Schedule != nil {
		if result.Schedule.Skipped {
			if result.Passed {
				return "pass"
			}
			return "cached"
		}
	}
	rollout.Status.LastAnalysisMessage = result.Message
	rollout.Status.LastStatisticalAnalysis = statisticalStatus(result.Statistical)
	r.recordAnalysisScore(rollout, result)
	if result.Pending {
		return "retry"
	}
	if result.Schedule != nil {
		if result.Passed {
			return "pass"
		}
		rollback, _, _ := r.applyScheduledFailure(rollout, result, analysisFailureLimit(cfg), analysisInconclusiveLimit(cfg), stage+":")
		if rollback {
			return "fail"
		}
		return "retry"
	}
	if result.Inconclusive && analysisInconclusiveLimit(cfg) > 0 {
		rollout.Status.InconclusiveChecks++
		limit := analysisInconclusiveLimit(cfg)
		r.recordEvent(rollout, corev1.EventTypeWarning, "AnalysisInconclusive",
			fmt.Sprintf("%s inconclusive (%d/%d): %s", stage, rollout.Status.InconclusiveChecks, limit, result.Message))
		if rollout.Status.InconclusiveChecks >= limit {
			return "fail"
		}
		return "retry"
	}
	if !result.Passed {
		rollout.Status.FailedChecks++
		limit := analysisFailureLimit(cfg)
		r.recordEvent(rollout, corev1.EventTypeWarning, "AnalysisFailed",
			fmt.Sprintf("%s failed (%d/%d): %s", stage, rollout.Status.FailedChecks, limit, result.Message))
		if rollout.Status.FailedChecks >= limit {
			return "fail"
		}
		return "retry"
	}
	return "pass"
}

func (r *CanaryRolloutReconciler) bgPrePromotionAnalysis(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) (ctrl.Result, error) {
	state := bgState(rollout)
	if state == rolloutv1alpha1.BlueGreenWaitingApproval || state == rolloutv1alpha1.BlueGreenAutoPromotionDelay || state == rolloutv1alpha1.BlueGreenPreviewReady {
		// Keep preview warm and live traffic on blue while waiting.
		preview, err := r.getDeployment(ctx, rollout.Namespace, CanaryDeploymentName(rollout.Name))
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.routeBlueGreenLive(ctx, rollout, stable, preview, RevisionBlue); err != nil {
			return r.bgIsolationFailure(ctx, rollout, err)
		}
		if state == rolloutv1alpha1.BlueGreenWaitingApproval {
			return ctrl.Result{}, nil
		}
		return r.bgDecidePromotion(ctx, rollout)
	}

	cfg := rollout.Spec.BlueGreen.PrePromotionAnalysis
	result, err := r.evaluateConfiguredAnalysis(ctx, rollout, cfg, "bluegreen-pre")
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("evaluate pre-promotion analysis for %s/%s: %w", rollout.Namespace, rollout.Name, err)
	}
	rollout.Status.ObservedGeneration = rollout.Generation
	switch r.bgAnalysisOutcome(rollout, cfg, result, "Pre-promotion analysis") {
	case "cached":
		return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
	case "fail":
		clearManualGate(rollout, "RollbackTriggered", "Pre-promotion analysis failed; rolling back")
		rollout.Status.Phase = rolloutv1alpha1.PhaseRollingBack
		metrics.RecordRollback(rollout.Namespace, rollout.Name, "pre_promotion_analysis")
		setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "PrePromotionAnalysisFailed",
			"Pre-promotion analysis failed; rolling back without shifting live traffic")
		r.recordEvent(rollout, corev1.EventTypeWarning, "RollbackTriggered", "Pre-promotion analysis failed; live traffic stays on the active revision")
		if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
			return res, uerr
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	case "retry":
		if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
			return res, uerr
		}
		return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
	}
	r.recordEvent(rollout, corev1.EventTypeNormal, "PrePromotionAnalysisPassed", result.Message)
	return r.bgDecidePromotion(ctx, rollout)
}

func (r *CanaryRolloutReconciler) bgPromoting(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) (ctrl.Result, error) {
	if bgCutOver(rollout) {
		if bgState(rollout) == rolloutv1alpha1.BlueGreenFinalizing {
			return r.bgFinalize(ctx, rollout, stable)
		}
		rollout.Status.Phase = rolloutv1alpha1.PhaseAnalyzing
		setBGState(rollout, rolloutv1alpha1.BlueGreenScaleDownDelay)
		if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	preview, err := r.getDeployment(ctx, rollout.Namespace, CanaryDeploymentName(rollout.Name))
	if err != nil {
		return ctrl.Result{}, err
	}
	if preview == nil {
		return ctrl.Result{}, fmt.Errorf("preview deployment %s/%s not found during cutover", rollout.Namespace, CanaryDeploymentName(rollout.Name))
	}
	// Atomic cutover: 100% of live traffic moves to green while blue stays warm.
	if err := r.routeBlueGreenLive(ctx, rollout, stable, preview, RevisionGreen); err != nil {
		return r.bgIsolationFailure(ctx, rollout, err)
	}
	now := r.now()
	cut := metav1.NewTime(now)
	down := metav1.NewTime(now.Add(scaleDownDelay(rollout)))
	st := bgStatus(rollout)
	st.CutoverAt = &cut
	st.ScaleDownAt = &down
	st.State = rolloutv1alpha1.BlueGreenScaleDownDelay
	rollout.Status.CurrentWeight = 100
	rollout.Status.FailedChecks = 0
	rollout.Status.InconclusiveChecks = 0
	rollout.Status.StepStartedAt = &cut
	clearManualGate(rollout, "Cutover", "Blue-Green cutover completed")
	rollout.Status.Phase = rolloutv1alpha1.PhaseAnalyzing
	rollout.Status.ObservedGeneration = rollout.Generation
	msg := fmt.Sprintf("Cut over 100%% of live traffic to preview revision %s; previous revision stays warm for %s", rollout.Spec.CanaryImage, scaleDownDelay(rollout))
	setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "Cutover", msg)
	r.recordEvent(rollout, corev1.EventTypeNormal, "BlueGreenCutover", msg)
	metrics.RecordStepPromotion(rollout.Namespace, rollout.Name)
	if res, err := r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
		event:   rolloutv1alpha1.EventStepPromoted,
		reason:  "BlueGreenCutover",
		message: msg,
	}); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}

func (r *CanaryRolloutReconciler) bgScaleDownDelay(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) (ctrl.Result, error) {
	preview, err := r.getDeployment(ctx, rollout.Namespace, CanaryDeploymentName(rollout.Name))
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.routeBlueGreenLive(ctx, rollout, stable, preview, RevisionGreen); err != nil {
		return r.bgIsolationFailure(ctx, rollout, err)
	}

	var postResult *AnalysisResult
	if cfg := rollout.Spec.BlueGreen.PostPromotionAnalysis; cfg != nil && len(cfg.Templates) > 0 {
		result, err := r.evaluateConfiguredAnalysis(ctx, rollout, cfg, "bluegreen-post")
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("evaluate post-promotion analysis for %s/%s: %w", rollout.Namespace, rollout.Name, err)
		}
		rollout.Status.ObservedGeneration = rollout.Generation
		switch r.bgAnalysisOutcome(rollout, cfg, result, "Post-promotion analysis") {
		case "fail":
			rollout.Status.Phase = rolloutv1alpha1.PhaseRollingBack
			metrics.RecordRollback(rollout.Namespace, rollout.Name, "post_promotion_analysis")
			setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "PostPromotionAnalysisFailed",
				"Post-promotion analysis failed; switching traffic back to the warm previous revision")
			r.recordEvent(rollout, corev1.EventTypeWarning, "RollbackTriggered", "Post-promotion analysis failed; switching live traffic back to the previous revision")
			if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
				return res, uerr
			}
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		case "retry":
			if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
				return res, uerr
			}
			return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
		case "cached":
			return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
		}
		// Passed: still honour the scale-down delay, then re-check on the next pass.
		postResult = &result
	}

	st := bgStatus(rollout)
	if st.ScaleDownAt != nil {
		if remaining := st.ScaleDownAt.Sub(r.now()); remaining > 0 {
			if postResult != nil && postResult.Schedule != nil {
				if !postResult.Schedule.Skipped {
					if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
						return res, uerr
					}
				}
				if postResult.Schedule.Timed {
					if next := r.nextAnalysisCheck(*postResult); next < remaining {
						remaining = next
					}
				}
			}
			return ctrl.Result{RequeueAfter: remaining}, nil
		}
	}
	setBGState(rollout, rolloutv1alpha1.BlueGreenFinalizing)
	rollout.Status.Phase = rolloutv1alpha1.PhasePromoting
	rollout.Status.ObservedGeneration = rollout.Generation
	if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}

func (r *CanaryRolloutReconciler) bgFinalize(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) (ctrl.Result, error) {
	current, err := getContainerImage(stable, rollout.Spec.TargetRef.ContainerName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if current != rollout.Spec.CanaryImage {
		updated := stable.DeepCopy()
		if err := setContainerImage(updated, rollout.Spec.TargetRef.ContainerName, rollout.Spec.CanaryImage); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Update(ctx, updated); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
			}
			return ctrl.Result{}, fmt.Errorf("promote target deployment %s/%s image: %w", stable.Namespace, stable.Name, err)
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if !deploymentAvailable(stable, desiredReplicas(stable)) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	preview, err := r.getDeployment(ctx, rollout.Namespace, CanaryDeploymentName(rollout.Name))
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.finishBlueGreenTraffic(ctx, rollout, stable, preview); err != nil {
		return ctrl.Result{}, err
	}

	previous := rollout.Status.StableImage
	rollout.Status.Phase = rolloutv1alpha1.PhaseSucceeded
	rollout.Status.CurrentWeight = 100
	rollout.Status.StableImage = rollout.Spec.CanaryImage
	rollout.Status.StepStartedAt = nil
	rollout.Status.ObservedGeneration = rollout.Generation
	setBGState(rollout, rolloutv1alpha1.BlueGreenCompleted)
	clearManualGate(rollout, "RolloutSucceeded", "Rollout completed")
	msg := fmt.Sprintf("Promoted Deployment %s to %s with Blue-Green cutover", stable.Name, rollout.Spec.CanaryImage)
	setCondition(rollout, ConditionReady, metav1.ConditionTrue, "RolloutSucceeded", msg)
	setCondition(rollout, ConditionProgressing, metav1.ConditionFalse, "RolloutSucceeded", "Blue-Green rollout completed")
	setCondition(rollout, ConditionDegraded, metav1.ConditionFalse, "RolloutSucceeded", "Rollout completed cleanly")
	setCondition(rollout, ConditionPaused, metav1.ConditionFalse, "RolloutSucceeded", "Rollout completed")
	r.recordEvent(rollout, corev1.EventTypeNormal, "RolloutSucceeded", msg)
	r.recordHistory(ctx, rollout, rolloutv1alpha1.OutcomeCompleted, previous, "RolloutSucceeded", msg)
	return r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
		event:   rolloutv1alpha1.EventRolloutCompleted,
		reason:  "RolloutSucceeded",
		message: msg,
	})
}

func (r *CanaryRolloutReconciler) bgRollingBack(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) (ctrl.Result, error) {
	if rollout.Status.StableImage != "" {
		currentImg, err := getContainerImage(stable, rollout.Spec.TargetRef.ContainerName)
		if err == nil && currentImg != rollout.Status.StableImage {
			stableCopy := stable.DeepCopy()
			if err := setContainerImage(stableCopy, rollout.Spec.TargetRef.ContainerName, rollout.Status.StableImage); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.Update(ctx, stableCopy); err != nil {
				if apierrors.IsConflict(err) {
					return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
				}
				return ctrl.Result{}, err
			}
			stable = stableCopy
		}
	}
	preview, err := r.getDeployment(ctx, rollout.Namespace, CanaryDeploymentName(rollout.Name))
	if err != nil {
		return ctrl.Result{}, err
	}
	wasCutOver := bgCutOver(rollout)
	// Instantly return live traffic to blue (still warm if cut over), then scale preview down.
	if blueGreenUsesGateway(rollout) {
		if err := r.router().Reset(ctx, rollout, stable, preview); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		baseline := BaselineReplicas(rollout, stable)
		if err := r.scaleDeployment(ctx, stable, baseline); err != nil {
			return ctrl.Result{}, err
		}
		if _, ok := savedSelector(rollout, ActiveSelectorAnnotation); ok {
			if err := r.switchActiveService(ctx, rollout, stable, RevisionBlue); err != nil {
				if _, iso := err.(*errBlueGreenIsolation); !iso {
					return ctrl.Result{}, err
				}
			}
		}
		if err := r.scaleDeployment(ctx, preview, 0); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.restoreBlueGreenServices(ctx, rollout); err != nil {
			return ctrl.Result{}, err
		}
	}

	rollout.Status.Phase = rolloutv1alpha1.PhaseDegraded
	rollout.Status.CurrentWeight = 0
	rollout.Status.StepStartedAt = nil
	rollout.Status.ObservedGeneration = rollout.Generation
	clearManualGate(rollout, "RolloutRolledBack", "Rollout rolled back")
	st := bgStatus(rollout)
	st.State = rolloutv1alpha1.BlueGreenRolledBack
	st.ActiveSelector = RevisionBlue
	st.PreviewReady = false

	reason := "AnalysisFailed"
	msg := fmt.Sprintf("Rolled back to active image %s after %d failed checks; live traffic is on the active revision", rollout.Status.StableImage, rollout.Status.FailedChecks)
	if wasCutOver {
		msg = fmt.Sprintf("Switched live traffic back to the warm previous revision %s after %d failed post-promotion checks", rollout.Status.StableImage, rollout.Status.FailedChecks)
	}
	if metric := metricRollbackMessage(rollout); metric != "" {
		if wasCutOver {
			msg = fmt.Sprintf("Switched live traffic back to the warm previous revision %s: %s", rollout.Status.StableImage, metric)
		} else {
			msg = fmt.Sprintf("Rolled back to active image %s: %s; live traffic is on the active revision", rollout.Status.StableImage, metric)
		}
	}
	outcome := rolloutv1alpha1.OutcomeRolledBack
	notifyEvent := rolloutv1alpha1.EventRolloutRolledBack
	if rollout.Spec.Abort {
		reason = "RolloutAborted"
		msg = fmt.Sprintf("Rolled back to active image %s due to manual abort", rollout.Status.StableImage)
		outcome = rolloutv1alpha1.OutcomeAborted
		notifyEvent = rolloutv1alpha1.EventRolloutAborted
	}
	setCondition(rollout, ConditionReady, metav1.ConditionFalse, reason, msg)
	setCondition(rollout, ConditionProgressing, metav1.ConditionFalse, reason, "Rollout stopped after rollback")
	setCondition(rollout, ConditionDegraded, metav1.ConditionTrue, reason, msg)
	setCondition(rollout, ConditionPaused, metav1.ConditionFalse, reason, "Rollout rolled back")
	r.recordEvent(rollout, corev1.EventTypeWarning, "RolloutRolledBack", msg)
	r.recordHistory(ctx, rollout, outcome, rollout.Status.StableImage, reason, msg)
	return r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
		event:   notifyEvent,
		reason:  reason,
		message: msg,
	})
}

// reconcileBlueGreenPromote handles the promote annotation for Blue-Green rollouts.
func (r *CanaryRolloutReconciler) reconcileBlueGreenPromote(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, mode string) (ctrl.Result, error) {
	delete(rollout.Annotations, PromoteAnnotation)
	if rollout.Spec.Paused {
		rollout.Spec.Paused = false
	}
	if err := r.Update(ctx, rollout); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		}
		return ctrl.Result{}, err
	}
	if mode != PromoteModeStep && mode != PromoteModeFull {
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}
	if bgCutOver(rollout) || rollout.Status.Phase == rolloutv1alpha1.PhaseSucceeded ||
		rollout.Status.Phase == rolloutv1alpha1.PhaseDegraded || rollout.Status.Phase == rolloutv1alpha1.PhaseRollingBack {
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}
	bgStatus(rollout).PromotionApproved = true
	clearManualGate(rollout, "ManualPromote", "Manual promotion approved")
	setCondition(rollout, ConditionPaused, metav1.ConditionFalse, "ManualPromote", "Unpaused for promotion")
	r.recordEvent(rollout, corev1.EventTypeNormal, "ManualPromote", "Manual promotion approved for Blue-Green cutover")
	if bgState(rollout) == rolloutv1alpha1.BlueGreenWaitingApproval {
		rollout.Status.Phase = rolloutv1alpha1.PhasePromoting
	}
	rollout.Status.ObservedGeneration = rollout.Generation
	if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}
