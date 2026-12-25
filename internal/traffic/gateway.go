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

// Package traffic implements traffic-shifting strategies for CanaryRollout workloads.
package traffic

import (
	"context"
	"fmt"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

const baselineReplicasAnnotation = "rollout.kayd.dev/baseline-replicas"

// Router abstracts traffic shifting between stable and canary workloads.
type Router interface {
	SetWeight(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable, canary *appsv1.Deployment, weight int32) error
	Reset(ctx context.Context, rollout *rolloutv1alpha1.CanaryRollout, stable, canary *appsv1.Deployment) error
}

// GatewayAPIRouter shifts traffic by updating backendRef weights on a Gateway API HTTPRoute.
type GatewayAPIRouter struct {
	Client client.Client
}

// NewGatewayAPIRouter creates a GatewayAPIRouter backed by the given Kubernetes client.
func NewGatewayAPIRouter(c client.Client) *GatewayAPIRouter {
	return &GatewayAPIRouter{Client: c}
}

// HybridRouter routes via GatewayAPIRouter when Spec.TrafficRouting.HTTPRouteRef is configured,
// and falls back to Fallback (e.g. ReplicaTrafficRouter) otherwise.
type HybridRouter struct {
	Gateway  *GatewayAPIRouter
	Fallback Router
}

// NewHybridRouter creates a HybridRouter that prefers Gateway API HTTPRoute when configured.
func NewHybridRouter(c client.Client, fallback Router) *HybridRouter {
	return &HybridRouter{
		Gateway:  NewGatewayAPIRouter(c),
		Fallback: fallback,
	}
}

// SetWeight delegates to GatewayAPIRouter if HTTPRouteRef is set, else Fallback.
func (h *HybridRouter) SetWeight(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable, canary *appsv1.Deployment,
	weight int32,
) error {
	if usesGatewayAPI(rollout) {
		return h.Gateway.SetWeight(ctx, rollout, stable, canary, weight)
	}
	return h.Fallback.SetWeight(ctx, rollout, stable, canary, weight)
}

// Reset delegates to GatewayAPIRouter if HTTPRouteRef is set, else Fallback.
func (h *HybridRouter) Reset(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable, canary *appsv1.Deployment,
) error {
	if usesGatewayAPI(rollout) {
		return h.Gateway.Reset(ctx, rollout, stable, canary)
	}
	return h.Fallback.Reset(ctx, rollout, stable, canary)
}

func usesGatewayAPI(rollout *rolloutv1alpha1.CanaryRollout) bool {
	return rollout != nil &&
		rollout.Spec.TrafficRouting != nil &&
		rollout.Spec.TrafficRouting.HTTPRouteRef != nil &&
		rollout.Spec.TrafficRouting.HTTPRouteRef.Name != ""
}

// SetWeight updates the referenced HTTPRoute's stable and canary backendRef weights to
// (100 - weight) and weight, while ensuring the canary Deployment has at least 1 replica
// when weight > 0 and keeping the stable Deployment at its baseline capacity.
func (g *GatewayAPIRouter) SetWeight(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable, canary *appsv1.Deployment,
	weight int32,
) error {
	if !usesGatewayAPI(rollout) {
		return fmt.Errorf("canaryrollout %s/%s has no httpRouteRef configured", rollout.Namespace, rollout.Name)
	}

	clamped := clampWeight(weight)
	stableWeight := 100 - clamped
	canaryWeight := clamped

	// Ensure canary Deployment is scaled up to serve traffic when canaryWeight > 0.
	if canary != nil {
		desiredCanaryReplicas := int32(0)
		if canaryWeight > 0 {
			desiredCanaryReplicas = 1
			if base := baselineFromRollout(rollout, stable); base > 1 && canaryWeight >= 50 {
				desiredCanaryReplicas = base
			}
		}
		if canary.Spec.Replicas == nil || *canary.Spec.Replicas != desiredCanaryReplicas {
			canaryCopy := canary.DeepCopy()
			canaryCopy.Spec.Replicas = &desiredCanaryReplicas
			if err := g.Client.Update(ctx, canaryCopy); err != nil {
				return fmt.Errorf("scale canary deployment %s/%s to %d: %w", canary.Namespace, canary.Name, desiredCanaryReplicas, err)
			}
			canary.Spec.Replicas = &desiredCanaryReplicas
			canary.ResourceVersion = canaryCopy.ResourceVersion
		}
	}

	return g.updateHTTPRouteWeights(ctx, rollout, stableWeight, canaryWeight, false)
}

// Reset restores 100% weight to stable / 0% to canary on the HTTPRoute, restores stable replicas,
// and scales the canary Deployment to 0.
func (g *GatewayAPIRouter) Reset(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable, canary *appsv1.Deployment,
) error {
	if usesGatewayAPI(rollout) {
		if err := g.updateHTTPRouteWeights(ctx, rollout, 100, 0, true); err != nil {
			return err
		}
	}

	if stable != nil {
		total := baselineFromRollout(rollout, stable)
		if stable.Spec.Replicas == nil || *stable.Spec.Replicas != total {
			stableCopy := stable.DeepCopy()
			stableCopy.Spec.Replicas = &total
			if err := g.Client.Update(ctx, stableCopy); err != nil {
				return fmt.Errorf("restore stable deployment %s/%s replicas to %d: %w", stable.Namespace, stable.Name, total, err)
			}
			stable.Spec.Replicas = &total
			stable.ResourceVersion = stableCopy.ResourceVersion
		}
	}

	if canary != nil {
		zero := int32(0)
		if canary.Spec.Replicas == nil || *canary.Spec.Replicas != zero {
			canaryCopy := canary.DeepCopy()
			canaryCopy.Spec.Replicas = &zero
			if err := g.Client.Update(ctx, canaryCopy); err != nil {
				return fmt.Errorf("scale canary deployment %s/%s to 0: %w", canary.Namespace, canary.Name, err)
			}
			canary.Spec.Replicas = &zero
			canary.ResourceVersion = canaryCopy.ResourceVersion
		}
	}

	return nil
}

func (g *GatewayAPIRouter) updateHTTPRouteWeights(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stableWeight, canaryWeight int32,
	ignoreNotFound bool,
) error {
	ref := rollout.Spec.TrafficRouting.HTTPRouteRef
	routeNS := ref.Namespace
	if routeNS == "" {
		routeNS = rollout.Namespace
	}

	var route gatewayv1.HTTPRoute
	key := types.NamespacedName{Namespace: routeNS, Name: ref.Name}
	if err := g.Client.Get(ctx, key, &route); err != nil {
		if ignoreNotFound && apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get HTTPRoute %s: %w", key.String(), err)
	}

	stableSvc, canarySvc := ResolveServiceNames(rollout)
	routeCopy := route.DeepCopy()
	matchedStable, matchedCanary := ApplyHTTPRouteWeights(routeCopy, stableSvc, canarySvc, stableWeight, canaryWeight)
	if !matchedStable || !matchedCanary {
		return fmt.Errorf(
			"HTTPRoute %s missing expected backendRefs (stable=%q matched=%v, canary=%q matched=%v)",
			key.String(), stableSvc, matchedStable, canarySvc, matchedCanary,
		)
	}

	if err := g.Client.Update(ctx, routeCopy); err != nil {
		return fmt.Errorf("update HTTPRoute %s weights: %w", key.String(), err)
	}
	return nil
}

// ResolveServiceNames determines the stable and canary Kubernetes Service names for an HTTPRoute.
func ResolveServiceNames(rollout *rolloutv1alpha1.CanaryRollout) (stableSvc, canarySvc string) {
	stableSvc = rollout.Spec.TargetRef.Name
	canarySvc = rollout.Name + "-canary"
	if rollout.Spec.TrafficRouting != nil {
		if rollout.Spec.TrafficRouting.StableServiceName != "" {
			stableSvc = rollout.Spec.TrafficRouting.StableServiceName
		}
		if rollout.Spec.TrafficRouting.CanaryServiceName != "" {
			canarySvc = rollout.Spec.TrafficRouting.CanaryServiceName
		}
	}
	return stableSvc, canarySvc
}

// ApplyHTTPRouteWeights mutates matching Service BackendRefs across all rules in route.
// Returns whether both stableSvc and canarySvc were matched at least once.
func ApplyHTTPRouteWeights(
	route *gatewayv1.HTTPRoute,
	stableSvc, canarySvc string,
	stableWeight, canaryWeight int32,
) (matchedStable, matchedCanary bool) {
	for i := range route.Spec.Rules {
		for j := range route.Spec.Rules[i].BackendRefs {
			ref := &route.Spec.Rules[i].BackendRefs[j]
			if ref.Kind != nil && *ref.Kind != "" && *ref.Kind != "Service" {
				continue
			}
			switch string(ref.Name) {
			case stableSvc:
				w := stableWeight
				ref.Weight = &w
				matchedStable = true
			case canarySvc:
				w := canaryWeight
				ref.Weight = &w
				matchedCanary = true
			}
		}
	}
	return matchedStable, matchedCanary
}

func clampWeight(w int32) int32 {
	if w < 0 {
		return 0
	}
	if w > 100 {
		return 100
	}
	return w
}

func baselineFromRollout(rollout *rolloutv1alpha1.CanaryRollout, stable *appsv1.Deployment) int32 {
	if rollout != nil && rollout.Annotations != nil {
		if raw, ok := rollout.Annotations[baselineReplicasAnnotation]; ok {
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
