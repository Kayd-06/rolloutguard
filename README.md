# RolloutGuard

Progressive canary delivery and automated SLO rollback Kubernetes operator written in Go using `controller-runtime`.

## Overview

RolloutGuard manages progressive rollouts for Kubernetes Deployments through two custom resources in the `rollout.kayd.dev/v1alpha1` API group:

- **`CanaryRollout`** — Declaratively defines a target Deployment, candidate `canaryImage`, ordered traffic-shifting steps (weight + soak pause), optional Gateway API `HTTPRoute` traffic routing (falling back to replica-ratio splitting), optional SLO analysis gates, and manual `paused` / `abort` controls.
- **`MetricTemplate`** — Reusable Prometheus PromQL or HTTP probe SLO gate templates with thresholds, evaluation intervals, and failure budgets.

## Architecture

```
CanaryRollout CR ──► CanaryRolloutReconciler (State Machine)
                         │
                         ├──► TrafficRouter (Replica-ratio | Gateway API HTTPRoute)
                         ├──► Analyzer (Prometheus PromQL | HTTP Probe)
                         ├──► Managed <name>-canary Deployment (ownerReference + finalizer)
                         └──► Status Conditions, Events, and Controller Metrics
```

### State Machine

```
Initializing ─► Progressing ─► Analyzing ─► Promoting ─► Succeeded
                     │             │
                     └──(abort / SLO failure)──► RollingBack ─► Degraded
```

## CLI Plugin (`kubectl rolloutguard`)

Build or install the `kubectl` plugin:

```bash
make build-cli          # builds bin/kubectl-rolloutguard
make install-cli        # installs to $(go env GOPATH)/bin for `kubectl rolloutguard`
```

Common commands:

```bash
kubectl rolloutguard list -A
kubectl rolloutguard status sample-api-rollout -w --exit-on-complete
kubectl rolloutguard pause sample-api-rollout
kubectl rolloutguard resume sample-api-rollout
kubectl rolloutguard promote sample-api-rollout          # advance one step
kubectl rolloutguard promote sample-api-rollout --full   # promote immediately to 100%
kubectl rolloutguard abort sample-api-rollout
kubectl rolloutguard version
```

## Roadmap

- **PR #1 (Core Operator):** `CanaryRollout` and `MetricTemplate` CRDs, core reconciliation state machine, replica-ratio traffic router, finalizer cleanup, `envtest` integration tests, and CI.
- **PR #2 (Traffic & SLO Engine):** Gateway API `HTTPRoute` weighted traffic splitting, Prometheus PromQL & HTTP probe SLO analyzers, and custom controller Prometheus metrics.
- **PR #3 (Webhooks & Packaging):** Defaulting/validating admission webhooks, least-privilege RBAC, and Helm chart.
- **PR #4 (CLI):** `kubectl-rolloutguard` plugin (`status --watch`, `pause`, `resume`, `promote`, `abort`).
- **PR #5 (Live E2E & Release):** `kind` e2e stack (fault-injectable sample app + Envoy Gateway + Prometheus), reconciliation benchmarks, and `v1.0.0` release.

## License

Apache License 2.0 — see [LICENSE](LICENSE).
