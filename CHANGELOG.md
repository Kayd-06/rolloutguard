# Changelog

All notable changes to RolloutGuard will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- **HMAC-Signed Webhook Alerts & Rollout Revision History (#10):**
  - Added optional `spec.notifications.webhooks` (`name`, `url`, optional `secretRef`, optional `events`, `timeoutSeconds` default 5, max 30) to `CanaryRollout`. A new asynchronous `internal/notify` dispatcher POSTs JSON lifecycle payloads (`RolloutStarted`, `StepPromoted`, `ManualGateWaiting`, `RolloutCompleted`, `RolloutRolledBack`, `RolloutAborted`) with `X-RolloutGuard-Event`, `X-RolloutGuard-Delivery`, and, when `secretRef` is set, `X-RolloutGuard-Signature-256: sha256=<hex HMAC-SHA256>` over the raw body. Deliveries run on a bounded worker pool, retry up to 3 times on 5xx/transport errors (never on 4xx), and are counted in `rolloutguard_webhook_deliveries_total{event,result}`. Notifications fire only once per persisted state transition.
  - Added optional `spec.revisionHistoryLimit` (default 10, range 1-50) and `status.history` recording each terminal rollout cycle (`revision`, `image`, `previousImage`, `outcome`, `startedAt`, `finishedAt`, `finalStepIndex`, `reason`, `message`) idempotently, trimmed to the most recent entries.
  - Added the `kubectl rolloutguard history <name> [-n <ns>] [-o table|json|yaml]` subcommand with a clean empty-state message.
  - Updated admission webhooks to default `revisionHistoryLimit` (10) and webhook `timeoutSeconds` (5), and to validate history limits, webhook names (non-empty, unique), http/https URLs, event names, `secretRef`, and timeouts.
  - Granted the controller read-only `get` on `secrets` (signing keys are read through the uncached API reader) and synced CRDs to the Helm chart.

- **Gateway API Header-Based Canary Routing & Manual Approval Gates (#9):**
  - Added optional `spec.trafficRouting.headerRouting` (`headerName`, `headerValue`, `matchType: Exact|RegularExpression`) to `CanaryRollout`. `GatewayAPIRouter` idempotently prepends a managed `rolloutguard-canary-header` `HTTPRouteRule` routing 100% of header-matched requests to the canary Service (preserving base path matches and user-defined rules), keeps at least 1 canary replica running during `0%` dark-launch steps, and cleanly removes the managed rule on promotion, rollback, or finalizer cleanup.
  - Added optional `spec.steps[].manualGate` and `status.waitingForApproval` (plus `ManualGate` condition and `ManualGateWaiting` Event) so steps hold indefinitely once any soak pause and SLO checks pass until unlocked via `kubectl rolloutguard promote <name>` (`step` or `full`), while continuing to evaluate SLOs and honoring `abort` immediately.
  - Updated `CanaryRollout` defaulting/validating webhooks (default `matchType: Exact`, skip default soak pause on `manualGate` steps, validate `httpRouteRef`, header name/value, regex syntax, and allow `0%` single-step dark-launch gates) and synced CRDs to `deploy/helm/rolloutguard/crds/`.
  - Surfaced `WAITING FOR APPROVAL` and `Header Route` status in `kubectl-rolloutguard status` and `watch` (leaving output unchanged when unused).
- **Release Engineering, Krew Manifest & Live CLI Dashboard (#8):**
  - Switched the `Dockerfile` to native Go cross-compilation (`FROM --platform=$BUILDPLATFORM` with `TARGETOS`/`TARGETARCH`) and removed QEMU from the GHCR image workflow.
  - Added Buildx SBOM and max-mode provenance attestations to published multi-arch images, plus keyless Cosign signing of the pushed image digest, and a multi-arch (no push) Docker build in PR CI.
  - Added `.goreleaser.yaml` (GoReleaser v2) building `kubectl-rolloutguard` for linux, darwin, and windows on amd64 and arm64 with version/commit/date ldflags, `checksums.txt`, SPDX SBOMs per archive, and keyless Cosign signing of `checksums.txt`.
  - Added a `kubectl krew` plugin manifest template at `deploy/krew/rolloutguard.yaml` and a `Release` workflow (`.github/workflows/release.yml`) that runs GoReleaser with Syft and Cosign on `v*` tags.
  - Added a `goreleaser & krew manifest` CI job that validates `.goreleaser.yaml` and snapshot-builds all release platforms.
  - Added `kubectl-rolloutguard watch <name>` and `status --dashboard`: a live terminal dashboard showing the phase badge, stable/canary images, a canary weight progress bar, analysis counters, and recent deduplicated Kubernetes Events, with `--until-complete`, `--interval`, `--color`, `--plain`, and `--events` flags. Plain `status` output is unchanged.

- **Canary vs. Baseline SLO Gates, Inconclusive Handling, Grafana Dashboard & Fuzzing (#7):**
  - Added optional `spec.prometheus.baselineQuery` along with `spec.successCondition.maxDelta` and `spec.successCondition.maxRatio` to `MetricTemplate` for live canary-vs-stable relative SLO evaluation.
  - Added optional `spec.analysis.inconclusiveLimit` and `status.inconclusiveChecks` to `CanaryRollout` so empty Prometheus vectors during canary warm-up retry as `Inconclusive` (recording `AnalysisInconclusive` events and `result="inconclusive"` metrics) up to the configured limit before rolling back with reason `inconclusive_limit`.
  - Updated validating webhooks for `MetricTemplate` and `CanaryRollout` to enforce baseline query/bound pairing, positive `maxRatio`, and non-negative `inconclusiveLimit`.
  - Added an opt-in Grafana dashboard ConfigMap (`grafanaDashboard.enabled`) to the Helm chart visualizing RolloutGuard's phase, step promotion, rollback, analysis rate, and evaluation latency metrics.
  - Added 5 Go native `testing.F` fuzz targets covering PromQL template rendering, Prometheus response parsing, threshold/baseline evaluation, and `CanaryRollout`/`MetricTemplate` admission webhooks.

### Fixed
- Fixed Kubernetes Event message formatting in `CanaryRolloutReconciler.recordEvent` so literal `%` characters (e.g., `Shifted canary weight to 20% (step 1/4)`) are passed via `"%s"` rather than interpolated as format directives.

- **Live Prometheus, Gateway API & Crash-Recovery `kind` E2E (#6):** the live `kind` e2e suite now installs the Gateway API `HTTPRoute` CRD and a real Prometheus that scrapes the demo-app pods and the RolloutGuard controller `/metrics`, drives real background HTTP traffic to the canary Service, gates rollouts with a PromQL `MetricTemplate` over `demo_http_requests_total`, verifies `HTTPRoute` backendRef weight shifts and `100/0` resets, deletes the controller pod mid-rollout to prove leader re-election and crash recovery from persisted status, verifies PromQL-triggered rollback of the fault-injecting `v3-bad` canary, checks controller metrics through Prometheus, and dumps richer diagnostics on failure. Added demo-app unit tests validating the Prometheus exposition format and fault-injection counters.
- **Core Operator & CRDs (#1):** `CanaryRollout` and `MetricTemplate` CRDs (`rollout.kayd.dev/v1alpha1`), reconciliation state machine (`Initializing → Progressing → Analyzing → Promoting → Succeeded`, plus `RollingBack → Degraded`), replica-ratio traffic router, finalizer cleanup, distroless `Dockerfile`, Kubebuilder `Makefile`, `envtest` integration suite, and GitHub Actions CI.
- **Gateway API & SLO Analysis (#2):** `GatewayAPIRouter` for `HTTPRoute` weighted traffic splitting with `HybridRouter` fallback, `TemplateAnalyzer` supporting Prometheus PromQL (with Go `text/template` variable rendering) and HTTP probes, `Status.LastAnalysisMessage`, `AnalysisPassed`/`AnalysisFailed` Events, custom Prometheus controller metrics, and Gateway API + SLO `envtest` tests.
- **Admission Webhooks & Helm Chart (#3):** Defaulting and validating admission webhooks for `CanaryRollout` and `MetricTemplate` (including live API conflict detection on `Deployment` and `HTTPRoute` targets), TLS webhook `envtest` tests, HA leader election, least-privilege RBAC, and production Helm chart (`deploy/helm/rolloutguard/`) with `helm lint` CI validation.
- **`kubectl-rolloutguard` CLI Plugin (#4):** Cobra-based `kubectl` plugin (`list`, `status --watch`, `pause`, `resume`, `promote [--full]`, `abort`, `version`), `rollout.kayd.dev/promote` controller annotation support, and end-to-end CLI + webhook `envtest` tests.
- **Fault-Injectable Demo App, Live `kind` E2E & Benchmarks (#5):** Zero-dependency Go demo app (`examples/demo-app/`), live `kind` e2e test script and CI job proving progressive promotion and SLO-triggered automatic rollback, Go benchmarks, GHCR multi-arch image publishing workflow (`.github/workflows/images.yml`), and architecture/quickstart documentation.
