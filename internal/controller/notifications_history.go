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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

const (
	// RolloutStartedAtAnnotation records the RFC3339 start time of the current rollout cycle.
	RolloutStartedAtAnnotation = "rollout.kayd.dev/started-at"

	// DefaultRevisionHistoryLimit is the number of terminal rollout cycles retained when unset.
	DefaultRevisionHistoryLimit int32 = 10
	// MaxRevisionHistoryLimit is the maximum supported spec.revisionHistoryLimit.
	MaxRevisionHistoryLimit int32 = 50
)

// lifecycleNotification is a pending webhook notification emitted after its status update is persisted.
type lifecycleNotification struct {
	event   rolloutv1alpha1.NotificationEvent
	reason  string
	message string
}

// updateStatusNotifying persists status and, only once the write succeeded, dispatches the
// given lifecycle notifications asynchronously. Conflicting or failed writes emit nothing,
// so a retried reconcile cannot produce duplicate notifications.
func (r *CanaryRolloutReconciler) updateStatusNotifying(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	notes ...lifecycleNotification,
) (ctrl.Result, error) {
	res, err := r.updateStatus(ctx, rollout)
	if err != nil || res.RequeueAfter > 0 {
		return res, err
	}
	if r.Notifier != nil {
		for _, n := range notes {
			r.Notifier.Notify(ctx, rollout, n.event, n.reason, n.message)
		}
	}
	return res, nil
}

// markRolloutCycleStart stamps the start time of a new rollout cycle on the CanaryRollout metadata.
// It returns true when the annotation was written (and the caller should requeue).
func (r *CanaryRolloutReconciler) markRolloutCycleStart(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout) (bool, error) {
	if rollout.Annotations == nil {
		rollout.Annotations = map[string]string{}
	}
	rollout.Annotations[RolloutStartedAtAnnotation] = r.now().UTC().Format(time.RFC3339Nano)
	if err := r.Update(ctx, rollout); err != nil {
		if apierrors.IsConflict(err) {
			return true, nil
		}
		return false, err
	}
	return true, nil
}

// rolloutCycleStartedAt returns the recorded start time of the current cycle, falling back to
// the Progressing condition transition or the creation timestamp for rollouts created before upgrade.
func rolloutCycleStartedAt(rollout *rolloutv1alpha1.CanaryRollout) *metav1.Time {
	if v := rollout.Annotations[RolloutStartedAtAnnotation]; v != "" {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			mt := metav1.NewTime(t)
			return &mt
		}
	}
	if !rollout.CreationTimestamp.IsZero() {
		mt := rollout.CreationTimestamp
		return &mt
	}
	return nil
}

// RevisionHistoryLimitFor returns the effective history limit (default 10, clamped to 1..50).
func RevisionHistoryLimitFor(rollout *rolloutv1alpha1.CanaryRollout) int32 {
	if rollout == nil || rollout.Spec.RevisionHistoryLimit == nil {
		return DefaultRevisionHistoryLimit
	}
	limit := *rollout.Spec.RevisionHistoryLimit
	if limit < 1 {
		return DefaultRevisionHistoryLimit
	}
	if limit > MaxRevisionHistoryLimit {
		return MaxRevisionHistoryLimit
	}
	return limit
}

// recordHistory appends a terminal rollout cycle to status.history unless it was already recorded
// for this cycle, then trims history to spec.revisionHistoryLimit keeping the most recent entries.
// previousImage is the stable image before the cycle finished.
func (r *CanaryRolloutReconciler) recordHistory(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	outcome rolloutv1alpha1.RolloutOutcome,
	previousImage, reason, message string,
) {
	startedAt := rolloutCycleStartedAt(rollout)
	history := rollout.Status.History

	if n := len(history); n > 0 {
		last := history[n-1]
		sameStart := last.StartedAt != nil && startedAt != nil && last.StartedAt.UTC().Equal(startedAt.UTC())
		image := rollout.Status.CanaryImage
		if image == "" {
			image = rollout.Spec.CanaryImage
		}
		// Already recorded for this cycle: same start time, or (when no start marker exists)
		// an identical terminal record that has not been followed by a new cycle.
		if last.Outcome == outcome && last.Image == image && (sameStart || rollout.Annotations[RolloutStartedAtAnnotation] == "") {
			return
		}
	}

	var revision int64 = 1
	if n := len(history); n > 0 {
		revision = history[n-1].Revision + 1
	}
	image := rollout.Status.CanaryImage
	if image == "" {
		image = rollout.Spec.CanaryImage
	}
	entry := rolloutv1alpha1.RolloutHistoryEntry{
		Revision:       revision,
		Image:          image,
		PreviousImage:  previousImage,
		Outcome:        outcome,
		StartedAt:      startedAt,
		FinishedAt:     metav1.NewTime(r.now()),
		FinalStepIndex: rollout.Status.CurrentStepIndex,
		Reason:         reason,
		Message:        message,
	}
	history = append(history, entry)

	limit := int(RevisionHistoryLimitFor(rollout))
	if len(history) > limit {
		trimmed := make([]rolloutv1alpha1.RolloutHistoryEntry, limit)
		copy(trimmed, history[len(history)-limit:])
		history = trimmed
	}
	rollout.Status.History = history
	logf.FromContext(ctx).V(1).Info("recorded rollout history entry", "revision", revision, "outcome", outcome)
}
