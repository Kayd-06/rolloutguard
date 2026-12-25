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
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rolloutv1alpha1 "github.com/Kayd-06/rolloutguard/api/v1alpha1"
)

// tracer emits traffic-routing spans. It is a no-op unless the manager configures OpenTelemetry.
var tracer = otel.Tracer("github.com/Kayd-06/rolloutguard/internal/traffic")

// startRoutingSpan starts a traffic-routing span annotated with the rollout identity and routing backend.
func startRoutingSpan(
	ctx context.Context,
	name string,
	rollout *rolloutv1alpha1.CanaryRollout,
	backend string,
) (context.Context, trace.Span) {
	attrs := []attribute.KeyValue{attribute.String("traffic.backend", backend)}
	if rollout != nil {
		attrs = append(attrs,
			attribute.String("rollout.namespace", rollout.Namespace),
			attribute.String("rollout.name", rollout.Name),
		)
	}
	return tracer.Start(ctx, name, trace.WithAttributes(attrs...))
}

func endSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

func routingBackend(rollout *rolloutv1alpha1.CanaryRollout) string {
	if usesGatewayAPI(rollout) {
		return "gateway-api"
	}
	return "replica-ratio"
}

const (
	baselineReplicasAnnotation = "rollout.kayd.dev/baseline-replicas"

	// ManagedHeaderRuleName identifies the HTTPRouteRule managed by RolloutGuard
	// for HTTP header-based canary routing.
	ManagedHeaderRuleName gatewayv1.SectionName = "rolloutguard-canary-header"
)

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
) (err error) {
	ctx, span := startRoutingSpan(ctx, "traffic.SetWeight", rollout, routingBackend(rollout))
	span.SetAttributes(attribute.Int("traffic.canary_weight", int(weight)))
	defer func() { endSpan(span, err) }()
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
) (err error) {
	ctx, span := startRoutingSpan(ctx, "traffic.Reset", rollout, routingBackend(rollout))
	defer func() { endSpan(span, err) }()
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

// usesMirroring reports whether rollout enables Gateway API traffic mirroring to the canary Service.
func usesMirroring(rollout *rolloutv1alpha1.CanaryRollout) bool {
	return usesGatewayAPI(rollout) &&
		rollout.Spec.TrafficRouting.Mirror != nil &&
		rollout.Spec.TrafficRouting.Mirror.Enabled
}

func usesHeaderRouting(rollout *rolloutv1alpha1.CanaryRollout) bool {
	return usesGatewayAPI(rollout) &&
		rollout.Spec.TrafficRouting.HeaderRouting != nil &&
		rollout.Spec.TrafficRouting.HeaderRouting.HeaderName != "" &&
		rollout.Spec.TrafficRouting.HeaderRouting.HeaderValue != ""
}

// SetWeight updates the referenced HTTPRoute's stable and canary backendRef weights to
// (100 - weight) and weight, manages any configured header-based canary routing rule,
// ensures the canary Deployment has at least 1 replica when weight > 0 or header routing
// is active (dark launch at 0% public weight), and keeps the stable Deployment at baseline capacity.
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

	// Ensure canary Deployment is scaled up to serve traffic when canaryWeight > 0
	// or when header-based canary routing or traffic mirroring is active (dark launch at 0% public weight).
	if canary != nil {
		desiredCanaryReplicas := int32(0)
		if canaryWeight > 0 || usesHeaderRouting(rollout) || usesMirroring(rollout) {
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

	return g.updateHTTPRouteWeights(ctx, rollout, stableWeight, canaryWeight, false, false)
}

// Reset removes any managed header-routing rule, restores 100% weight to stable / 0% to canary
// on the HTTPRoute, restores stable replicas, and scales the canary Deployment to 0.
func (g *GatewayAPIRouter) Reset(
	ctx context.Context,
	rollout *rolloutv1alpha1.CanaryRollout,
	stable, canary *appsv1.Deployment,
) error {
	if usesGatewayAPI(rollout) {
		if err := g.updateHTTPRouteWeights(ctx, rollout, 100, 0, true, true); err != nil {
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
	resetHeaderRule bool,
) (err error) {
	ref := rollout.Spec.TrafficRouting.HTTPRouteRef
	routeNS := ref.Namespace
	if routeNS == "" {
		routeNS = rollout.Namespace
	}

	ctx, span := tracer.Start(ctx, "traffic.HTTPRouteUpdate", trace.WithAttributes(
		attribute.String("httproute.namespace", routeNS),
		attribute.String("httproute.name", ref.Name),
		attribute.Int("traffic.stable_weight", int(stableWeight)),
		attribute.Int("traffic.canary_weight", int(canaryWeight)),
	))
	defer func() { endSpan(span, err) }()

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

	if resetHeaderRule {
		RemoveHTTPRouteHeaderRule(routeCopy)
	} else {
		ApplyHTTPRouteHeaderRule(routeCopy, canarySvc, rollout.Spec.TrafficRouting.HeaderRouting)
	}

	// Mirror live traffic to the canary only while the canary is not fully promoted (weight < 100)
	// and the route is not being reset. Otherwise strip any managed mirror filter.
	if !resetHeaderRule && canaryWeight < 100 && usesMirroring(rollout) {
		ApplyHTTPRouteMirror(routeCopy, canarySvc, rollout.Spec.TrafficRouting.Mirror)
	} else {
		RemoveHTTPRouteMirror(routeCopy, canarySvc)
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

// IsManagedHeaderRule reports whether rule is the HTTPRouteRule managed by RolloutGuard
// for HTTP header-based canary routing.
func IsManagedHeaderRule(rule *gatewayv1.HTTPRouteRule) bool {
	return rule != nil && rule.Name != nil && *rule.Name == ManagedHeaderRuleName
}

// ApplyHTTPRouteWeights mutates matching Service BackendRefs across all non-managed rules in route.
// Returns whether both stableSvc and canarySvc were matched at least once.
func ApplyHTTPRouteWeights(
	route *gatewayv1.HTTPRoute,
	stableSvc, canarySvc string,
	stableWeight, canaryWeight int32,
) (matchedStable, matchedCanary bool) {
	for i := range route.Spec.Rules {
		if IsManagedHeaderRule(&route.Spec.Rules[i]) {
			continue
		}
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

// ApplyHTTPRouteHeaderRule idempotently prepends or updates RolloutGuard's managed
// header-match rule on route to send 100% of matching requests to canarySvc.
// When headerSpec is nil or incomplete, any existing managed header rule is removed.
// Returns true if the header rule was applied (or cleanly removed when headerSpec is nil).
func ApplyHTTPRouteHeaderRule(
	route *gatewayv1.HTTPRoute,
	canarySvc string,
	headerSpec *rolloutv1alpha1.HeaderRoutingSpec,
) bool {
	if route == nil {
		return false
	}
	if headerSpec == nil || headerSpec.HeaderName == "" || headerSpec.HeaderValue == "" {
		RemoveHTTPRouteHeaderRule(route)
		return true
	}

	// Find the first non-managed rule referencing canarySvc so we preserve its
	// Service port/group/kind/namespace and any path/method matches.
	var baseRule *gatewayv1.HTTPRouteRule
	var canaryRef *gatewayv1.HTTPBackendRef
	for i := range route.Spec.Rules {
		if IsManagedHeaderRule(&route.Spec.Rules[i]) {
			continue
		}
		for j := range route.Spec.Rules[i].BackendRefs {
			ref := &route.Spec.Rules[i].BackendRefs[j]
			if ref.Kind != nil && *ref.Kind != "" && *ref.Kind != "Service" {
				continue
			}
			if string(ref.Name) == canarySvc {
				baseRule = &route.Spec.Rules[i]
				cloned := *ref.DeepCopy()
				w := int32(100)
				cloned.Weight = &w
				canaryRef = &cloned
				break
			}
		}
		if canaryRef != nil {
			break
		}
	}
	if canaryRef == nil {
		return false
	}

	matchType := gatewayv1.HeaderMatchExact
	if headerSpec.MatchType == rolloutv1alpha1.HeaderMatchRegularExpression {
		matchType = gatewayv1.HeaderMatchRegularExpression
	}
	headerMatch := gatewayv1.HTTPHeaderMatch{
		Type:  &matchType,
		Name:  gatewayv1.HTTPHeaderName(headerSpec.HeaderName),
		Value: headerSpec.HeaderValue,
	}

	var matches []gatewayv1.HTTPRouteMatch
	if len(baseRule.Matches) > 0 {
		matches = make([]gatewayv1.HTTPRouteMatch, 0, len(baseRule.Matches))
		for _, m := range baseRule.Matches {
			mCopy := *m.DeepCopy()
			replaced := false
			for k := range mCopy.Headers {
				if strings.EqualFold(string(mCopy.Headers[k].Name), headerSpec.HeaderName) {
					mCopy.Headers[k] = headerMatch
					replaced = true
					break
				}
			}
			if !replaced {
				mCopy.Headers = append(mCopy.Headers, headerMatch)
			}
			matches = append(matches, mCopy)
		}
	} else {
		matches = []gatewayv1.HTTPRouteMatch{
			{
				Headers: []gatewayv1.HTTPHeaderMatch{headerMatch},
			},
		}
	}

	ruleName := ManagedHeaderRuleName
	headerRule := gatewayv1.HTTPRouteRule{
		Name:        &ruleName,
		Matches:     matches,
		BackendRefs: []gatewayv1.HTTPBackendRef{*canaryRef},
	}

	// Remove any existing managed rules and prepend the up-to-date managed rule at index 0,
	// preserving all user-defined rules in their original order.
	nonManaged := make([]gatewayv1.HTTPRouteRule, 0, len(route.Spec.Rules)+1)
	nonManaged = append(nonManaged, headerRule)
	for i := range route.Spec.Rules {
		if IsManagedHeaderRule(&route.Spec.Rules[i]) {
			continue
		}
		nonManaged = append(nonManaged, route.Spec.Rules[i])
	}
	route.Spec.Rules = nonManaged
	return true
}

// RemoveHTTPRouteHeaderRule strips any RolloutGuard-managed header-routing rule from route.
// Returns true if at least one managed rule was removed.
func RemoveHTTPRouteHeaderRule(route *gatewayv1.HTTPRoute) bool {
	if route == nil || len(route.Spec.Rules) == 0 {
		return false
	}
	filtered := make([]gatewayv1.HTTPRouteRule, 0, len(route.Spec.Rules))
	removed := false
	for i := range route.Spec.Rules {
		if IsManagedHeaderRule(&route.Spec.Rules[i]) {
			removed = true
			continue
		}
		filtered = append(filtered, route.Spec.Rules[i])
	}
	if removed {
		route.Spec.Rules = filtered
	}
	return removed
}

// mirrorPercent returns the configured mirror percentage, defaulting to 100 when omitted.
func mirrorPercent(mirror *rolloutv1alpha1.TrafficMirrorSpec) int32 {
	if mirror != nil && mirror.Percent != nil {
		return clampWeight(*mirror.Percent)
	}
	return 100
}

// findCanaryBackendRef returns a copy of the first canary Service backendRef on a non-managed rule.
func findCanaryBackendRef(route *gatewayv1.HTTPRoute, canarySvc string) *gatewayv1.BackendObjectReference {
	for i := range route.Spec.Rules {
		if IsManagedHeaderRule(&route.Spec.Rules[i]) {
			continue
		}
		for j := range route.Spec.Rules[i].BackendRefs {
			ref := &route.Spec.Rules[i].BackendRefs[j]
			if ref.Kind != nil && *ref.Kind != "" && *ref.Kind != "Service" {
				continue
			}
			if string(ref.Name) == canarySvc {
				objRef := ref.BackendObjectReference
				return objRef.DeepCopy()
			}
		}
	}
	return nil
}

func mirrorTargetsCanary(f *gatewayv1.HTTPRouteFilter, canarySvc string) bool {
	return f != nil && f.Type == gatewayv1.HTTPRouteFilterRequestMirror && f.RequestMirror != nil &&
		string(f.RequestMirror.BackendRef.Name) == canarySvc
}

// ApplyHTTPRouteMirror idempotently ensures every non-managed (primary) HTTPRoute rule carries a
// RequestMirror filter targeting canarySvc with the configured percent. User-defined filters are preserved.
// Returns true when the mirror filter is present on at least one rule.
func ApplyHTTPRouteMirror(route *gatewayv1.HTTPRoute, canarySvc string, mirror *rolloutv1alpha1.TrafficMirrorSpec) bool {
	if route == nil {
		return false
	}
	canaryRef := findCanaryBackendRef(route, canarySvc)
	if canaryRef == nil {
		return false
	}
	percent := mirrorPercent(mirror)
	applied := false
	for i := range route.Spec.Rules {
		rule := &route.Spec.Rules[i]
		if IsManagedHeaderRule(rule) {
			continue
		}
		applied = true
		found := false
		for k := range rule.Filters {
			f := &rule.Filters[k]
			if !mirrorTargetsCanary(f, canarySvc) {
				continue
			}
			if found {
				continue
			}
			found = true
			p := percent
			f.RequestMirror.Percent = &p
			f.RequestMirror.Fraction = nil
			f.RequestMirror.BackendRef = *canaryRef.DeepCopy()
		}
		if !found {
			p := percent
			rule.Filters = append(rule.Filters, gatewayv1.HTTPRouteFilter{
				Type: gatewayv1.HTTPRouteFilterRequestMirror,
				RequestMirror: &gatewayv1.HTTPRequestMirrorFilter{
					BackendRef: *canaryRef.DeepCopy(),
					Percent:    &p,
				},
			})
		} else {
			// Drop duplicate managed mirror filters, keeping the first.
			kept := rule.Filters[:0:0]
			seen := false
			for k := range rule.Filters {
				if mirrorTargetsCanary(&rule.Filters[k], canarySvc) {
					if seen {
						continue
					}
					seen = true
				}
				kept = append(kept, rule.Filters[k])
			}
			rule.Filters = kept
		}
	}
	return applied
}

// RemoveHTTPRouteMirror strips RolloutGuard-managed RequestMirror filters targeting canarySvc from
// every rule, leaving user-defined filters untouched. Returns true if any filter was removed.
func RemoveHTTPRouteMirror(route *gatewayv1.HTTPRoute, canarySvc string) bool {
	if route == nil {
		return false
	}
	removed := false
	for i := range route.Spec.Rules {
		rule := &route.Spec.Rules[i]
		if len(rule.Filters) == 0 {
			continue
		}
		kept := make([]gatewayv1.HTTPRouteFilter, 0, len(rule.Filters))
		for k := range rule.Filters {
			if mirrorTargetsCanary(&rule.Filters[k], canarySvc) {
				removed = true
				continue
			}
			kept = append(kept, rule.Filters[k])
		}
		if len(kept) == 0 {
			rule.Filters = nil
		} else {
			rule.Filters = kept
		}
	}
	return removed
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
