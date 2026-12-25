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
	"math"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

const (
	// BaselineReplicasAnnotation records the original stable Deployment replica count
	// before replica-ratio splitting scales it down, so promotion/rollback/deletion can restore it.
	BaselineReplicasAnnotation = "rollout.kayd.dev/baseline-replicas"
)

// TrafficRouter abstracts traffic shifting between the stable and canary workloads.
// PR #1 implements ReplicaTrafficRouter; PR #2 adds Gateway API HTTPRoute routing.
type TrafficRouter interface {
	// SetWeight shifts the specified percentage (0-100) of traffic to the canary workload.
	SetWeight(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable, canary *appsv1.Deployment, weight int32) error
	// Reset restores 100% of traffic to the stable workload and scales canary traffic to 0.
	Reset(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable, canary *appsv1.Deployment) error
}

// ReplicaTrafficRouter shifts traffic by adjusting the replica ratio between stable and canary Deployments.
type ReplicaTrafficRouter struct {
	Client client.Client
}

// NewReplicaTrafficRouter creates a ReplicaTrafficRouter backed by the given Kubernetes client.
func NewReplicaTrafficRouter(c client.Client) *ReplicaTrafficRouter {
	return &ReplicaTrafficRouter{Client: c}
}

// CalculateReplicaSplit computes the stable and canary replica counts for a given total replica count
// and canary traffic weight (0-100).
func CalculateReplicaSplit(totalReplicas, weight int32) (stableReplicas, canaryReplicas int32) {
	if totalReplicas <= 0 {
		return 0, 0
	}
	if weight <= 0 {
		return totalReplicas, 0
	}
	if weight >= 100 {
		return 0, totalReplicas
	}

	canary := int32(math.Round(float64(totalReplicas) * float64(weight) / 100.0))
	if canary < 1 {
		canary = 1
	}
	if totalReplicas > 1 && canary >= totalReplicas {
		canary = totalReplicas - 1
	}
	return totalReplicas - canary, canary
}

// BaselineReplicas returns the saved baseline replica count from the rollout annotation,
// falling back to the stable Deployment's current spec.replicas (or 1 if nil).
func BaselineReplicas(rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) int32 {
	if rollout != nil && rollout.Annotations != nil {
		if raw, ok := rollout.Annotations[BaselineReplicasAnnotation]; ok {
			if parsed, err := strconv.ParseInt(raw, 10, 32); err == nil && parsed >= 0 {
				return int32(parsed)
			}
		}
	}
	if stable != nil && stable.Spec.Replicas != nil {
		return *stable.Spec.Replicas
	}
	return 1
}

// SetWeight scales the stable and canary Deployments according to the requested canary weight.
func (r *ReplicaTrafficRouter) SetWeight(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable, canary *appsv1.Deployment,
	weight int32,
) error {
	total := BaselineReplicas(rollout, stable)
	stableReplicas, canaryReplicas := CalculateReplicaSplit(total, weight)

	if canary != nil && (canary.Spec.Replicas == nil || *canary.Spec.Replicas != canaryReplicas) {
		canaryCopy := canary.DeepCopy()
		canaryCopy.Spec.Replicas = &canaryReplicas
		if err := r.Client.Update(ctx, canaryCopy); err != nil {
			return fmt.Errorf("scale canary deployment %s/%s to %d: %w", canary.Namespace, canary.Name, canaryReplicas, err)
		}
		canary.Spec.Replicas = &canaryReplicas
		canary.ResourceVersion = canaryCopy.ResourceVersion
	}

	if stable != nil && (stable.Spec.Replicas == nil || *stable.Spec.Replicas != stableReplicas) {
		stableCopy := stable.DeepCopy()
		stableCopy.Spec.Replicas = &stableReplicas
		if err := r.Client.Update(ctx, stableCopy); err != nil {
			return fmt.Errorf("scale stable deployment %s/%s to %d: %w", stable.Namespace, stable.Name, stableReplicas, err)
		}
		stable.Spec.Replicas = &stableReplicas
		stable.ResourceVersion = stableCopy.ResourceVersion
	}

	return nil
}

// Reset restores the stable Deployment to its baseline replicas and scales the canary Deployment to 0.
func (r *ReplicaTrafficRouter) Reset(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable, canary *appsv1.Deployment,
) error {
	total := BaselineReplicas(rollout, stable)
	zero := int32(0)

	if stable != nil && (stable.Spec.Replicas == nil || *stable.Spec.Replicas != total) {
		stableCopy := stable.DeepCopy()
		stableCopy.Spec.Replicas = &total
		if err := r.Client.Update(ctx, stableCopy); err != nil {
			return fmt.Errorf("restore stable deployment %s/%s replicas to %d: %w", stable.Namespace, stable.Name, total, err)
		}
		stable.Spec.Replicas = &total
		stable.ResourceVersion = stableCopy.ResourceVersion
	}

	if canary != nil && (canary.Spec.Replicas == nil || *canary.Spec.Replicas != zero) {
		canaryCopy := canary.DeepCopy()
		canaryCopy.Spec.Replicas = &zero
		if err := r.Client.Update(ctx, canaryCopy); err != nil {
			return fmt.Errorf("scale canary deployment %s/%s to 0: %w", canary.Namespace, canary.Name, err)
		}
		canary.Spec.Replicas = &zero
		canary.ResourceVersion = canaryCopy.ResourceVersion
	}

	return nil
}
