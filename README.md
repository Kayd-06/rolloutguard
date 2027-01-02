# RolloutGuard

RolloutGuard is a Kubernetes operator for canary and Blue-Green deployments, with automated rollback when a release fails its SLO checks. It is written in Go with `controller-runtime` and uses Gateway API `HTTPRoute` resources to shift traffic.

The latest release is [v1.2.0](https://github.com/Kayd-06/rolloutguard/releases/tag/v1.2.0). Helm chart version `1.2.0` installs the controller image `ghcr.io/kayd-06/rolloutguard:1.2.0`.

## Features

- **Canary and Blue-Green strategies:** shift traffic to a canary in weighted steps, or run a full Blue-Green preview and switch all traffic at once.
- **Traffic routing:** Gateway API weighted splits, header-based routing, and request mirroring. Canary rollouts without an `HTTPRoute` split traffic approximately by scaling replicas.
- **SLO analysis:** Prometheus queries with absolute or baseline-relative thresholds, HTTP probes, and Kubernetes Jobs. Optional statistical tests and weighted multi-metric scoring.
- **Manual control and history:** manual approval gates, pause, resume, promote, and abort through the `kubectl rolloutguard` plugin, plus revision history and `undo`.
- **Observability:** Prometheus metrics, an optional Grafana dashboard, OpenTelemetry tracing, HMAC-signed webhook alerts, a terminal dashboard, and an embedded read-only web UI.
- **Safe operation:** CRD validation, optional admission webhooks and conflict detection, leader election for multiple replicas, and signed container images, Helm charts, and CLI releases.

## Architecture

```mermaid
flowchart LR
    User["kubectl / kubectl-rolloutguard"] --> API["Kubernetes API Server"]
    API -->|Mutate & Validate| WH["Admission Webhooks<br/>(Defaults + Conflict Guard)"]
    API -->|Watch| CTRL["CanaryRolloutReconciler<br/>(Canary + Blue-Green State Machines + Finalizer)"]
    CTRL -->|Weights, Headers, Mirroring| GW["Gateway API HTTPRoute<br/>(or Replica / Service Selector Fallback)"]
    CTRL -->|Manage| CANARY["Canary or Preview Deployment"]
    CTRL -->|Evaluate SLOs| AN["TemplateAnalyzer<br/>(Prometheus / HTTP / Job)"]
    AN -->|Pass| CTRL
    AN -->|Failure Limit Reached| RB["Automatic Rollback<br/>(Restore Stable + 100/0 Traffic)"]
    CTRL -->|Lifecycle Events| WHK["Webhook Alerts + Revision History"]
    CTRL -->|Expose| METRICS["Prometheus Metrics, OpenTelemetry Traces"]
    API -->|Cached Resources| CACHE["Manager Cache"]
    UI["Embedded Read-Only Web UI"] -->|Read| CACHE
```

The controller watches `CanaryRollout` resources across all namespaces, along with the Deployments and Jobs those rollouts own. It stores rollout progress in the resource's status, so a restarted controller resumes from the last persisted state. When a `CanaryRollout` is deleted, its finalizer restores the stable workload and traffic and removes the resources the controller created.

| Path | Contents |
| --- | --- |
| [`cmd/manager`](cmd/manager), [`cmd/kubectl-rolloutguard`](cmd/kubectl-rolloutguard) | Controller and CLI entry points |
| [`api/`](api) | `v1alpha1` and `v1beta1` resource definitions and conversion |
| [`internal/controller`](internal/controller) | Canary and Blue-Green reconciliation |
| [`internal/traffic`](internal/traffic), [`internal/analysis`](internal/analysis) | Traffic routing and SLO evaluation |
| [`internal/webhook`](internal/webhook) | Admission defaulting and validation |
| [`internal/cli`](internal/cli), [`internal/ui`](internal/ui) | `kubectl` plugin and embedded web UI |
| [`internal/metrics`](internal/metrics), [`internal/telemetry`](internal/telemetry), [`internal/notify`](internal/notify) | Metrics, tracing, and webhook alerts |
| [`deploy/helm/rolloutguard`](deploy/helm/rolloutguard) | Helm chart |

### Rollout State Machine

```mermaid
stateDiagram-v2
    [*] --> Initializing
    Initializing --> Progressing
    Progressing --> Analyzing: Apply Step Weight
    Analyzing --> Progressing: SLO Passed & Soak Complete (Next Step)
    Analyzing --> Promoting: Final Step Passed
    Analyzing --> RollingBack: Failure Limit Reached
    Progressing --> RollingBack: Manual Abort
    Analyzing --> RollingBack: Manual Abort
    Initializing --> RollingBack: Manual Abort
    Promoting --> RollingBack: Manual Abort
    Progressing --> Promoting: Manual Full Promotion
    Analyzing --> Promoting: Manual Full Promotion
    Promoting --> Succeeded: Promote Stable Image & Reset 100/0
    RollingBack --> Degraded: Keep Stable Image & Reset 100/0
    Succeeded --> Initializing: New CanaryImage
    Degraded --> Initializing: New CanaryImage
```

This diagram covers canary rollouts. Blue-Green rollouts use the same `status.phase` values and report their detailed stage in `status.blueGreen.state`. Pausing a rollout (`spec.paused`) holds it while it is `Initializing`, `Progressing`, or `Analyzing`. Resuming continues from the same point, and aborting overrides a pause.

## Two-Minute Local Demo

To see RolloutGuard work end to end on your machine, run the one-command [`kind`](https://kind.sigs.k8s.io/) demo. You need `docker`, `kind`, `kubectl`, `helm`, and `go`:

```bash
./examples/kind-demo/run.sh                   # Act 1: passing weighted canary, Act 2: fault-injected automatic rollback + undo dry run
./examples/kind-demo/run.sh --scenario all    # also run the Blue-Green preview, manual promotion, and cutover walkthrough
./examples/kind-demo/run.sh --scenario blue-green   # run only the Blue-Green walkthrough
./examples/kind-demo/run.sh --no-wait         # exit after the walkthrough (non-interactive / CI)
./examples/kind-demo/run.sh --cleanup         # delete the rolloutguard-demo kind cluster
```

The script creates or reuses a `kind` cluster named `rolloutguard-demo`. It builds and loads the controller and the demo-app images (v1 stable, v2 healthy, v3 faulty), installs the Gateway API `HTTPRoute` CRD, the local Helm chart with `ui.enabled=true`, and the self-contained Prometheus from the e2e suite, and port-forwards the embedded live Web UI to <http://localhost:8090>. Act 1 promotes a healthy canary that scores 100 / Pass on weighted Prometheus metrics. Act 2 rolls out a fault-injecting canary, and RolloutGuard detects the 5xx spike and automatically rolls traffic back to 100% stable (`Degraded`). It finishes with `kubectl rolloutguard undo --dry-run`. The first run takes longer than two minutes because it creates the cluster and pulls images; use `--ui-port` if port 8090 is busy. See [`examples/kind-demo/README.md`](examples/kind-demo/README.md) for details.

## Quickstart

### 1. Install with Helm

The Helm chart installs both CRDs (`CanaryRollout` and `MetricTemplate`) on a fresh install. To use Gateway API traffic routing, the cluster also needs the Gateway API CRDs; canary rollouts that do not reference an `HTTPRoute` use replica-based splitting instead.

To install the published v1.2.0 release without a checkout:

```bash
helm upgrade --install rolloutguard oci://ghcr.io/kayd-06/charts/rolloutguard --version 1.2.0 \
  --namespace rolloutguard-system \
  --create-namespace \
  --wait
```

Or, from a checkout of this repository:

```bash
helm upgrade --install rolloutguard deploy/helm/rolloutguard \
  --namespace rolloutguard-system \
  --create-namespace \
  --wait
```

The chart uses `ghcr.io/kayd-06/rolloutguard` with the chart's `appVersion` (`1.2.0` for this release) unless you override `image.tag`. The default install runs one replica. Enable two replicas, admission webhooks (with `cert-manager`), the Prometheus Operator `ServiceMonitor`, the web UI, and the Grafana dashboard ConfigMap (`grafana_dashboard: "1"`):

```bash
helm upgrade --install rolloutguard deploy/helm/rolloutguard \
  --namespace rolloutguard-system \
  --create-namespace \
  --set replicaCount=2 \
  --set webhooks.enabled=true \
  --set webhooks.certManager.enabled=true \
  --set metrics.serviceMonitor.enabled=true \
  --set grafanaDashboard.enabled=true \
  --set ui.enabled=true \
  --wait
```

With `certManager` enabled, the chart creates a `Certificate`; if `webhooks.certManager.issuerRef` is empty, it also creates a self-signed `Issuer`. Without cert-manager, provide your own certificate through `webhooks.certSecretName` and set `webhooks.caBundle`.

| Helm value | Manager flag | Default | Description |
| --- | --- | --- | --- |
| `replicaCount` | | `1` | Number of controller replicas. |
| `leaderElection.enabled` | `--leader-elect` | Helm: `true`; manager: `false` | Use leader election so only one replica reconciles. The chart always enables it when `replicaCount` is greater than 1. |
| `image.repository`, `image.tag` | | `ghcr.io/kayd-06/rolloutguard`, chart `appVersion` | Controller image. |
| `controller.maxConcurrentReconciles` | `--max-concurrent-reconciles` | `4` | Maximum number of concurrent `CanaryRollout` reconciliations. Must be at least 1. |
| `webhooks.enabled` | `--enable-webhooks` | `false` | Enable admission defaulting and validation, and register the conversion endpoint. |
| `metrics.bindAddress`, `metrics.secure` | `--metrics-bind-address`, `--metrics-secure` | `:8080`, `false` | Metrics listener. Set the address to `0` to disable it. |
| `healthProbe.bindAddress` | `--health-probe-bind-address` | `:8081` | Listener for `/healthz` and `/readyz`. |
| `ui.enabled` | `--ui-bind-address` | `false` | Embedded read-only web UI. |
| `podDisruptionBudget.enabled` | | `false` | Create a PodDisruptionBudget (`minAvailable: 1`). |

See [`values.yaml`](deploy/helm/rolloutguard/values.yaml) for resource limits, scheduling, and the remaining settings. The controller runs as a non-root user with a read-only root filesystem and all capabilities dropped.

#### Upgrade or uninstall

Helm installs CRDs from the chart's `crds/` directory but does not update them during an upgrade. From a checkout of the target release, update the CRDs first, then upgrade the release, passing the same settings you used to install it:

```bash
kubectl apply --server-side -f deploy/helm/rolloutguard/crds/

helm upgrade rolloutguard oci://ghcr.io/kayd-06/charts/rolloutguard --version 1.2.0 \
  --namespace rolloutguard-system \
  --wait
```

If you previously enabled the [conversion webhook](#conversion-webhook-optional), check the CRD `spec.conversion` settings afterwards, because the shipped CRDs use `strategy: None`.

To uninstall:

```bash
helm uninstall rolloutguard --namespace rolloutguard-system
```

Helm leaves the CRDs in place, which keeps existing custom resources. Deleting the CRDs deletes those resources as well.

#### Install the signed OCI Helm chart from GHCR

Tagged releases (`v*`) publish the chart to GHCR as an OCI artifact with `.github/workflows/helm-chart.yml`. The chart version drops the leading `v` from the tag (`v1.2.0` becomes `1.2.0`), and the pushed digest is signed with keyless Cosign (GitHub OIDC).

```bash
CHART_VERSION=1.2.0   # chart version without the leading "v"

# Verify the chart signature before installing (optional)
cosign verify "ghcr.io/kayd-06/charts/rolloutguard:${CHART_VERSION}" \
  --certificate-identity-regexp '^https://github.com/Kayd-06/rolloutguard/\.github/workflows/helm-chart\.yml@refs/(heads/.+|tags/v.*)$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

helm upgrade --install rolloutguard oci://ghcr.io/kayd-06/charts/rolloutguard --version "${CHART_VERSION}" \
  --namespace rolloutguard-system \
  --create-namespace \
  --wait
```

Chart versions `1.0.0`, `1.1.0`, and `1.2.0` are published on GHCR.

### 2. Define a `MetricTemplate` and `CanaryRollout`

```yaml
apiVersion: rollout.kayd.dev/v1alpha1
kind: MetricTemplate
metadata:
  name: http-error-rate
  namespace: default
spec:
  provider: prometheus
  prometheus:
    address: http://prometheus.monitoring.svc.cluster.local:9090
    query: |
      sum(rate(http_requests_total{namespace="{{.Namespace}}",deployment="{{.CanaryDeployment}}",status=~"5.."}[2m]))
      /
      clamp_min(sum(rate(http_requests_total{namespace="{{.Namespace}}",deployment="{{.CanaryDeployment}}"}[2m])), 1)
    # Optional: compare canary directly against live stable traffic
    baselineQuery: |
      sum(rate(http_requests_total{namespace="{{.Namespace}}",deployment="{{.TargetDeployment}}",status=~"5.."}[2m]))
      /
      clamp_min(sum(rate(http_requests_total{namespace="{{.Namespace}}",deployment="{{.TargetDeployment}}"}[2m])), 1)
  successCondition:
    maxValue: "0.01"
    maxDelta: "0.005"   # canary - baseline <= 0.005
    maxRatio: "1.5"     # canary <= baseline * 1.5
---
apiVersion: rollout.kayd.dev/v1alpha1
kind: CanaryRollout
metadata:
  name: sample-api-rollout
  namespace: default
spec:
  targetRef:
    name: sample-api
    containerName: app
  canaryImage: ghcr.io/kayd-06/sample-api:v2.0.0
  trafficRouting:
    httpRouteRef:
      name: sample-api-route
  steps:
    - setWeight: 10
      pause: 30s
    - setWeight: 25
      pause: 1m
    - setWeight: 50
      pause: 2m
    - setWeight: 100
  analysis:
    templates:
      - name: http-error-rate
    failureLimit: 2
    inconclusiveLimit: 3  # tolerate empty Prometheus vectors during canary warm-up before rolling back
```

The target Deployment, and any Services and `HTTPRoute` used for traffic routing, must already exist. Within an application's namespace, RolloutGuard creates the `<rollout>-canary` Deployment and analysis Jobs. For a Gateway API route, see the [sample `HTTPRoute`](config/samples/rollout_v1alpha1_canaryrollout_gateway.yaml); omit `spec.trafficRouting` to split traffic by replica ratio.

#### Configuration reference

Both CRDs are namespaced. `CanaryRollout` has the short names `cr` and `rollout`; `MetricTemplate` has the short name `mt`. The full schemas are in [`api/v1alpha1`](api/v1alpha1) and [`api/v1beta1`](api/v1beta1).

`CanaryRollout` `spec`:

| Field | Description |
| --- | --- |
| `targetRef` | Required. `name` of the Deployment in the same namespace and optional `containerName` (defaults to the first container). Immutable after creation. |
| `canaryImage` | Required. Image to roll out. Changing it after a rollout reaches `Succeeded` or `Degraded` starts a new cycle, provided `spec.abort` is `false`. |
| `steps` | Canary stages, each with `setWeight` (0-100), optional `pause`, and optional `manualGate`. Required unless `blueGreen` is set. |
| `blueGreen` | Use the [Blue-Green strategy](#blue-green-deployment-strategy-specbluegreen) instead of canary steps. |
| `trafficRouting` | `httpRouteRef` (`name`, optional `namespace`), `stableServiceName` (default: target Deployment name), `canaryServiceName` (default: `<rollout>-canary`), `headerRouting`, and `mirror`. |
| `analysis` | `templates`, `failureLimit`, `inconclusiveLimit`, and optional `scoring`. Also used for `blueGreen.prePromotionAnalysis` and `postPromotionAnalysis`. |
| `paused`, `abort` | Hold the current weight, or roll back to the stable version. Usually set through the CLI. |
| `notifications.webhooks` | [Webhook alerts](#signed-webhook-alerts--rollout-revision-history) for lifecycle events. |
| `revisionHistoryLimit` | Number of terminal cycles kept in `status.history`, from 1 to 50 (default 10). |

Each `analysis.templates` entry has a `name`, an optional `namespace` (defaults to the rollout's namespace), and optional `weight` and `critical` settings for weighted scoring. For metrics that do not set their own failure limit, the controller rolls back when the cumulative number of failed analyses reaches `analysis.failureLimit`. See [Metric intervals and failure limits](#metric-intervals-and-failure-limits). If that field is unset, the admission webhook defaults it to 3 when templates are configured; without the webhook, the controller uses 1. When `inconclusiveLimit` is omitted or 0, inconclusive results count as failures.

The admission webhook also sets a `30s` pause on intermediate canary steps that omit `pause` and do not use `manualGate`. Without that default, a step with no pause or a zero pause advances as soon as its analysis passes.

`MetricTemplate` `spec`:

| Field | Description |
| --- | --- |
| `provider` | Required: `prometheus`, `http`, or `job`. |
| `prometheus` | `address`, `query`, and optional `baselineQuery`. |
| `http` | `url`, `method` (default `GET`), `expectedStatus` (default `200`), and `timeout` (default `5s`). |
| `job` | `image`, `command`, `args`, `env`, `serviceAccountName`, and the Job limits described [below](#gateway-api-traffic-mirroring--kubernetes-job-analysis). |
| `successCondition` | Decimal strings: inclusive `minValue` and `maxValue`; for Prometheus baseline comparisons, `maxDelta` (`canary - baseline`) and `maxRatio` (`canary <= baseline * maxRatio`). For HTTP probes, the thresholds apply to latency in milliseconds. |
| `statistical` | Optional [statistical analysis](#statistical-canary-analysis-mann-whitney-u--welchs-t-test) for Prometheus. |
| `interval` | Optional positive duration between evaluations of this metric, such as `20s`. If omitted, the controller uses `5s`. |
| `failureLimit` | Optional integer, at least 1. Number of consecutive failures of this metric that trigger a rollback. If omitted, failures count toward the rollout's `analysis.failureLimit`. |

##### Metric intervals and failure limits

These settings apply to canary analysis and to Blue-Green pre-promotion and post-promotion analysis. Both fields are optional, and neither the CRD nor the admission webhook writes a default into the `MetricTemplate`.

- **Timing:** Each metric is evaluated when analysis starts and again once its own `interval` has elapsed. The controller requeues for the earliest interval among the referenced metrics, or sooner if a soak period or scale-down delay ends. A reconciliation triggered earlier by another event reuses the last result. Reusing a cached result does not increment failure counters. At the end of a soak period, the latest result is used if that metric is not yet due.
- **Metric-level failure limit:** If a `MetricTemplate` sets `failureLimit`, it overrides the rollout-level limit for that metric and can be lower or higher. When the metric reaches that many consecutive failed evaluations, the controller rolls back. A successful evaluation resets that metric's counter. These failures do not increment the rollout's `status.failedChecks`.
- **Rollout-level failure limit:** Failures from metrics without their own `failureLimit` count toward the cumulative `analysis.failureLimit` of the `CanaryRollout`, or of the corresponding Blue-Green analysis configuration. The controller adds at most one rollout-level failure per fresh analysis. The rollout fails as soon as either an individual metric reaches its own limit or the shared counter reaches the rollout-level limit. For example, with a rollout limit of 2, a metric with `failureLimit: 4` can fail three times in a row without rolling back and rolls back on the fourth consecutive failure.
- **Inconclusive and pending checks:** When `inconclusiveLimit` is greater than 0, inconclusive results count separately against that rollout-level limit and leave the metric's consecutive failure count unchanged. Otherwise they count as failures. Pending Jobs change neither counter.
- **Weighted scoring:** Each metric still contributes its latest result to the weighted score. A metric's own `failureLimit` applies only when its reference is marked `critical: true`. Non-critical metrics follow the existing aggregate scoring rules.
- **Persisted state:** When any referenced metric sets an interval or a failure limit, the controller evaluates every referenced metric on its schedule and stores the latest results in `status.metricAnalysis`, so timing and counters survive a controller restart. State resets when the step or analysis stage changes or the template is edited or recreated. If metrics set only `failureLimit` and none sets `interval`, every reconciliation still evaluates the metrics, as before. If no referenced metric sets either field, the controller keeps its previous behavior: it rechecks every 5 seconds, stops at the first failing metric unless weighted scoring is enabled, and uses the rollout-level failure limit.

**Upgrading:** In v1.2.0 and earlier, the admission webhook wrote `interval: 30s` and `failureLimit: 3` into `MetricTemplate` objects that omitted them, but the controller ignored those fields. The controller now honors any stored value and cannot distinguish those former defaults from values set explicitly. Before upgrading, update the CRDs and review existing `MetricTemplate` resources. Remove `spec.interval` and `spec.failureLimit` from templates that should keep the previous behavior.

Prometheus queries and HTTP probe URLs support the Go template variables `{{.Namespace}}`, `{{.RolloutName}}`, `{{.TargetDeployment}}`, `{{.CanaryDeployment}}`, `{{.StableImage}}`, and `{{.CanaryImage}}`, as well as the Job template variables listed below.

HTTP probe example (also in [`config/samples/rollout_v1alpha1_metrictemplate_http.yaml`](config/samples/rollout_v1alpha1_metrictemplate_http.yaml)):

```yaml
apiVersion: rollout.kayd.dev/v1alpha1
kind: MetricTemplate
metadata:
  name: canary-health-probe
spec:
  provider: http
  http:
    url: http://{{.CanaryDeployment}}.{{.Namespace}}.svc.cluster.local:8080/healthz
    method: GET
    expectedStatus: 200
    timeout: 3s
  successCondition:
    maxValue: "250"   # latency in milliseconds
```

`CanaryRollout` status contains `phase`, `currentStepIndex`, `currentWeight`, `stableImage`, `canaryImage`, failure and inconclusive counts, the latest analysis results, `waitingForApproval`, `history`, and `blueGreen` state. Its conditions are `Ready`, `Progressing`, `Degraded`, `Paused`, and `ManualGate`.

#### Dark-Launch Header Routing & Manual Approval Gates

For QA verification before shifting public traffic, pair Gateway API `headerRouting` with a `0%` `manualGate` step:

```yaml
apiVersion: rollout.kayd.dev/v1alpha1
kind: CanaryRollout
metadata:
  name: sample-api-dark-launch
spec:
  targetRef:
    name: sample-api
  canaryImage: ghcr.io/org/sample-api:v2.0.0
  trafficRouting:
    httpRouteRef:
      name: sample-api-route
    headerRouting:
      headerName: X-Canary
      headerValue: always        # or regex when matchType: RegularExpression
      matchType: Exact           # Exact (default) or RegularExpression
  steps:
    - setWeight: 0               # 0% public traffic; canary stays scaled up for X-Canary QA traffic
      manualGate: true           # holds indefinitely until `kubectl rolloutguard promote`
    - setWeight: 25
      pause: 1m
    - setWeight: 100
```

RolloutGuard prepends a managed `rolloutguard-canary-header` rule on the `HTTPRoute` sending 100% of matching requests to the canary Service (preserving existing path matches and user-defined rules) while keeping public traffic at `100/0` and at least 1 canary replica running. SLO checks continue running while waiting at the gate so breaches still auto-rollback. Unlock the gate with:

```bash
kubectl rolloutguard status sample-api-dark-launch       # shows WAITING FOR APPROVAL
kubectl rolloutguard promote sample-api-dark-launch      # advances past the gate
```

On promotion (`Succeeded`), rollback (`Degraded`), or deletion, RolloutGuard automatically removes the managed header rule, restores `100/0` weights, and scales the canary Deployment to `0`.

#### Gateway API Traffic Mirroring & Kubernetes Job Analysis

`spec.trafficRouting.mirror` uses the Gateway API `RequestMirror` filter (supported by `sigs.k8s.io/gateway-api` v1.7.1, including `percent`) to shadow a copy of live requests to the canary Service without changing the weighted split. At a `0%` step this is a dark launch: the canary sees real production traffic, but no user receives a canary response.

`provider: job` on a `MetricTemplate` runs a Kubernetes `Job` (smoke test, k6 load check, integration test) once per rollout cycle and step. The check stays pending while the Job runs (pending never counts toward `failureLimit` or `inconclusiveLimit`), passes when the Job succeeds, and fails, triggering the normal failure and rollback handling, when the Job fails.

```yaml
apiVersion: rollout.kayd.dev/v1alpha1
kind: MetricTemplate
metadata:
  name: smoke-test
spec:
  provider: job
  job:
    image: curlimages/curl:8.10.1
    command: ["sh", "-c"]
    args:
      - curl -sf "http://{{.CanaryService}}.{{.Namespace}}.svc/healthz"
    env:
      - name: ROLLOUT
        value: "{{.Rollout}}"
      - name: CANARY_IMAGE
        value: "{{.CanaryImage}}"
    backoffLimit: 0               # default 0: fail fast (0-6)
    activeDeadlineSeconds: 120    # default 120 (10-3600)
    ttlSecondsAfterFinished: 300  # default 300 (0-86400)
---
apiVersion: rollout.kayd.dev/v1alpha1
kind: CanaryRollout
metadata:
  name: sample-api-mirror
spec:
  targetRef:
    name: sample-api
  canaryImage: ghcr.io/org/sample-api:v2.0.0
  trafficRouting:
    httpRouteRef:
      name: sample-api-route
    mirror:
      enabled: true
      percent: 25                # optional, 1-100; defaults to 100
  analysis:
    templates:
      - name: smoke-test
    failureLimit: 1
  steps:
    - setWeight: 0               # 0% public traffic; mirrored requests still reach the canary
      manualGate: true
    - setWeight: 25
      pause: 1m
    - setWeight: 100
```

While the canary weight is below `100`, RolloutGuard idempotently adds the mirror filter to every primary `HTTPRoute` rule (skipping the managed `rolloutguard-canary-header` rule) and keeps at least 1 canary replica running at `0%`. User-defined filters and rules are preserved. The managed mirror filter is removed when the weight reaches `100`, and on promotion, rollback, or deletion. `kubectl rolloutguard watch` and `status --dashboard` show a `Mirror:` line while mirroring is enabled.

Job `args` and `env` values support the Go template variables `{{.Namespace}}`, `{{.Rollout}}`, `{{.CanaryService}}`, `{{.StableService}}`, `{{.CanaryImage}}`, and `{{.StepIndex}}`. Analysis Jobs are named deterministically, owned by the `CanaryRollout` (so they are garbage-collected with it), and labeled `rollout.kayd.dev/rollout`, `rollout.kayd.dev/template`, and `rollout.kayd.dev/step`.

#### Statistical Canary Analysis (Mann-Whitney U & Welch's t-test)

Static thresholds compare one instant-query value against a fixed number. Statistical canary analysis instead compares the *distribution* of recent samples from the canary and the stable baseline, and asks whether the difference is statistically significant and large enough to matter.

Set `spec.statistical` on a `MetricTemplate` with `provider: prometheus` and `prometheus.baselineQuery`. RolloutGuard then calls Prometheus `/api/v1/query_range` for both queries over `rangeWindow` (default `5m`) at `rangeStep` (default `15s`), collects every finite sample across the returned series, and runs the configured test. See [`examples/statistical-canary.yaml`](examples/statistical-canary.yaml).

| Field | Default | Description |
| --- | --- | --- |
| `method` | `mannWhitneyU` | `mannWhitneyU` (rank-based, no normality assumption) or `welchT` (unequal-variance t-test). |
| `direction` | `lowerIsBetter` | `lowerIsBetter` (latency, error rate: fail when the canary is significantly higher), `higherIsBetter` (success rate, throughput: fail when the canary is significantly lower), or `twoSided` (fail on a significant shift either way). |
| `alpha` | `"0.05"` | Significance level in `(0, 0.5]`. |
| `minSamples` | `10` | Minimum finite samples required in both groups (>= 2). Below this the check is inconclusive. |
| `minEffectSize` | `"0"` | Minimum absolute effect size required in addition to `p < alpha`. `0` disables the guard. |
| `rangeWindow` | `5m` | How far back `query_range` looks. |
| `rangeStep` | `15s` | `query_range` resolution. |

The tests are implemented in pure Go (`internal/analysis/stats`, standard library only):

- **Mann-Whitney U** ranks the pooled samples with average ranks for ties, applies the tie correction to the variance and a continuity correction, and computes p-values from the normal approximation (`math.Erfc`). Its effect size is **Cliff's delta** in `[-1, 1]`, positive when the canary tends to be higher than the baseline.
- **Welch's t-test** uses the unequal-variance t-statistic and Welch-Satterthwaite degrees of freedom, with Student-t p-values from the regularized incomplete beta function (continued fraction). Its effect size is **Cohen's d**; the relative mean shift `(mean(canary) - mean(baseline)) / |mean(baseline)|` is also computed. Two constant samples give `p = 1` when equal and `p = 0` when they differ in the tested direction.

A check **fails** (counts toward `failureLimit`, which can trigger automatic rollback) only when `p < alpha`, `|effect size| >= minEffectSize` (when `minEffectSize > 0`), and the shift is in the degraded direction. Otherwise it passes, so an improvement never fails a one-sided test, and a tiny but statistically significant shift can be ignored with `minEffectSize`. Too few samples returns **inconclusive** and follows `analysis.inconclusiveLimit`.

The latest statistical result is stored in `status.lastStatisticalAnalysis` (`template`, `method`, `direction`, `verdict`, `pValue`, `effectSize`, `baselineSamples`, `canarySamples`), and `kubectl rolloutguard status` prints it:

```text
Statistical:   latency-statistical (mannWhitneyU Fail): p=0.0012, effect=0.84, n=20/20
```

#### Signed Webhook Alerts & Rollout Revision History

`spec.notifications.webhooks` sends rollout lifecycle events as HTTP POST requests with a JSON body:

```yaml
apiVersion: rollout.kayd.dev/v1alpha1
kind: CanaryRollout
metadata:
  name: sample-api-rollout
spec:
  targetRef:
    name: sample-api
  canaryImage: ghcr.io/org/sample-api:v2.0.0
  revisionHistoryLimit: 10        # keep the last 1-50 terminal rollout cycles in status.history (default 10)
  notifications:
    webhooks:
      - name: chatops
        url: https://hooks.example.com/rolloutguard
        secretRef:                # optional; when omitted, deliveries are unsigned
          name: rolloutguard-webhook
          key: signing-key        # key in Secret rolloutguard-webhook (same namespace)
        events:                   # optional; empty means all lifecycle events
          - RolloutCompleted
          - RolloutRolledBack
          - RolloutAborted
        timeoutSeconds: 5         # per-attempt timeout, 1-30 (default 5)
  steps:
    - setWeight: 25
      pause: 1m
    - setWeight: 100
```

Events are `RolloutStarted`, `StepPromoted`, `ManualGateWaiting`, `RolloutCompleted`, `RolloutRolledBack`, and `RolloutAborted`. Each is sent once per actual state transition, never on steady-state re-reconciles. The payload contains `event`, `timestamp`, `namespace`, `rollout`, `phase`, `stepIndex`, `currentWeight`, `stableImage`, `canaryImage`, `reason`, and `message`.

Every delivery sets `Content-Type: application/json`, `User-Agent: rolloutguard`, `X-RolloutGuard-Event: <event>`, and a unique `X-RolloutGuard-Delivery` id (stable across retries). When `secretRef` is set, the controller reads the signing key from that Secret in the rollout's namespace and adds `X-RolloutGuard-Signature-256: sha256=<lowercase hex HMAC-SHA256>` computed over the exact raw request body. If the Secret or key cannot be read, the delivery is dropped rather than sent unsigned.

Deliveries run asynchronously on a bounded worker pool with a bounded queue, so a slow or unreachable endpoint never blocks reconciliation. Each delivery is attempted up to 3 times on 5xx responses or transport errors (including timeouts), with no retry on 4xx. Outcomes are counted in `rolloutguard_webhook_deliveries_total{event,result}` (`result` is `success` or `error`).

Verify a signature on the receiver by computing the HMAC over the raw body and comparing in constant time:

```python
import hashlib, hmac

def verify(secret: bytes, raw_body: bytes, signature_header: str) -> bool:
    expected = "sha256=" + hmac.new(secret, raw_body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(expected, signature_header)
```

When a rollout cycle reaches a terminal outcome, RolloutGuard appends an entry to `status.history` with `revision` (1, 2, ...), `image` (the canary image), `previousImage` (the stable image), `outcome` (`Completed`, `RolledBack`, or `Aborted`), `startedAt`, `finishedAt`, `finalStepIndex`, `reason`, and `message`. Re-reconciling a finished rollout never adds duplicates, and history is trimmed to `spec.revisionHistoryLimit`, keeping the newest entries. View it with:

```bash
kubectl rolloutguard history sample-api-rollout
kubectl rolloutguard history sample-api-rollout -n production -o json   # or -o yaml
```

```text
REVISION   OUTCOME      IMAGE TRANSITION                            DURATION   FINISHED               REASON
1          Completed    ghcr.io/org/sample-api:v1 -> ...:v2         2m5s       2026-12-20T10:02:05Z   RolloutSucceeded
2          RolledBack   ghcr.io/org/sample-api:v2 -> ...:v3-bad     41s        2026-12-21T09:14:41Z   AnalysisFailed
```

#### Blue-Green Deployment Strategy (`spec.blueGreen`)

Set `spec.blueGreen` instead of `spec.steps` to use the Blue-Green strategy. The two are mutually exclusive, and `spec.steps` stays required for canary rollouts, so existing canary manifests behave exactly as before. Both rules are enforced by CRD CEL validation and by the admission webhook.

With Blue-Green, the new (green) revision runs as the preview Deployment (`<rollout>-canary`) at full baseline capacity while 100% of live traffic stays on the active (blue) revision. Operators can test green through the preview Service (`blueGreen.previewService`, defaulting to the canary Service) or through `trafficRouting.headerRouting`. With a Gateway API `HTTPRoute`, cutover is a single update that moves the route from 100/0 to 0/100. Without an `HTTPRoute`, RolloutGuard switches the selector of the active Service (`blueGreen.activeService`) between the revisions; this requires the stable Pods to carry the label `rollout.kayd.dev/role: stable`.

| Field | Default | Description |
| --- | --- | --- |
| `activeService` | `trafficRouting.stableServiceName` or `targetRef.name` | Service that receives live traffic. |
| `previewService` | `trafficRouting.canaryServiceName` or `<rollout>-canary` | Service used to test the preview revision before cutover. |
| `autoPromotionEnabled` | `false` | When `false`, the rollout waits for `kubectl rolloutguard promote <name>` (or annotation `rollout.kayd.dev/promote: step\|full`) once the preview is ready and pre-promotion analysis passes. |
| `autoPromotionSeconds` | `0` | Delay before automatic cutover. Only valid when `autoPromotionEnabled: true`. |
| `scaleDownDelaySeconds` | `30` | Keeps the previous active revision warm after cutover so rollback is instant. |
| `prePromotionAnalysis` | none | `AnalysisSpec` (`templates`, `failureLimit`, `inconclusiveLimit`) run against the preview before cutover. Failure rolls back without ever sending live traffic to green. |
| `postPromotionAnalysis` | none | `AnalysisSpec` run during the scale-down delay after cutover. Failure switches traffic back to the warm previous revision and marks the rollout `Degraded`. |

`status.blueGreen` reports `state` (`PreviewProvisioning`, `PreviewReady`, `PrePromotionAnalysis`, `WaitingApproval`, `AutoPromotionDelay`, `ScaleDownDelay`, `Finalizing`, `Completed`, `RolledBack`), the resolved Services, `previewReady`, `activeSelector` (`blue` or `green`), `cutoverAt`, and `scaleDownAt`. After the delay, RolloutGuard updates the target Deployment to the new image, waits for it to become available, returns live traffic to the active Service, scales the preview down, records revision history, and marks the rollout `Succeeded`. `spec.abort` at any point returns traffic to blue. See [`examples/blue-green-rollout.yaml`](examples/blue-green-rollout.yaml).

`kubectl rolloutguard list` shows a `STRATEGY` column (`Canary` or `BlueGreen`) and, for Blue-Green rollouts, the Blue-Green state in the `STEP` column. `status` and `watch` print the strategy, Blue-Green state (including the scale-down countdown), which revision is live, and the active/preview Services. The embedded live Web UI shows a Blue-Green badge, a Blue-Green strategy card, and labels the traffic-flow visualizer BLUE/GREEN with a dashed preview lane while live traffic is still on blue.

#### Weighted multi-metric canary scoring

By default every `MetricTemplate` referenced by an analysis configuration must pass. Setting `scoring` on `spec.analysis` (or on `spec.blueGreen.prePromotionAnalysis` / `postPromotionAnalysis`) switches that configuration to Kayenta-style weighted scoring:

- Each entry in `templates` may set `weight` (1-100, default 1) and `critical` (default `false`).
- `scoring.passScore` (default 80) and `scoring.marginalScore` (default 60, must be `<= passScore`) are percentages from 0 to 100.
- `score = 100 * sum(weights of passing metrics) / sum(weights of scored metrics)`.
- `scoring.inconclusivePolicy` decides how inconclusive metrics (for example an empty Prometheus vector) count: `Exclude` (default) leaves them out of the denominator, and `CountAsZero` keeps their weight in the denominator with no contribution. If every metric is inconclusive, the evaluation is treated as inconclusive.
- Verdicts: `Pass` when the score is at least `passScore`, `Marginal` when it is at least `marginalScore` but below `passScore`, and `Fail` when it is below `marginalScore`. A failed `critical` metric forces `Fail` regardless of the score.
- `Pass` advances the step (or passes the Blue-Green gate). `Marginal` holds the current step and counts against `inconclusiveLimit`, or against `failureLimit` when `inconclusiveLimit` is unset, exactly like an inconclusive check. `Fail` counts against `failureLimit` and rolls back once that limit is reached.
- The result is recorded in `status.lastAnalysisScore` (`score`, `verdict`, `passScore`, `marginalScore`, `criticalFailure`, `evaluatedAt`, and a per-metric breakdown of `name`, `weight`, `critical`, `outcome`, `contribution`, and `message`). `kubectl rolloutguard status` and `watch` print it as `Canary Score`, and the embedded Web UI shows a Canary Score card with the threshold markers and the per-metric breakdown.
- Each scored evaluation emits an `AnalysisScorePass`, `AnalysisScoreMarginal`, or `AnalysisScoreFail` Event, sets the `rollout.analysis.score` and `rollout.analysis.verdict` span attributes, and updates the `rolloutguard_analysis_score` gauge and `rolloutguard_analysis_score_verdicts_total` counter.

See [`examples/weighted-scoring-canary.yaml`](examples/weighted-scoring-canary.yaml).

### 3. Control Rollouts with `kubectl rolloutguard`

```bash
make build-cli          # builds bin/kubectl-rolloutguard
make install-cli        # installs to $(go env GOPATH)/bin for `kubectl rolloutguard`

kubectl rolloutguard list -A
kubectl rolloutguard status sample-api-rollout -w --exit-on-complete
kubectl rolloutguard pause sample-api-rollout
kubectl rolloutguard resume sample-api-rollout
kubectl rolloutguard promote sample-api-rollout          # advance one step
kubectl rolloutguard promote sample-api-rollout --full   # promote immediately to 100%
kubectl rolloutguard abort sample-api-rollout
kubectl rolloutguard history sample-api-rollout          # terminal rollout cycles (revision history)
kubectl rolloutguard undo sample-api-rollout             # roll back to the previous completed revision
kubectl rolloutguard undo sample-api-rollout --to-revision 2 --dry-run   # preview a rollback to revision 2
kubectl rolloutguard version

# Live terminal dashboard (Ctrl+C to exit)
kubectl rolloutguard watch sample-api-rollout
kubectl rolloutguard watch sample-api-rollout --until-complete          # exit on Succeeded or Degraded
kubectl rolloutguard watch sample-api-rollout --plain                   # ASCII, no colors or cursor control
kubectl rolloutguard status sample-api-rollout --dashboard              # print one dashboard frame
kubectl rolloutguard status sample-api-rollout -w --dashboard           # same dashboard from status --watch
```

`watch` redraws a dashboard in place on a terminal: the rollout name and namespace, a phase badge (`[ ANALYZING ]`, `[ SUCCEEDED ]`, `[ DEGRADED ]`, ...; colored on a TTY or with `--color`), the stable and canary images, a canary traffic weight bar such as `Canary Weight   [████████░░░░░░░░░░░░] 40% (step 1/4)`, analysis counters (`Failed: 0/2 | Inconclusive: 0/3`) with the latest analysis message, and the most recent Kubernetes Events for that `CanaryRollout` (deduplicated, newest first, bounded by `--events`, default 8). When output is not a terminal, or with `--plain`, it prints plain ASCII frames and only reprints when something changed. Plain `status` and `status --watch` output is unchanged.

#### Install the CLI from a release or with Krew

Release archives are built by GoReleaser for `linux`, `darwin`, and `windows` on `amd64` and `arm64`. Linux and macOS archives are `.tar.gz`; Windows archives are `.zip`. Keep the original archive filename so that `sha256sum` can find it:

```bash
VERSION=1.2.0   # release version without the leading "v"
ARCHIVE="rolloutguard_${VERSION}_linux_amd64.tar.gz"
curl -sSfL -O "https://github.com/Kayd-06/rolloutguard/releases/download/v${VERSION}/${ARCHIVE}"
curl -sSfL -o checksums.txt "https://github.com/Kayd-06/rolloutguard/releases/download/v${VERSION}/checksums.txt"
grep " ${ARCHIVE}$" checksums.txt | sha256sum -c -
tar -xzf "${ARCHIVE}" kubectl-rolloutguard
sudo install kubectl-rolloutguard /usr/local/bin/kubectl-rolloutguard
kubectl rolloutguard version
```

The CLI can also be built directly from a release tag with Go 1.27 or later:

```bash
go install github.com/Kayd-06/rolloutguard/cmd/kubectl-rolloutguard@v1.2.0
```

The Krew manifest template lives at [`deploy/krew/rolloutguard.yaml`](deploy/krew/rolloutguard.yaml). Fill in the release tag and the `sha256` values from that release's `checksums.txt`, then:

```bash
kubectl krew install --manifest rolloutguard.yaml
kubectl rolloutguard watch sample-api-rollout
```

#### Undo to a previous revision

`kubectl rolloutguard undo <name> [--to-revision N] [--dry-run]` sets `spec.canaryImage` to the image of an earlier revision in `status.history`, and the controller then rolls that image out as a new cycle.

- Without `--to-revision`, it picks the most recent `Completed` revision whose image differs from the current `spec.canaryImage`. If there is none, it falls back to the latest history entry's `previousImage`.
- `--to-revision N` uses the image recorded for revision `N`, and lists the available revisions if `N` is not in `status.history`.
- The rollout must be in a terminal phase (`Succeeded` or `Degraded`). If a rollout is still active, abort it first.
- `undo` clears `spec.paused` and `spec.abort` so the restored revision can roll out.
- `--dry-run` prints the planned change without modifying the cluster.

### 4. Watch Rollouts in the Embedded Live Web UI

The manager can serve an embedded, **read-only** web dashboard. The dashboard, its CSS, and its JavaScript are compiled into the controller binary with `go:embed`, so it has no build step and loads no external fonts, scripts, or CDNs. It works fully offline and in air-gapped clusters. It is disabled by default. Enable it with `--ui-bind-address` (for example `:8090`); an empty value or `0` keeps it disabled, matching the `--metrics-bind-address` convention.

The dashboard only answers `GET` and `HEAD` requests and returns `405 Method Not Allowed` for every other method. It has no mutation endpoints and needs no extra RBAC, because it reads `CanaryRollout`s and Deployment replica counts from the manager's cache instead of the Kubernetes API server. Responses carry strict security headers (`Content-Security-Policy` limited to `'self'`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`), and the browser code inserts every Kubernetes value with `textContent`.

```bash
# Run locally against your current kubeconfig context
go run ./cmd/manager --ui-bind-address=:8090
# open http://localhost:8090

# Or enable it in the Helm chart (adds --ui-bind-address=:8090, container port "ui",
# and a ClusterIP Service named <release>-ui if <release> contains "rolloutguard",
# or <release>-rolloutguard-ui otherwise)
helm upgrade --install rolloutguard deploy/helm/rolloutguard -n rolloutguard-system --create-namespace --set ui.enabled=true

kubectl -n rolloutguard-system port-forward svc/rolloutguard-ui 8090:8090
# open http://localhost:8090
```

Every controller replica serves the dashboard. The page shows a live connection indicator (`Live` / `Reconnecting`), namespace and phase filters, a search box, and summary counts (Total, Progressing, Waiting Approval, Paused, Succeeded, Rolled Back). Each rollout row shows its phase, canary image, stable/canary traffic split, current step, and statistical verdict. Selecting a rollout opens a detail panel with the canary step progression (weights, pauses, manual gates), traffic routing badges (Gateway API weighted routing, header routing, traffic mirroring, replicas), a statistical canary analysis card (`status.lastStatisticalAnalysis`: template, method, direction, verdict, p-value, effect size, sample counts), the Conditions table, and the revision history timeline (`status.history`). The dashboard adds a live traffic-flow visualizer driven by the current canary weight, pointer-tracked 3D tilt on the KPI and analysis cards, scroll-reveal sections, keyboard shortcuts (`↑`/`↓` or `j`/`k` to move between rollouts, `/` to focus search, `Esc` to clear filters), and copy buttons for `kubectl rolloutguard promote`, `abort`, `watch`, and `undo` commands. When `status.lastAnalysisScore` is present, a Canary Score card shows the 0-100 weighted score with `marginalScore` and `passScore` markers, the verdict, and each metric's weight, outcome, and contribution. The statistical analysis card plots the p-value against `α = 0.05` on a log scale and shows an effect-size meter. Animations are disabled when the browser requests reduced motion.

| Endpoint | Description |
| --- | --- |
| `GET /` | Embedded single-page dashboard. |
| `GET /api/healthz` | `{"status":"ok"}`. |
| `GET /api/rollouts` | JSON snapshot of all `CanaryRollout`s sorted by `namespace/name`, with summary counts. Optional `?namespace=` and `?phase=` filters. |
| `GET /api/rollouts/{namespace}/{name}` | JSON detail for one rollout (`404` if it does not exist). |
| `GET /api/events` | Server-Sent Events stream. It sends a `rollouts` event with the current snapshot on connect, then another `rollouts` event only when the snapshot changes (checked about every 1.5s), plus `: keepalive` comments every 15 seconds. |

Browsers without Server-Sent Events support poll `/api/rollouts` every 3 seconds. The dashboard has no authentication of its own, so keep the Service cluster-internal (the default `ClusterIP`) and reach it through `kubectl port-forward` or an authenticating proxy.

## Metrics

The controller exposes Prometheus metrics on `/metrics` (port `8080` by default), alongside the standard controller-runtime metrics.

```bash
kubectl -n rolloutguard-system port-forward svc/rolloutguard-metrics 8080:8080
curl -s http://localhost:8080/metrics | grep '^rolloutguard_'
```

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `rolloutguard_rollout_phase` | Gauge | `namespace`, `name`, `phase` | 1 for the rollout's current phase, 0 for the other phases. Removed when the rollout is deleted. |
| `rolloutguard_step_promotions_total` | Counter | `namespace`, `rollout` | Number of step promotions. |
| `rolloutguard_rollbacks_total` | Counter | `namespace`, `rollout`, `reason` | Rollbacks. `reason` is `slo_breach`, `inconclusive_limit`, `abort`, `pre_promotion_analysis`, or `post_promotion_analysis`. |
| `rolloutguard_analysis_evaluations_total` | Counter | `provider`, `result` | Analysis evaluations by provider (`prometheus`, `http`, `job`). Results are `passed`, `failed`, `inconclusive`, `error`, and `pending`. |
| `rolloutguard_analysis_duration_seconds` | Histogram | `provider` | Duration of analysis evaluations. |
| `rolloutguard_analysis_score` | Gauge | `namespace`, `rollout` | Latest weighted analysis score (0-100). |
| `rolloutguard_analysis_score_verdicts_total` | Counter | `namespace`, `rollout`, `verdict` | Weighted evaluations by verdict (`Pass`, `Marginal`, `Fail`). |
| `rolloutguard_webhook_deliveries_total` | Counter | `event`, `result` | Notification deliveries. `result` is `success` or `error`. |

Set `metrics.serviceMonitor.enabled=true` to create a Prometheus Operator `ServiceMonitor` (default scrape interval `30s`, timeout `10s`). Use `metrics.serviceMonitor.additionalLabels` to match your Prometheus discovery rules. `metrics.secure=true` serves metrics over HTTPS.

Set `grafanaDashboard.enabled=true` to create a ConfigMap with an eight-panel Grafana dashboard covering active and degraded rollouts, lifecycle phases, step promotions, rollbacks, analysis rates, and analysis latency. The default label `grafana_dashboard: "1"` lets a Grafana sidecar discover it. Change `grafanaDashboard.namespace`, `labels`, or `annotations` if the sidecar looks elsewhere.

## Supply Chain: SBOM and Signatures

- **Container images** (`ghcr.io/kayd-06/rolloutguard`) are built for `linux/amd64` and `linux/arm64` by `.github/workflows/images.yml`. The `Dockerfile` compiles the manager on the builder's native platform (`FROM --platform=$BUILDPLATFORM`) and cross-compiles with `GOOS=$TARGETOS GOARCH=$TARGETARCH`, and the distroless final stage has no `RUN` steps, so `arm64` images build without QEMU emulation. Buildx attaches an SBOM and max-mode provenance attestations, and the pushed image digest is signed with keyless Cosign (GitHub OIDC).
- **OCI Helm charts** (`oci://ghcr.io/kayd-06/charts/rolloutguard`) are packaged, pushed, and signed by digest with keyless Cosign by `.github/workflows/helm-chart.yml` on `v*` tags (or by manual `workflow_dispatch`). Verify a chart with the `cosign verify` command in [Install the signed OCI Helm chart from GHCR](#install-the-signed-oci-helm-chart-from-ghcr).
- **CLI releases** are built by GoReleaser (`.goreleaser.yaml`, `.github/workflows/release.yml`) on `v*` tags and publish archives, `checksums.txt`, an SPDX SBOM (`*.sbom.json`) per archive, and a keyless Cosign signature and certificate for `checksums.txt` (`checksums.txt.sig`, `checksums.txt.pem`).

```bash
# Verify the container image signature
cosign verify ghcr.io/kayd-06/rolloutguard:1.2.0 \
  --certificate-identity-regexp '^https://github.com/Kayd-06/rolloutguard/\.github/workflows/images\.yml@refs/(heads/main|tags/v.*)$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# Inspect the SBOM and provenance attestations attached to the image
docker buildx imagetools inspect ghcr.io/kayd-06/rolloutguard:1.2.0 --format '{{ json .SBOM }}'
docker buildx imagetools inspect ghcr.io/kayd-06/rolloutguard:1.2.0 --format '{{ json .Provenance }}'

# Verify the CLI release checksums signature
cosign verify-blob checksums.txt \
  --signature checksums.txt.sig \
  --certificate checksums.txt.pem \
  --certificate-identity-regexp '^https://github.com/Kayd-06/rolloutguard/\.github/workflows/release\.yml@refs/tags/v.*$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Container image tags:

| Tag | Published on | Example |
| --- | --- | --- |
| `<major>.<minor>.<patch>` | Release tag | `1.2.0` |
| `<major>.<minor>` | Release tag | `1.2` |
| `latest` | Most recent release | `latest` |
| `main` | Push to `main` | `main` |
| `sha-<commit>` | Push to `main` or a release tag | `sha-d96fcfd` |

Build the multi-arch image locally without pushing:

```bash
docker buildx build --platform linux/amd64,linux/arm64 --output type=oci,dest=rolloutguard-multiarch.tar .
goreleaser check && goreleaser release --snapshot --clean   # local snapshot release of kubectl-rolloutguard
```

## OpenTelemetry Distributed Tracing

Tracing is disabled by default; the manager uses a no-op tracer until an OTLP endpoint is configured. When enabled, the manager exports spans over **OTLP/HTTP** (standard collector port `4318`, path `/v1/traces`) using a `ParentBased(TraceIDRatioBased(ratio))` sampler and the W3C `TraceContext` + `Baggage` propagators.

| Manager flag | Helm value | Default | Description |
| --- | --- | --- | --- |
| `--otel-endpoint` | `telemetry.otlpEndpoint` | `""` | OTLP/HTTP collector endpoint (`host:port` or `http(s)://host:port`). Empty disables tracing; falls back to `OTEL_EXPORTER_OTLP_ENDPOINT`. |
| `--otel-insecure` | `telemetry.insecure` | `false` | Use plain HTTP instead of TLS (an `http://` endpoint is always treated as insecure). |
| `--otel-sample-ratio` | `telemetry.sampleRatio` | `1.0` | Fraction of root traces sampled, between 0 and 1. |
| `--max-concurrent-reconciles` | `controller.maxConcurrentReconciles` | `4` | Maximum number of `CanaryRollout`s reconciled concurrently. |

```bash
helm upgrade --install rolloutguard deploy/helm/rolloutguard -n rolloutguard-system --create-namespace --set telemetry.otlpEndpoint=http://otel-collector.observability:4318   --set telemetry.insecure=true   --set telemetry.sampleRatio=0.25
```

Each `CanaryRollout.Reconcile` starts a root span (attributes `rollout.namespace`, `rollout.name`, `rollout.phase`, `rollout.step_index`, `rollout.weight`; errors are recorded) with child spans for:

- `traffic.SetWeight` / `traffic.Reset` (`traffic.backend`, `traffic.canary_weight`) and `traffic.HTTPRouteUpdate` (`httproute.namespace`, `httproute.name`) in `internal/traffic`.
- `analysis.Evaluate` and per-template `analysis.EvaluateTemplate` (`analysis.template`, `analysis.provider`, `analysis.result`) in `internal/analysis`.
- `notify.WebhookDispatch` and per-attempt `notify.WebhookAttempt` (`webhook.name`, `webhook.event`, `webhook.attempt`, `http.status_code`) in `internal/notify`. Deliveries run asynchronously, so the originating reconcile's span context is carried with each queued delivery to keep them in the same trace. Outgoing webhook requests carry the W3C `traceparent` (and `baggage`) headers so receivers can continue the trace.

## Benchmarks

The microbenchmarks are in [`internal/controller/benchmark_test.go`](internal/controller/benchmark_test.go). The results below were recorded when the benchmarks were added in [#5](https://github.com/Kayd-06/rolloutguard/pull/5); the scale results further down were recorded for [#11](https://github.com/Kayd-06/rolloutguard/pull/11).

Measured with `go test -bench=. -benchmem -run=^$ ./internal/...` on `linux/amd64` (`Intel(R) Xeon(R) Processor`, `go1.27.3`):

| Benchmark | Time / op | Bytes / op | Allocs / op |
| --- | ---: | ---: | ---: |
| `BenchmarkCalculateReplicaSplit` | `3.56 ns/op` | `0 B/op` | `0 allocs/op` |
| `BenchmarkGatewayRouteWeightUpdate` | `28.45 ns/op` | `8 B/op` | `2 allocs/op` |
| `BenchmarkPromQLTemplateRender` | `5.50 µs/op` | `4,163 B/op` | `48 allocs/op` |
| `BenchmarkReconcileProgressing` | `5.89 ms/op` | `3.76 MB/op` | `10,731 allocs/op` |

### 100-Rollout Concurrent Scale Benchmark

`internal/controller/scale_benchmark_test.go` runs a real `envtest` kube-apiserver with the `CanaryRolloutReconciler` (`MaxConcurrentReconciles: 8`), pre-creates a target Deployment and Service per rollout, then creates `N` `CanaryRollout`s concurrently (steps `20% -> 50% -> 100%`, no soak pause) and waits until all `N` reach `Succeeded`. `TestScaleHarnessSmoke` (`N=5`) runs in every `go test ./...`; the full `N=100` run is opt-in:

```bash
ROLLOUTGUARD_SCALE_TEST=1 go test -v -count=1 -run TestScale100ConcurrentRollouts ./internal/controller
```

Measured on `linux/amd64` (`Intel(R) Xeon(R) Processor`, 8 CPUs, `go1.27.3`):

| Metric | Value |
| --- | ---: |
| Concurrent rollouts (N) | 100 |
| MaxConcurrentReconciles | 8 |
| Total convergence time | 3.426 s |
| Total reconciles | 1,203 |
| Reconcile errors | 0 |
| Throughput | 351.2 reconciles/sec |
| Reconcile latency p50 | 7.071 ms |
| Reconcile latency p95 | 20.211 ms |
| Reconcile latency p99 | 27.767 ms |
| Reconcile latency max | 100.607 ms |
| HeapAlloc (before -> after) | 4.22 MiB -> 8.95 MiB |
| TotalAlloc during run | 154.57 MiB |
| GC cycles during run | 30 |
| Heap objects after | 83,499 |

This test uses envtest and no analysis templates, so the timings do not include scheduling real Pods or waiting for Prometheus. Convergence time runs from just before the concurrent `CanaryRollout` creation until all 100 report `Succeeded` (polled every 20 ms). Latency percentiles use the nearest-rank method over every reconcile recorded up to convergence. Heap figures come from `runtime.ReadMemStats` for the whole test process (including the controller-runtime client and cache), taken after a forced GC before creation and immediately after convergence.

## API Versions: `v1alpha1`, `v1beta1`, CEL Validation, and Conversion

RolloutGuard serves two identical API versions of `CanaryRollout` and `MetricTemplate`:

| Version | Served | Storage | Role |
| --- | --- | --- | --- |
| `rollout.kayd.dev/v1alpha1` | yes | no | Spoke. Existing manifests, Helm installs, the controller, and `kubectl rolloutguard` keep using it unchanged. |
| `rollout.kayd.dev/v1beta1` | yes | **yes** | Hub (`+kubebuilder:storageversion`). New objects are persisted as `v1beta1`. |

Because the schemas are identical, conversion between the versions is a lossless copy. `v1beta1.CanaryRollout` and `v1beta1.MetricTemplate` implement `conversion.Hub`, and the `v1alpha1` types implement `conversion.Convertible` (`ConvertTo`/`ConvertFrom`) in `api/v1alpha1/*_conversion.go`.

### Declarative CRD CEL validation

Both versions carry `x-kubernetes-validations` rules, so the kube-apiserver enforces these invariants even when the admission webhooks are disabled or bypassed:

| Field | Rule | Message |
| --- | --- | --- |
| `spec.targetRef` | `self == oldSelf` | `targetRef is immutable once created` |
| `spec.trafficRouting` | `!has(self.headerRouting) \|\| has(self.httpRouteRef)` | `headerRouting requires httpRouteRef` |
| `spec.trafficRouting` | `!has(self.mirror) \|\| !has(self.mirror.enabled) \|\| !self.mirror.enabled \|\| has(self.httpRouteRef)` | `mirror requires httpRouteRef` |
| `spec.notifications.webhooks[]` | `self.url.startsWith('http://') \|\| self.url.startsWith('https://')` | `webhook url must start with http:// or https://` |
| `MetricTemplate` `spec` | `self.provider != 'prometheus' \|\| (has(self.prometheus) && has(self.prometheus.query) && size(self.prometheus.query) > 0)` | `prometheus.query is required when provider is prometheus` |
| `MetricTemplate` `spec` | `self.provider != 'http' \|\| (has(self.http) && has(self.http.url) && size(self.http.url) > 0)` | `http.url is required when provider is http` |
| `MetricTemplate` `spec` | `self.provider != 'job' \|\| (has(self.job) && has(self.job.image) && size(self.job.image) > 0)` | `job.image is required when provider is job` |
| `CanaryRollout` `spec` | `has(self.blueGreen) \|\| (has(self.steps) && size(self.steps) > 0)` | `steps is required unless spec.blueGreen is set` |
| `CanaryRollout` `spec` | `!has(self.blueGreen) \|\| !has(self.steps) \|\| size(self.steps) == 0` | `spec.blueGreen and spec.steps are mutually exclusive` |
| `spec.blueGreen` | `!has(self.autoPromotionSeconds) \|\| self.autoPromotionSeconds == 0 \|\| (has(self.autoPromotionEnabled) && self.autoPromotionEnabled)` | `autoPromotionSeconds requires autoPromotionEnabled` |
| `ScoringSpec` | `!has(self.marginalScore) \|\| !has(self.passScore) \|\| self.marginalScore <= self.passScore` | `marginalScore must be <= passScore` |
| `MetricTemplate` `spec` | `!has(self.statistical) \|\| (self.provider == 'prometheus' && has(self.prometheus) && has(self.prometheus.baselineQuery) && size(self.prometheus.baselineQuery) > 0)` | `statistical requires provider prometheus with prometheus.baselineQuery set` |
| `MetricTemplate` `spec.interval` | `duration(self) > duration('0s')` | `interval must be a positive duration` |
| `MetricTemplate` `spec.statistical` | `!has(self.alpha) \|\| (double(self.alpha) > 0.0 && double(self.alpha) <= 0.5)` | `alpha must be in (0, 0.5]` |

Optional admission webhooks add defaults and reject conflicting rollouts that target the same Deployment or `HTTPRoute`. The mirror rule also accepts a `mirror` block that omits `enabled` (which defaults to `false`). The `MetricTemplate` rules point at the nested provider fields (`prometheus.query`, `http.url`, `job.image`) because that is where the schema stores them.

### Conversion webhook (optional)

The generated CRDs in `config/crd/bases/` and `deploy/helm/rolloutguard/crds/` use the default `spec.conversion.strategy: None`. Kubernetes then serves either version by rewriting `apiVersion`, which is safe because the schemas match. This keeps webhook-free installs, `envtest`, and the `kind` e2e suite working, since Helm does not template files under `crds/`.

To route conversion through the manager instead, enable the admission webhooks (`--enable-webhooks`, Helm `webhooks.enabled=true`) and apply the optional patches in `config/crd/patches/`:

```bash
# Point both CRDs at the manager's /convert endpoint (edit the service namespace/name if needed).
kubectl patch crd canaryrollouts.rollout.kayd.dev --type=merge --patch-file config/crd/patches/webhook_in_canaryrollouts.yaml
kubectl patch crd metrictemplates.rollout.kayd.dev --type=merge --patch-file config/crd/patches/webhook_in_metrictemplates.yaml

# Optional: let cert-manager inject the serving CA bundle into the CRDs.
kubectl patch crd canaryrollouts.rollout.kayd.dev --type=merge --patch-file config/crd/patches/cainjection_in_canaryrollouts.yaml
kubectl patch crd metrictemplates.rollout.kayd.dev --type=merge --patch-file config/crd/patches/cainjection_in_metrictemplates.yaml
```

With `--enable-webhooks`, the manager registers the conversion endpoint with `ctrl.NewWebhookManagedBy(mgr, &v1beta1.CanaryRollout{}).Complete()` (and the same for `MetricTemplate`). controller-runtime v0.25.3 detects the hub-and-spoke types and serves `conversion.NewWebhookHandler` on `/convert`. The patches assume release name `rolloutguard` in namespace `rolloutguard-system`, where the webhook Service is `rolloutguard-webhook` and the cert-manager Certificate is `rolloutguard-serving-cert`. If the conversion webhook is unreachable while `strategy: Webhook` is set, reads of the non-storage version fail, so leave the default `None` unless the webhook is deployed.

Example `v1beta1` resource:

```yaml
apiVersion: rollout.kayd.dev/v1beta1
kind: CanaryRollout
metadata:
  name: checkout
spec:
  targetRef:
    name: checkout
  canaryImage: checkout:v2
  steps:
    - setWeight: 20
    - setWeight: 100
```

## Testing & Local Development

Building from source requires Go 1.27 or later (`go 1.27.0` in `go.mod`).

```bash
make build                # build bin/manager
make manifests generate   # regenerate deepcopy, CRDs, RBAC, and webhook manifests
make lint                 # run golangci-lint
make test                 # run unit + real envtest integration tests with -race
go test ./internal/analysis -fuzz='^FuzzRenderTemplate$' -fuzztime=10s
go test ./internal/analysis/stats -fuzz='^FuzzStatisticalTests$' -fuzztime=10s
go test ./internal/webhook/v1alpha1 -fuzz='^FuzzCanaryRolloutWebhook$' -fuzztime=10s
bash test/e2e/run-kind-e2e.sh  # run live kind e2e (Gateway API weights, Prometheus PromQL gating, crash recovery)
```

`make manifests` writes CRDs to `config/crd/bases/`. After changing the API, copy the updated files to `deploy/helm/rolloutguard/crds/`:

```bash
cp config/crd/bases/*.yaml deploy/helm/rolloutguard/crds/
```

The test suite includes unit tests and `envtest` integration tests against a real kube-apiserver and etcd. The envtest cases cover canary promotion and rollback, CEL validation and API conversion, header routing and manual gates, mirroring and Job analysis, notifications and history, statistical analysis, weighted scoring, Blue-Green deployments, tracing, and the web UI.

There are six fuzz targets:

| Package | Fuzz targets |
| --- | --- |
| `internal/analysis` | `FuzzRenderTemplate`, `FuzzParsePrometheusValue`, `FuzzCheckThresholdsAndBaseline` |
| `internal/analysis/stats` | `FuzzStatisticalTests` |
| `internal/webhook/v1alpha1` | `FuzzCanaryRolloutWebhook`, `FuzzMetricTemplateWebhook` |

Go's `-fuzz` flag runs one fuzz target at a time. Normal `go test` runs execute the seed inputs of all six.

[`ci.yml`](.github/workflows/ci.yml) runs on every pull request and on pushes to `main`:

| CI job | What it checks |
| --- | --- |
| `golangci-lint` | Linting |
| `vet & codegen drift` | `go vet`, builds of the manager and CLI, generated-code drift, and matching CRDs in `config/crd/bases` and the Helm chart |
| `unit & envtest (-race)` | `go test -race ./...` with envtest assets |
| `helm lint & template` | Helm linting, rendering of the default and HA configurations, and chart packaging |
| `goreleaser & krew manifest` | GoReleaser configuration, snapshot CLI builds, and the Krew manifest |
| `docker build` | Controller image and multi-arch build without QEMU |
| `kind e2e` | Live end-to-end tests on a kind cluster |

### Live `kind` E2E Suite

The script needs an existing `kind` cluster (set `KIND_CLUSTER_NAME`), plus Docker, Helm, Go, kubectl, and `jq`.

`test/e2e/run-kind-e2e.sh` (CI job `kind e2e`) installs RolloutGuard from the Helm chart into a `kind` cluster together with the Gateway API `HTTPRoute` CRD and a live Prometheus (`test/e2e/prometheus.yaml`, 2s scrape interval) that scrapes the demo-app stable/canary pods and the RolloutGuard controller `/metrics`. A background traffic generator sends real HTTP requests to the canary Service.

1. **Promotion + Gateway API weights + crash recovery (`v1 -> v2`):** the `CanaryRollout` uses `trafficRouting.httpRouteRef` and a `prometheus` `MetricTemplate` that computes the canary 5xx ratio from `demo_http_requests_total`. The suite verifies `HTTPRoute` backendRef weights shift through intermediate splits (e.g. `80/20`, `50/50`), deletes the controller pod while the rollout is `Analyzing`, waits for the replacement pod to become Ready and hold the leader lease, checks the rollout resumed from its persisted step, and verifies promotion to `Succeeded` with weights reset to `100/0` and canary replicas scaled to 0.
2. **Live PromQL SLO rollback (`v2 -> v3-bad`):** the fault-injecting `v3-bad` canary returns HTTP 500s, Prometheus records the real 5xx spike, and the suite verifies the Prometheus SLO gate triggers automatic rollback to `Degraded`, restores `HTTPRoute` weights to `100/0`, scales the canary to 0, checks `kubectl-rolloutguard list`/`status`, and queries Prometheus for RolloutGuard's own controller metrics (`rolloutguard_rollbacks_total`, `rolloutguard_analysis_evaluations_total`).

Blue-Green, weighted scoring, statistical analysis, mirroring, and the web UI are covered by unit and envtest tests rather than this CI e2e suite. The local [demo](#two-minute-local-demo) runs a Blue-Green walkthrough manually.

On failure the script dumps controller logs, `CanaryRollout` status, `HTTPRoute` YAML, Prometheus targets/series, and traffic generator logs, and always removes the traffic generator on exit.

## Releases

All of the following has shipped. See [CHANGELOG.md](CHANGELOG.md) for details.

| Release | Date | Contents |
| --- | --- | --- |
| [v1.0.0](https://github.com/Kayd-06/rolloutguard/releases/tag/v1.0.0) | 2026-12-25 | Canary controller and CRDs (#1), Gateway API routing and SLO analysis (#2), Helm chart, admission webhooks, and leader election (#3), `kubectl` plugin (#4), demo app, kind e2e, and benchmarks (#5), live Prometheus e2e (#6), baseline SLO gates, Grafana dashboard, and fuzzing (#7), release engineering and terminal dashboard (#8), header routing and manual gates (#9), webhook alerts and revision history (#10), tracing and scale benchmark (#11), traffic mirroring and Job analysis (#12), CEL validation and `v1beta1` (#13), signed OCI Helm chart (#14) |
| [v1.1.0](https://github.com/Kayd-06/rolloutguard/releases/tag/v1.1.0) | 2026-12-27 | Statistical canary analysis (#17) and the embedded read-only web UI (#18) |
| [v1.2.0](https://github.com/Kayd-06/rolloutguard/releases/tag/v1.2.0) | 2026-12-27 | Blue-Green deployments (#20), weighted multi-metric scoring and `undo` (#21), one-command local kind demo (#22) |

## Limitations

- RolloutGuard manages `Deployment`s only and changes the image of one container per rollout. StatefulSets and DaemonSets are not supported.
- Weighted traffic splitting, header routing, and mirroring require the Gateway API `HTTPRoute` CRD and a Gateway implementation that supports the features you use. Plain canary traffic without an `HTTPRoute` is split by replica counts, which only approximates the requested weight.
- The controller is cluster-wide; the Helm chart has no option to restrict it to selected namespaces.
- Changing `spec.canaryImage` starts a new cycle only when the rollout is `Succeeded` or `Degraded` and `spec.abort` is `false`. Clear an earlier abort manually or use `kubectl rolloutguard undo`, which clears it.
- Without an `HTTPRoute`, Blue-Green switching requires stable Pods to have the label `rollout.kayd.dev/role: stable`.
- Webhook notifications are best effort. The in-memory queue holds 1,024 deliveries; if it is full, new deliveries are dropped and counted as errors. Deliveries do not follow redirects.
- The embedded web UI is read-only and has no built-in authentication. By default the metrics endpoint is plain HTTP.
- The Krew file is a manifest template that has to be filled in for each release.

## License

Apache License 2.0 — see [LICENSE](LICENSE).
