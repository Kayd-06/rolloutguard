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
	"fmt"
	"strconv"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
	"github.com/Kayd-06/rolloutguard/internal/analysis"
	"github.com/Kayd-06/rolloutguard/internal/metrics"
	"github.com/Kayd-06/rolloutguard/internal/notify"
	"github.com/Kayd-06/rolloutguard/internal/traffic"
)

const (
	// FinalizerName ensures managed canary resources are cleaned up and stable replicas restored on deletion.
	FinalizerName = "rollout.kayd.dev/finalizer"

	// RoleLabelKey labels managed canary Deployments and their Pods.
	RoleLabelKey = "rollout.kayd.dev/role"
	// RoleCanary is the label value identifying canary workloads.
	RoleCanary = "canary"

	// RolloutLabelKey associates managed canary resources with their owning CanaryRollout.
	RolloutLabelKey = "rollout.kayd.dev/rollout"

	// PromoteAnnotation requests an immediate manual promotion ("step" or "full").
	PromoteAnnotation = "rollout.kayd.dev/promote"
	// PromoteModeStep advances immediately past the current step soak duration.
	PromoteModeStep = "step"
	// PromoteModeFull skips remaining steps and transitions directly to Promoting.
	PromoteModeFull = "full"

	// ConditionReady indicates the rollout has completed and promoted the canary.
	ConditionReady = "Ready"
	// ConditionProgressing indicates the rollout is actively shifting traffic or analyzing.
	ConditionProgressing = "Progressing"
	// ConditionDegraded indicates the rollout failed or was aborted and rolled back.
	ConditionDegraded = "Degraded"
	// ConditionPaused indicates the rollout progression is manually paused.
	ConditionPaused = "Paused"
	// ConditionManualGate indicates the rollout is waiting for manual operator approval at a gate step.
	ConditionManualGate = "ManualGate"

	defaultAnalysisInterval = 5 * time.Second
	missingTargetRequeue    = 5 * time.Second
	shortRequeueDelay       = 10 * time.Millisecond
)

// tracer emits reconciliation spans. It is a no-op unless the manager configures OpenTelemetry.
var tracer = otel.Tracer("github.com/Kayd-06/rolloutguard/internal/controller")

// CanaryRolloutReconciler reconciles a CanaryRollout object through its progressive delivery state machine.
type CanaryRolloutReconciler struct {
	client.Client
	Scheme           *runtime.Scheme
	Recorder         events.EventRecorder
	Router           TrafficRouter
	Analyzer         Analyzer
	Clock            func() time.Time
	AnalysisInterval time.Duration
	// Notifier optionally delivers lifecycle webhook notifications. Nil disables notifications.
	Notifier notify.Notifier
	// MaxConcurrentReconciles bounds concurrent reconciles. Values <= 0 keep the controller-runtime default (1).
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=rollout.kayd.dev,resources=canaryrollouts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rollout.kayd.dev,resources=canaryrollouts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=rollout.kayd.dev,resources=canaryrollouts/finalizers,verbs=update
// +kubebuilder:rbac:groups=rollout.kayd.dev,resources=metrictemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;update;patch

// Reconcile drives a CanaryRollout through:
// Initializing -> Progressing -> Analyzing -> Promoting -> Succeeded
// and RollingBack -> Degraded on abort or SLO failure budget exhaustion.
func (r *CanaryRolloutReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	ctx, span := tracer.Start(ctx, "CanaryRollout.Reconcile", trace.WithAttributes(
		attribute.String("rollout.namespace", req.Namespace),
		attribute.String("rollout.name", req.Name),
	))
	var rollout rolloutv1alpha1.CanaryRollout
	loaded := false
	defer func() {
		if loaded {
			span.SetAttributes(
				attribute.String("rollout.phase", string(rollout.Status.Phase)),
				attribute.Int("rollout.step_index", int(rollout.Status.CurrentStepIndex)),
				attribute.Int("rollout.weight", int(rollout.Status.CurrentWeight)),
			)
		}
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()

	log := logf.FromContext(ctx)

	if err := r.Get(ctx, req.NamespacedName, &rollout); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	loaded = true

	// Handle deletion via finalizer.
	if !rollout.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &rollout)
	}

	// Ensure finalizer is attached before mutating cluster state.
	if !controllerutil.ContainsFinalizer(&rollout, FinalizerName) {
		controllerutil.AddFinalizer(&rollout, FinalizerName)
		if err := r.Update(ctx, &rollout); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	// Fetch the target stable Deployment.
	var stable appsv1.Deployment
	targetKey := types.NamespacedName{Namespace: rollout.Namespace, Name: rollout.Spec.TargetRef.Name}
	if err := r.Get(ctx, targetKey, &stable); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("target Deployment not found; requeuing", "deployment", targetKey.String())
			setCondition(&rollout, ConditionReady, metav1.ConditionFalse, "TargetNotFound",
				fmt.Sprintf("Target Deployment %q not found", targetKey.Name))
			setCondition(&rollout, ConditionDegraded, metav1.ConditionTrue, "TargetNotFound",
				fmt.Sprintf("Target Deployment %q not found", targetKey.Name))
			rollout.Status.ObservedGeneration = rollout.Generation
			r.recordEvent(&rollout, corev1.EventTypeWarning, "TargetNotFound",
				fmt.Sprintf("Target Deployment %q not found", targetKey.Name))
			if res, uerr := r.updateStatus(ctx, &rollout); uerr != nil || res.RequeueAfter > 0 {
				return res, uerr
			}
			return ctrl.Result{RequeueAfter: missingTargetRequeue}, nil
		}
		return ctrl.Result{}, err
	}

	// Start a fresh rollout cycle if CanaryImage changed after reaching a terminal state.
	if ShouldStartNewRollout(&rollout) {
		log.Info("detected new canaryImage after terminal phase; starting fresh rollout",
			"previousImage", rollout.Status.CanaryImage, "newImage", rollout.Spec.CanaryImage)
		rollout.Status.Phase = rolloutv1alpha1.PhaseInitializing
		rollout.Status.CurrentStepIndex = 0
		rollout.Status.CurrentWeight = 0
		rollout.Status.FailedChecks = 0
		rollout.Status.InconclusiveChecks = 0
		rollout.Status.LastAnalysisMessage = ""
		rollout.Status.LastStatisticalAnalysis = nil
		rollout.Status.LastAnalysisScore = nil
		rollout.Status.StepStartedAt = nil
		delete(rollout.Annotations, RolloutStartedAtAnnotation)
		rollout.Status.BlueGreen = nil
		clearManualGate(&rollout, "NewRolloutStarted", "Starting new rollout cycle")
		rollout.Status.CanaryImage = rollout.Spec.CanaryImage
		rollout.Status.ObservedGeneration = rollout.Generation
		setCondition(&rollout, ConditionDegraded, metav1.ConditionFalse, "NewRolloutStarted", "Starting new rollout cycle")
		setCondition(&rollout, ConditionReady, metav1.ConditionFalse, "NewRolloutStarted", "Rollout in progress")
		setCondition(&rollout, ConditionProgressing, metav1.ConditionTrue, "NewRolloutStarted", "Starting new rollout cycle")
		r.recordEvent(&rollout, corev1.EventTypeNormal, "NewRolloutStarted",
			fmt.Sprintf("Starting new canary rollout for image %s", rollout.Spec.CanaryImage))
		// Persist the cleared cycle-start marker (metadata) before resetting status.
		// Update returns the server object, whose status is still terminal, so keep the reset status.
		resetStatus := rollout.Status
		if err := r.Update(ctx, &rollout); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
			}
			return ctrl.Result{}, err
		}
		rollout.Status = resetStatus
		if res, err := r.updateStatus(ctx, &rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	if rollout.Status.Phase == "" {
		rollout.Status.Phase = rolloutv1alpha1.PhaseInitializing
	}

	// Handle manual abort on any non-terminal, non-rolling-back phase.
	if rollout.Spec.Abort &&
		rollout.Status.Phase != rolloutv1alpha1.PhaseRollingBack &&
		rollout.Status.Phase != rolloutv1alpha1.PhaseDegraded &&
		rollout.Status.Phase != rolloutv1alpha1.PhaseSucceeded {
		log.Info("rollout abort requested; transitioning to RollingBack")
		rollout.Status.Phase = rolloutv1alpha1.PhaseRollingBack
		rollout.Status.ObservedGeneration = rollout.Generation
		metrics.RecordRollback(rollout.Namespace, rollout.Name, "abort")
		clearManualGate(&rollout, "RolloutAborted", "Abort overrides manual approval gate")
		setCondition(&rollout, ConditionProgressing, metav1.ConditionTrue, "RolloutAborted", "Abort requested; rolling back to stable")
		setCondition(&rollout, ConditionPaused, metav1.ConditionFalse, "RolloutAborted", "Abort overrides paused state")
		r.recordEvent(&rollout, corev1.EventTypeWarning, "RolloutAborted", "Manual abort requested; rolling back to stable")
		if res, err := r.updateStatus(ctx, &rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	// Handle manual promotion annotation ("step" or "full") on active pre-promotion phases.
	if mode := rollout.Annotations[PromoteAnnotation]; mode != "" {
		if IsBlueGreen(&rollout) {
			return r.reconcileBlueGreenPromote(ctx, &rollout, mode)
		}
		return r.reconcileManualPromote(ctx, &rollout, mode)
	}

	// Handle paused state for active pre-promotion phases.
	if rollout.Spec.Paused && isPausablePhase(rollout.Status.Phase) {
		setCondition(&rollout, ConditionPaused, metav1.ConditionTrue, "RolloutPaused", "Rollout progression is paused")
		setCondition(&rollout, ConditionProgressing, metav1.ConditionFalse, "RolloutPaused", "Rollout progression is paused")
		rollout.Status.ObservedGeneration = rollout.Generation
		r.recordEvent(&rollout, corev1.EventTypeNormal, "RolloutPaused", "Rollout is paused at current step")
		return r.updateStatus(ctx, &rollout)
	}
	if meta.IsStatusConditionTrue(rollout.Status.Conditions, ConditionPaused) {
		setCondition(&rollout, ConditionPaused, metav1.ConditionFalse, "RolloutResumed", "Rollout progression resumed")
		setCondition(&rollout, ConditionProgressing, metav1.ConditionTrue, "RolloutResumed", "Rollout progression resumed")
		rollout.Status.ObservedGeneration = rollout.Generation
		r.recordEvent(&rollout, corev1.EventTypeNormal, "RolloutResumed", "Rollout resumed")
		if res, err := r.updateStatus(ctx, &rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
	} else {
		setCondition(&rollout, ConditionPaused, metav1.ConditionFalse, "RolloutActive", "Rollout is not paused")
	}

	if IsBlueGreen(&rollout) {
		return r.reconcileBlueGreen(ctx, &rollout, &stable)
	}

	switch rollout.Status.Phase {
	case rolloutv1alpha1.PhaseInitializing:
		return r.reconcileInitializing(ctx, &rollout, &stable)
	case rolloutv1alpha1.PhaseProgressing:
		return r.reconcileProgressing(ctx, &rollout, &stable)
	case rolloutv1alpha1.PhaseAnalyzing:
		return r.reconcileAnalyzing(ctx, &rollout)
	case rolloutv1alpha1.PhasePromoting:
		return r.reconcilePromoting(ctx, &rollout, &stable)
	case rolloutv1alpha1.PhaseRollingBack:
		return r.reconcileRollingBack(ctx, &rollout, &stable)
	case rolloutv1alpha1.PhaseSucceeded, rolloutv1alpha1.PhaseDegraded:
		return ctrl.Result{}, nil
	default:
		rollout.Status.Phase = rolloutv1alpha1.PhaseInitializing
		if res, err := r.updateStatus(ctx, &rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}
}

func (r *CanaryRolloutReconciler) reconcileManualPromote(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	mode string,
) (ctrl.Result, error) {
	// Always consume the annotation and unpause if paused.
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

	if !isPausablePhase(rollout.Status.Phase) {
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	switch mode {
	case PromoteModeFull:
		rollout.Status.Phase = rolloutv1alpha1.PhasePromoting
		rollout.Status.StepStartedAt = nil
		rollout.Status.ObservedGeneration = rollout.Generation
		clearManualGate(rollout, "ManualPromote", "Manual full promotion requested")
		setCondition(rollout, ConditionPaused, metav1.ConditionFalse, "ManualPromote", "Unpaused for full promotion")
		setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "ManualPromote", "Manual full promotion requested")
		r.recordEvent(rollout, corev1.EventTypeNormal, "ManualPromote", "Manual full promotion requested; skipping remaining steps")
	case PromoteModeStep:
		clearManualGate(rollout, "ManualPromote", "Manual approval granted; advancing to next step")
		setCondition(rollout, ConditionPaused, metav1.ConditionFalse, "ManualPromote", "Unpaused for step promotion")
		setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "ManualPromote", "Manual step promotion requested")
		promotedStep := false
		if rollout.Status.Phase == rolloutv1alpha1.PhaseAnalyzing {
			promotedStep = true
			metrics.RecordStepPromotion(rollout.Namespace, rollout.Name)
			rollout.Status.CurrentStepIndex++
			rollout.Status.StepStartedAt = nil
			if int(rollout.Status.CurrentStepIndex) >= len(rollout.Spec.Steps) {
				rollout.Status.Phase = rolloutv1alpha1.PhasePromoting
			} else {
				rollout.Status.Phase = rolloutv1alpha1.PhaseProgressing
			}
		}
		rollout.Status.ObservedGeneration = rollout.Generation
		r.recordEvent(rollout, corev1.EventTypeNormal, "ManualPromote", "Manual step promotion requested; advancing to next step")
		if promotedStep {
			rollout.Status.ObservedGeneration = rollout.Generation
			if res, err := r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
				event:   rolloutv1alpha1.EventStepPromoted,
				reason:  "ManualPromote",
				message: fmt.Sprintf("Manual approval advanced the rollout to step index %d", rollout.Status.CurrentStepIndex),
			}); err != nil || res.RequeueAfter > 0 {
				return res, err
			}
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		}
	default:
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}

func (r *CanaryRolloutReconciler) reconcileDelete(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(rollout, FinalizerName) {
		return ctrl.Result{}, nil
	}

	var stable *appsv1.Deployment
	var stableDep appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Namespace: rollout.Namespace, Name: rollout.Spec.TargetRef.Name}, &stableDep); err == nil {
		stable = &stableDep
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	var canary *appsv1.Deployment
	var canaryDep appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Namespace: rollout.Namespace, Name: CanaryDeploymentName(rollout.Name)}, &canaryDep); err == nil {
		canary = &canaryDep
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	if err := r.router().Reset(ctx, rollout, stable, canary); err != nil {
		return ctrl.Result{}, err
	}
	if IsBlueGreen(rollout) && !blueGreenUsesGateway(rollout) {
		if err := r.restoreBlueGreenServices(ctx, rollout); err != nil {
			return ctrl.Result{}, err
		}
	}

	if canary != nil {
		if err := r.Delete(ctx, canary); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}

	metrics.ClearRolloutPhase(rollout.Namespace, rollout.Name)
	controllerutil.RemoveFinalizer(rollout, FinalizerName)
	if err := r.Update(ctx, rollout); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *CanaryRolloutReconciler) reconcileInitializing(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable *appsv1.Deployment,
) (ctrl.Result, error) {
	stableImage, err := getContainerImage(stable, rollout.Spec.TargetRef.ContainerName)
	if err != nil {
		setCondition(rollout, ConditionDegraded, metav1.ConditionTrue, "ContainerNotFound", err.Error())
		setCondition(rollout, ConditionReady, metav1.ConditionFalse, "ContainerNotFound", err.Error())
		rollout.Status.ObservedGeneration = rollout.Generation
		r.recordEvent(rollout, corev1.EventTypeWarning, "ContainerNotFound", err.Error())
		return r.updateStatus(ctx, rollout)
	}

	// Persist baseline replicas in metadata annotation before any traffic shift mutates stable replicas.
	if rollout.Annotations == nil || rollout.Annotations[BaselineReplicasAnnotation] == "" {
		baseline := int32(1)
		if stable.Spec.Replicas != nil {
			baseline = *stable.Spec.Replicas
		}
		if rollout.Annotations == nil {
			rollout.Annotations = map[string]string{}
		}
		rollout.Annotations[BaselineReplicasAnnotation] = strconv.FormatInt(int64(baseline), 10)
		if err := r.Update(ctx, rollout); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	if rollout.Annotations[RolloutStartedAtAnnotation] == "" {
		if _, err := r.markRolloutCycleStart(ctx, rollout); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	if _, err := r.ensureCanaryDeployment(ctx, rollout, stable); err != nil {
		return ctrl.Result{}, err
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
	clearManualGate(rollout, "Initialized", "Canary Deployment initialized")
	rollout.Status.Phase = rolloutv1alpha1.PhaseProgressing
	rollout.Status.ObservedGeneration = rollout.Generation

	setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "Initialized", "Canary Deployment initialized")
	setCondition(rollout, ConditionReady, metav1.ConditionFalse, "Progressing", "Canary rollout in progress")
	setCondition(rollout, ConditionDegraded, metav1.ConditionFalse, "Healthy", "Rollout is healthy")
	r.recordEvent(rollout, corev1.EventTypeNormal, "RolloutInitialized",
		fmt.Sprintf("Initialized canary Deployment %s with image %s", CanaryDeploymentName(rollout.Name), rollout.Spec.CanaryImage))

	if res, err := r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
		event:   rolloutv1alpha1.EventRolloutStarted,
		reason:  "Initialized",
		message: fmt.Sprintf("Started canary rollout of %s (stable image %s)", rollout.Spec.CanaryImage, stableImage),
	}); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}

func (r *CanaryRolloutReconciler) reconcileProgressing(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable *appsv1.Deployment,
) (ctrl.Result, error) {
	canary, err := r.ensureCanaryDeployment(ctx, rollout, stable)
	if err != nil {
		return ctrl.Result{}, err
	}

	if int(rollout.Status.CurrentStepIndex) >= len(rollout.Spec.Steps) {
		rollout.Status.Phase = rolloutv1alpha1.PhasePromoting
		rollout.Status.ObservedGeneration = rollout.Generation
		if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
			return res, uerr
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	step := rollout.Spec.Steps[rollout.Status.CurrentStepIndex]
	if err := r.router().SetWeight(ctx, rollout, stable, canary, step.SetWeight); err != nil {
		return ctrl.Result{}, err
	}

	now := metav1.NewTime(r.now())
	rollout.Status.CurrentWeight = step.SetWeight
	rollout.Status.StepStartedAt = &now
	clearManualGate(rollout, "StepWeightApplied", fmt.Sprintf("Applied step %d with canary weight %d%%", rollout.Status.CurrentStepIndex, step.SetWeight))
	rollout.Status.Phase = rolloutv1alpha1.PhaseAnalyzing
	rollout.Status.ObservedGeneration = rollout.Generation

	setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "StepWeightApplied",
		fmt.Sprintf("Applied step %d with canary weight %d%%", rollout.Status.CurrentStepIndex, step.SetWeight))
	setCondition(rollout, ConditionReady, metav1.ConditionFalse, "Analyzing",
		fmt.Sprintf("Analyzing step %d at %d%% weight", rollout.Status.CurrentStepIndex, step.SetWeight))
	r.recordEvent(rollout, corev1.EventTypeNormal, "StepWeightApplied",
		fmt.Sprintf("Shifted canary weight to %d%% (step %d/%d)", step.SetWeight, rollout.Status.CurrentStepIndex+1, len(rollout.Spec.Steps)))

	if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}

func (r *CanaryRolloutReconciler) reconcileAnalyzing(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
) (ctrl.Result, error) {
	if int(rollout.Status.CurrentStepIndex) >= len(rollout.Spec.Steps) {
		rollout.Status.Phase = rolloutv1alpha1.PhasePromoting
		rollout.Status.ObservedGeneration = rollout.Generation
		if res, err := r.updateStatus(ctx, rollout); err != nil || res.RequeueAfter > 0 {
			return res, err
		}
		return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
	}

	result, err := r.evaluateConfiguredAnalysis(ctx, rollout, rollout.Spec.Analysis, "canary")
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("evaluate analysis for %s/%s: %w", rollout.Namespace, rollout.Name, err)
	}
	if result.Schedule != nil && result.Schedule.Skipped && !result.Passed {
		return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
	}

	if result.Schedule == nil || !result.Schedule.Skipped {
		rollout.Status.LastAnalysisMessage = result.Message
		rollout.Status.LastStatisticalAnalysis = statisticalStatus(result.Statistical)
		r.recordAnalysisScore(rollout, result)
	}

	// Asynchronous checks (Kubernetes Job analysis) still running: stay on this step and poll again
	// after analysisInterval without counting a failure or an inconclusive check.
	if result.Pending {
		rollout.Status.ObservedGeneration = rollout.Generation
		setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "AnalysisPending",
			fmt.Sprintf("Analysis pending at step %d: %s", rollout.Status.CurrentStepIndex, result.Message))
		if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
			return res, uerr
		}
		return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
	}

	if result.Schedule != nil && !result.Passed {
		return r.reconcileScheduledCanaryFailure(ctx, rollout, result)
	}

	if result.Inconclusive && InconclusiveLimitFor(rollout) > 0 {
		rollout.Status.InconclusiveChecks++
		incLimit := InconclusiveLimitFor(rollout)
		rollout.Status.ObservedGeneration = rollout.Generation

		r.recordEvent(rollout, corev1.EventTypeWarning, "AnalysisInconclusive",
			fmt.Sprintf("SLO check inconclusive (%d/%d): %s", rollout.Status.InconclusiveChecks, incLimit, result.Message))

		if rollout.Status.InconclusiveChecks >= incLimit {
			clearManualGate(rollout, "RollbackTriggered", "Inconclusive limit reached; rolling back")
			rollout.Status.Phase = rolloutv1alpha1.PhaseRollingBack
			metrics.RecordRollback(rollout.Namespace, rollout.Name, "inconclusive_limit")
			setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "RollbackTriggered",
				fmt.Sprintf("Inconclusive limit reached (%d/%d): %s", rollout.Status.InconclusiveChecks, incLimit, result.Message))
			r.recordEvent(rollout, corev1.EventTypeWarning, "RollbackTriggered",
				fmt.Sprintf("Inconclusive limit reached (%d/%d); initiating automatic rollback", rollout.Status.InconclusiveChecks, incLimit))
			if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
				return res, uerr
			}
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		}

		if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
			return res, uerr
		}
		return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
	}

	if !result.Passed {
		rollout.Status.FailedChecks++
		limit := FailureLimitFor(rollout)
		rollout.Status.ObservedGeneration = rollout.Generation

		r.recordEvent(rollout, corev1.EventTypeWarning, "AnalysisFailed",
			fmt.Sprintf("SLO check failed (%d/%d): %s", rollout.Status.FailedChecks, limit, result.Message))

		if rollout.Status.FailedChecks >= limit {
			clearManualGate(rollout, "RollbackTriggered", "Failure limit reached; rolling back")
			rollout.Status.Phase = rolloutv1alpha1.PhaseRollingBack
			metrics.RecordRollback(rollout.Namespace, rollout.Name, "slo_breach")
			setCondition(rollout, ConditionProgressing, metav1.ConditionTrue, "RollbackTriggered",
				fmt.Sprintf("Failure limit reached (%d/%d): %s", rollout.Status.FailedChecks, limit, result.Message))
			r.recordEvent(rollout, corev1.EventTypeWarning, "RollbackTriggered",
				fmt.Sprintf("Failure limit reached (%d/%d); initiating automatic rollback", rollout.Status.FailedChecks, limit))
			if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
				return res, uerr
			}
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		}

		if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
			return res, uerr
		}
		return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
	}

	step := rollout.Spec.Steps[rollout.Status.CurrentStepIndex]
	if step.Pause != nil && step.Pause.Duration > 0 && rollout.Status.StepStartedAt != nil {
		elapsed := r.now().Sub(rollout.Status.StepStartedAt.Time)
		if elapsed < step.Pause.Duration {
			remaining := step.Pause.Duration - elapsed
			if result.Schedule != nil {
				if !result.Schedule.Skipped {
					if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
						return res, uerr
					}
				}
				if result.Schedule.Timed {
					if next := r.nextAnalysisCheck(result); next < remaining {
						remaining = next
					}
				}
			}
			return ctrl.Result{RequeueAfter: remaining}, nil
		}
	}

	if step.ManualGate {
		saveScheduledCheck := result.Schedule != nil && !result.Schedule.Skipped && rollout.Status.WaitingForApproval
		if !rollout.Status.WaitingForApproval {
			rollout.Status.WaitingForApproval = true
			rollout.Status.ObservedGeneration = rollout.Generation
			gateMsg := fmt.Sprintf("Step %d/%d (%d%%) passed analysis; waiting for manual approval via 'kubectl rolloutguard promote %s'",
				rollout.Status.CurrentStepIndex+1, len(rollout.Spec.Steps), step.SetWeight, rollout.Name)
			setCondition(rollout, ConditionManualGate, metav1.ConditionTrue, "WaitingForApproval", gateMsg)
			setCondition(rollout, ConditionProgressing, metav1.ConditionFalse, "WaitingForApproval",
				fmt.Sprintf("Waiting for manual approval at step %d/%d (%d%%)", rollout.Status.CurrentStepIndex+1, len(rollout.Spec.Steps), step.SetWeight))
			r.recordEvent(rollout, corev1.EventTypeNormal, "ManualGateWaiting", gateMsg)
			if res, uerr := r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
				event:   rolloutv1alpha1.EventManualGateWaiting,
				reason:  "WaitingForApproval",
				message: gateMsg,
			}); uerr != nil || res.RequeueAfter > 0 {
				return res, uerr
			}
		}
		if rollout.Spec.Analysis != nil && len(rollout.Spec.Analysis.Templates) > 0 {
			if saveScheduledCheck {
				if res, uerr := r.updateStatus(ctx, rollout); uerr != nil || res.RequeueAfter > 0 {
					return res, uerr
				}
			}
			return ctrl.Result{RequeueAfter: r.nextAnalysisCheck(result)}, nil
		}
		return ctrl.Result{}, nil
	}

	if rollout.Spec.Analysis != nil && len(rollout.Spec.Analysis.Templates) > 0 {
		r.recordEvent(rollout, corev1.EventTypeNormal, "AnalysisPassed", result.Message)
	}
	metrics.RecordStepPromotion(rollout.Namespace, rollout.Name)
	rollout.Status.CurrentStepIndex++
	rollout.Status.StepStartedAt = nil
	rollout.Status.ObservedGeneration = rollout.Generation

	if int(rollout.Status.CurrentStepIndex) >= len(rollout.Spec.Steps) {
		rollout.Status.Phase = rolloutv1alpha1.PhasePromoting
	} else {
		rollout.Status.Phase = rolloutv1alpha1.PhaseProgressing
	}

	if res, uerr := r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
		event:   rolloutv1alpha1.EventStepPromoted,
		reason:  "StepPromoted",
		message: fmt.Sprintf("Promoted past step %d; now at step index %d", rollout.Status.CurrentStepIndex-1, rollout.Status.CurrentStepIndex),
	}); uerr != nil || res.RequeueAfter > 0 {
		return res, uerr
	}
	return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
}

func (r *CanaryRolloutReconciler) reconcilePromoting(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable *appsv1.Deployment,
) (ctrl.Result, error) {
	stableCopy := stable.DeepCopy()
	if err := setContainerImage(stableCopy, rollout.Spec.TargetRef.ContainerName, rollout.Spec.CanaryImage); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Update(ctx, stableCopy); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		}
		return ctrl.Result{}, fmt.Errorf("promote target deployment %s/%s image: %w", stable.Namespace, stable.Name, err)
	}
	stable = stableCopy

	var canary *appsv1.Deployment
	var canaryDep appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Namespace: rollout.Namespace, Name: CanaryDeploymentName(rollout.Name)}, &canaryDep); err == nil {
		canary = &canaryDep
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	if err := r.router().Reset(ctx, rollout, stable, canary); err != nil {
		return ctrl.Result{}, err
	}

	previousStableImage := rollout.Status.StableImage
	rollout.Status.Phase = rolloutv1alpha1.PhaseSucceeded
	rollout.Status.CurrentWeight = 100
	rollout.Status.StableImage = rollout.Spec.CanaryImage
	rollout.Status.StepStartedAt = nil
	rollout.Status.ObservedGeneration = rollout.Generation
	clearManualGate(rollout, "RolloutSucceeded", "Rollout completed")

	setCondition(rollout, ConditionReady, metav1.ConditionTrue, "RolloutSucceeded",
		fmt.Sprintf("Promoted %s to %s", stable.Name, rollout.Spec.CanaryImage))
	setCondition(rollout, ConditionProgressing, metav1.ConditionFalse, "RolloutSucceeded", "Canary rollout completed")
	setCondition(rollout, ConditionDegraded, metav1.ConditionFalse, "RolloutSucceeded", "Rollout completed cleanly")
	setCondition(rollout, ConditionPaused, metav1.ConditionFalse, "RolloutSucceeded", "Rollout completed")
	completedMsg := fmt.Sprintf("Promoted Deployment %s to %s", stable.Name, rollout.Spec.CanaryImage)
	r.recordEvent(rollout, corev1.EventTypeNormal, "RolloutSucceeded", completedMsg)
	r.recordHistory(ctx, rollout, rolloutv1alpha1.OutcomeCompleted, previousStableImage, "RolloutSucceeded", completedMsg)

	return r.updateStatusNotifying(ctx, rollout, lifecycleNotification{
		event:   rolloutv1alpha1.EventRolloutCompleted,
		reason:  "RolloutSucceeded",
		message: completedMsg,
	})
}

func (r *CanaryRolloutReconciler) reconcileRollingBack(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable *appsv1.Deployment,
) (ctrl.Result, error) {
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
				return ctrl.Result{}, fmt.Errorf("restore stable image on %s/%s: %w", stable.Namespace, stable.Name, err)
			}
			stable = stableCopy
		}
	}

	var canary *appsv1.Deployment
	var canaryDep appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Namespace: rollout.Namespace, Name: CanaryDeploymentName(rollout.Name)}, &canaryDep); err == nil {
		canary = &canaryDep
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	if err := r.router().Reset(ctx, rollout, stable, canary); err != nil {
		return ctrl.Result{}, err
	}

	rollout.Status.Phase = rolloutv1alpha1.PhaseDegraded
	rollout.Status.CurrentWeight = 0
	rollout.Status.StepStartedAt = nil
	rollout.Status.ObservedGeneration = rollout.Generation
	clearManualGate(rollout, "RolloutRolledBack", "Rollout rolled back")

	reason := "AnalysisFailed"
	msg := fmt.Sprintf("Rolled back to stable image %s after %d failed checks", rollout.Status.StableImage, rollout.Status.FailedChecks)
	if metric := metricRollbackMessage(rollout); metric != "" {
		msg = fmt.Sprintf("Rolled back to stable image %s: %s", rollout.Status.StableImage, metric)
	}
	outcome := rolloutv1alpha1.OutcomeRolledBack
	notifyEvent := rolloutv1alpha1.EventRolloutRolledBack
	if rollout.Spec.Abort {
		reason = "RolloutAborted"
		msg = fmt.Sprintf("Rolled back to stable image %s due to manual abort", rollout.Status.StableImage)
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

func (r *CanaryRolloutReconciler) ensureCanaryDeployment(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable *appsv1.Deployment,
) (*appsv1.Deployment, error) {
	canaryName := CanaryDeploymentName(rollout.Name)
	var existing appsv1.Deployment
	err := r.Get(ctx, types.NamespacedName{Namespace: rollout.Namespace, Name: canaryName}, &existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}

	if apierrors.IsNotFound(err) {
		desired, buildErr := buildCanaryDeployment(rollout, stable, r.Scheme)
		if buildErr != nil {
			return nil, buildErr
		}
		if createErr := r.Create(ctx, desired); createErr != nil {
			return nil, createErr
		}
		return desired, nil
	}

	currentImg, imgErr := getContainerImage(&existing, rollout.Spec.TargetRef.ContainerName)
	if imgErr != nil || currentImg != rollout.Spec.CanaryImage {
		updated := existing.DeepCopy()
		if err := setContainerImage(updated, rollout.Spec.TargetRef.ContainerName, rollout.Spec.CanaryImage); err != nil {
			return nil, err
		}
		if err := r.Update(ctx, updated); err != nil {
			return nil, err
		}
		return updated, nil
	}

	return &existing, nil
}

func buildCanaryDeployment(
	rollout *rolloutv1alpha1.CanaryRollout,
	stable *appsv1.Deployment,
	scheme *runtime.Scheme,
) (*appsv1.Deployment, error) {
	zero := int32(0)
	labels := make(map[string]string, len(stable.Labels)+2)
	for k, v := range stable.Labels {
		labels[k] = v
	}
	labels[RoleLabelKey] = RoleCanary
	labels[RolloutLabelKey] = rollout.Name

	selectorLabels := make(map[string]string)
	if stable.Spec.Selector != nil {
		for k, v := range stable.Spec.Selector.MatchLabels {
			selectorLabels[k] = v
		}
	}
	selectorLabels[RoleLabelKey] = RoleCanary

	podLabels := make(map[string]string, len(stable.Spec.Template.Labels)+len(selectorLabels)+1)
	for k, v := range stable.Spec.Template.Labels {
		podLabels[k] = v
	}
	for k, v := range selectorLabels {
		podLabels[k] = v
	}
	podLabels[RolloutLabelKey] = rollout.Name

	podSpec := *stable.Spec.Template.Spec.DeepCopy()
	canary := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      CanaryDeploymentName(rollout.Name),
			Namespace: rollout.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &zero,
			Selector: &metav1.LabelSelector{
				MatchLabels: selectorLabels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      podLabels,
					Annotations: copyStringMap(stable.Spec.Template.Annotations),
				},
				Spec: podSpec,
			},
		},
	}

	if err := setContainerImage(canary, rollout.Spec.TargetRef.ContainerName, rollout.Spec.CanaryImage); err != nil {
		return nil, err
	}
	if err := controllerutil.SetControllerReference(rollout, canary, scheme); err != nil {
		return nil, err
	}
	return canary, nil
}

// CanaryDeploymentName returns the deterministic name of the managed canary Deployment.
func CanaryDeploymentName(rolloutName string) string {
	return rolloutName + "-canary"
}

// ShouldStartNewRollout returns true when a rollout in a terminal phase receives a new CanaryImage
// and is not aborted.
func ShouldStartNewRollout(rollout *rolloutv1alpha1.CanaryRollout) bool {
	if rollout == nil || rollout.Spec.Abort {
		return false
	}
	if rollout.Status.Phase != rolloutv1alpha1.PhaseSucceeded && rollout.Status.Phase != rolloutv1alpha1.PhaseDegraded {
		return false
	}
	return rollout.Status.CanaryImage != "" && rollout.Status.CanaryImage != rollout.Spec.CanaryImage
}

// FailureLimitFor returns the effective analysis failure limit (minimum 1).
func FailureLimitFor(rollout *rolloutv1alpha1.CanaryRollout) int32 {
	if rollout != nil && rollout.Spec.Analysis != nil && rollout.Spec.Analysis.FailureLimit > 0 {
		return rollout.Spec.Analysis.FailureLimit
	}
	return 1
}

// InconclusiveLimitFor returns the configured inconclusive sample limit (0 when disabled).
func InconclusiveLimitFor(rollout *rolloutv1alpha1.CanaryRollout) int32 {
	if rollout != nil && rollout.Spec.Analysis != nil && rollout.Spec.Analysis.InconclusiveLimit > 0 {
		return rollout.Spec.Analysis.InconclusiveLimit
	}
	return 0
}

func isPausablePhase(phase rolloutv1alpha1.RolloutPhase) bool {
	switch phase {
	case rolloutv1alpha1.PhaseInitializing, rolloutv1alpha1.PhaseProgressing, rolloutv1alpha1.PhaseAnalyzing:
		return true
	default:
		return false
	}
}

func getContainerImage(dep *appsv1.Deployment, containerName string) (string, error) {
	containers := dep.Spec.Template.Spec.Containers
	if len(containers) == 0 {
		return "", fmt.Errorf("deployment %s/%s has no containers", dep.Namespace, dep.Name)
	}
	if containerName == "" {
		return containers[0].Image, nil
	}
	for _, c := range containers {
		if c.Name == containerName {
			return c.Image, nil
		}
	}
	return "", fmt.Errorf("container %q not found in deployment %s/%s", containerName, dep.Namespace, dep.Name)
}

func setContainerImage(dep *appsv1.Deployment, containerName, image string) error {
	containers := dep.Spec.Template.Spec.Containers
	if len(containers) == 0 {
		return fmt.Errorf("deployment %s/%s has no containers", dep.Namespace, dep.Name)
	}
	if containerName == "" {
		containers[0].Image = image
		return nil
	}
	for i := range containers {
		if containers[i].Name == containerName {
			containers[i].Image = image
			return nil
		}
	}
	return fmt.Errorf("container %q not found in deployment %s/%s", containerName, dep.Namespace, dep.Name)
}

func clearManualGate(rollout *rolloutv1alpha1.CanaryRollout, reason, message string) {
	rollout.Status.WaitingForApproval = false
	if meta.IsStatusConditionTrue(rollout.Status.Conditions, ConditionManualGate) {
		setCondition(rollout, ConditionManualGate, metav1.ConditionFalse, reason, message)
	}
}

func setCondition(rollout *rolloutv1alpha1.CanaryRollout, condType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		ObservedGeneration: rollout.Generation,
		Reason:             reason,
		Message:            message,
	})
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (r *CanaryRolloutReconciler) updateStatus(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) (ctrl.Result, error) {
	// Keep per-metric state while rolling back so the completion message can name the metric.
	switch rollout.Status.Phase {
	case rolloutv1alpha1.PhaseInitializing, rolloutv1alpha1.PhaseProgressing, rolloutv1alpha1.PhasePromoting,
		rolloutv1alpha1.PhaseSucceeded, rolloutv1alpha1.PhaseDegraded:
		rollout.Status.MetricAnalysis = nil
	}
	if rollout.Status.Phase != "" {
		metrics.SetRolloutPhase(rollout.Namespace, rollout.Name, rollout.Status.Phase)
	}
	if err := r.Status().Update(ctx, rollout); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: shortRequeueDelay}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *CanaryRolloutReconciler) router() TrafficRouter {
	if r.Router != nil {
		return r.Router
	}
	return traffic.NewHybridRouter(r.Client, NewReplicaTrafficRouter(r.Client))
}

func (r *CanaryRolloutReconciler) analyzer() Analyzer {
	if r.Analyzer != nil {
		return r.Analyzer
	}
	return analysis.NewTemplateAnalyzer(r.Client)
}

func (r *CanaryRolloutReconciler) now() time.Time {
	if r.Clock != nil {
		return r.Clock()
	}
	return time.Now()
}

func (r *CanaryRolloutReconciler) analysisInterval() time.Duration {
	if r.AnalysisInterval > 0 {
		return r.AnalysisInterval
	}
	return defaultAnalysisInterval
}

func (r *CanaryRolloutReconciler) recordEvent(rollout *rolloutv1alpha1.CanaryRollout, eventType, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(rollout, nil, eventType, reason, "Reconcile", "%s", message)
	}
}

// SetupWithManager registers the CanaryRolloutReconciler with the controller-runtime Manager.
func (r *CanaryRolloutReconciler) SetupWithManager(mgr ctrl.Manager) error {
	builder := ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.CanaryRollout{}).
		Owns(&appsv1.Deployment{}).
		Owns(&batchv1.Job{}).
		Named("canaryrollout")
	if r.MaxConcurrentReconciles > 0 {
		builder = builder.WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles})
	}
	return builder.Complete(r)
}
