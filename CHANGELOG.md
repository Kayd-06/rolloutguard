# Changelog

All notable changes to RolloutGuard will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **Core Operator & CRDs (#1):** `CanaryRollout` and `MetricTemplate` CRDs (`rollout.kayd.dev/v1alpha1`), reconciliation state machine (`Initializing → Progressing → Analyzing → Promoting → Succeeded`, plus `RollingBack → Degraded`), replica-ratio traffic router, finalizer cleanup, distroless `Dockerfile`, Kubebuilder `Makefile`, `envtest` integration suite, and GitHub Actions CI.
- **Gateway API & SLO Analysis (#2):** `GatewayAPIRouter` for `HTTPRoute` weighted traffic splitting with `HybridRouter` fallback, `TemplateAnalyzer` supporting Prometheus PromQL (with Go `text/template` variable rendering) and HTTP probes, `Status.LastAnalysisMessage`, `AnalysisPassed`/`AnalysisFailed` Events, custom Prometheus controller metrics, and Gateway API + SLO `envtest` tests.
- **Admission Webhooks & Helm Chart (#3):** Defaulting and validating admission webhooks for `CanaryRollout` and `MetricTemplate` (including live API conflict detection on `Deployment` and `HTTPRoute` targets), TLS webhook `envtest` tests, HA leader election, least-privilege RBAC, and production Helm chart (`deploy/helm/rolloutguard/`) with `helm lint` CI validation.
- **`kubectl-rolloutguard` CLI Plugin (#4):** Cobra-based `kubectl` plugin (`list`, `status --watch`, `pause`, `resume`, `promote [--full]`, `abort`, `version`), `rollout.kayd.dev/promote` controller annotation support, and end-to-end CLI + webhook `envtest` tests.
- **Fault-Injectable Demo App, Live `kind` E2E & Benchmarks (#5):** Zero-dependency Go demo app (`examples/demo-app/`), live `kind` e2e test script and CI job proving progressive promotion and SLO-triggered automatic rollback, Go benchmarks, GHCR multi-arch image publishing workflow (`.github/workflows/images.yml`), and architecture/quickstart documentation.
