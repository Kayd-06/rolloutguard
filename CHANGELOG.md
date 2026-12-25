# Changelog

All notable changes to RolloutGuard will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **Live Prometheus, Gateway API & Crash-Recovery `kind` E2E (#6):** the live `kind` e2e suite now installs the Gateway API `HTTPRoute` CRD and a real Prometheus that scrapes the demo-app pods and the RolloutGuard controller `/metrics`, drives real background HTTP traffic to the canary Service, gates rollouts with a PromQL `MetricTemplate` over `demo_http_requests_total`, verifies `HTTPRoute` backendRef weight shifts and `100/0` resets, deletes the controller pod mid-rollout to prove leader re-election and crash recovery from persisted status, verifies PromQL-triggered rollback of the fault-injecting `v3-bad` canary, checks controller metrics through Prometheus, and dumps richer diagnostics on failure. Added demo-app unit tests validating the Prometheus exposition format and fault-injection counters.
- **Core Operator & CRDs (#1):** `CanaryRollout` and `MetricTemplate` CRDs (`rollout.kayd.dev/v1alpha1`), reconciliation state machine (`Initializing → Progressing → Analyzing → Promoting → Succeeded`, plus `RollingBack → Degraded`), replica-ratio traffic router, finalizer cleanup, distroless `Dockerfile`, Kubebuilder `Makefile`, `envtest` integration suite, and GitHub Actions CI.
- **Gateway API & SLO Analysis (#2):** `GatewayAPIRouter` for `HTTPRoute` weighted traffic splitting with `HybridRouter` fallback, `TemplateAnalyzer` supporting Prometheus PromQL (with Go `text/template` variable rendering) and HTTP probes, `Status.LastAnalysisMessage`, `AnalysisPassed`/`AnalysisFailed` Events, custom Prometheus controller metrics, and Gateway API + SLO `envtest` tests.
- **Admission Webhooks & Helm Chart (#3):** Defaulting and validating admission webhooks for `CanaryRollout` and `MetricTemplate` (including live API conflict detection on `Deployment` and `HTTPRoute` targets), TLS webhook `envtest` tests, HA leader election, least-privilege RBAC, and production Helm chart (`deploy/helm/rolloutguard/`) with `helm lint` CI validation.
- **`kubectl-rolloutguard` CLI Plugin (#4):** Cobra-based `kubectl` plugin (`list`, `status --watch`, `pause`, `resume`, `promote [--full]`, `abort`, `version`), `rollout.kayd.dev/promote` controller annotation support, and end-to-end CLI + webhook `envtest` tests.
- **Fault-Injectable Demo App, Live `kind` E2E & Benchmarks (#5):** Zero-dependency Go demo app (`examples/demo-app/`), live `kind` e2e test script and CI job proving progressive promotion and SLO-triggered automatic rollback, Go benchmarks, GHCR multi-arch image publishing workflow (`.github/workflows/images.yml`), and architecture/quickstart documentation.
