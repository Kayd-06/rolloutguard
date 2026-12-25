# RolloutGuard

Progressive canary delivery and automated SLO rollback Kubernetes operator written in Go using `controller-runtime`, Gateway API (`HTTPRoute`), Prometheus/HTTP SLO gates, admission webhooks, and a `kubectl` plugin.

## Architecture

```mermaid
flowchart LR
    User["kubectl / kubectl-rolloutguard"] --> API["Kubernetes API Server"]
    API -->|Mutate & Validate| WH["Admission Webhooks\n(Defaults + Conflict Guard)"]
    API -->|Watch| CTRL["CanaryRolloutReconciler\n(State Machine + Finalizer)"]
    CTRL -->|Weighted Split| GW["Gateway API HTTPRoute\n(or Replica-Ratio Fallback)"]
    CTRL -->|Manage| CANARY["<name>-canary Deployment"]
    CTRL -->|Evaluate SLOs| AN["TemplateAnalyzer\n(Prometheus PromQL / HTTP Probe)"]
    AN -->|Pass| CTRL
    AN -->|Breach >= FailureLimit| RB["Automatic Rollback\n(Restore Stable + 100/0 Traffic)"]
    CTRL -->|Expose| METRICS["Prometheus Metrics (/metrics)"]
```

### Rollout State Machine

```mermaid
stateDiagram-v2
    [*] --> Initializing
    Initializing --> Progressing
    Progressing --> Analyzing: Apply Step Weight
    Analyzing --> Progressing: SLO Passed & Soak Complete (Next Step)
    Analyzing --> Promoting: Final Step Passed
    Analyzing --> RollingBack: FailedChecks >= FailureLimit
    Progressing --> RollingBack: Manual Abort
    Analyzing --> RollingBack: Manual Abort
    Promoting --> Succeeded: Promote Stable Image & Reset 100/0
    RollingBack --> Degraded: Keep Stable Image & Reset 100/0
    Succeeded --> Initializing: New CanaryImage
    Degraded --> Initializing: New CanaryImage
```

## Quickstart

### 1. Install with Helm

```bash
helm upgrade --install rolloutguard deploy/helm/rolloutguard   --namespace rolloutguard-system   --create-namespace   --wait
```

Enable HA leader election, admission webhooks (with `cert-manager`), Prometheus Operator `ServiceMonitor`, and the auto-provisioned Grafana dashboard ConfigMap (`grafana_dashboard: "1"`):

```bash
helm upgrade --install rolloutguard deploy/helm/rolloutguard \
  --namespace rolloutguard-system \
  --create-namespace \
  --set replicaCount=2 \
  --set webhooks.enabled=true \
  --set webhooks.certManager.enabled=true \
  --set metrics.serviceMonitor.enabled=true \
  --set grafanaDashboard.enabled=true \
  --wait
```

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
  interval: 15s
  failureLimit: 2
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
kubectl rolloutguard version
```

## Benchmarks

Measured with `go test -bench=. -benchmem -run=^$ ./internal/...` on `linux/amd64` (`Intel(R) Xeon(R) Processor`, `go1.27.3`):

| Benchmark | Time / op | Bytes / op | Allocs / op |
| --- | ---: | ---: | ---: |
| `BenchmarkCalculateReplicaSplit` | `3.56 ns/op` | `0 B/op` | `0 allocs/op` |
| `BenchmarkGatewayRouteWeightUpdate` | `28.45 ns/op` | `8 B/op` | `2 allocs/op` |
| `BenchmarkPromQLTemplateRender` | `5.50 µs/op` | `4,163 B/op` | `48 allocs/op` |
| `BenchmarkReconcileProgressing` | `5.89 ms/op` | `3.76 MB/op` | `10,731 allocs/op` |

## Testing & Local Development

```bash
make manifests generate   # regenerate deepcopy, CRDs, RBAC, and webhook manifests
make lint                 # run golangci-lint
make test                 # run unit + real envtest integration tests with -race
go test ./internal/analysis -run=^$ -fuzz=^Fuzz -fuzztime=10s
go test ./internal/webhook/v1alpha1 -run=^$ -fuzz=^Fuzz -fuzztime=10s
bash test/e2e/run-kind-e2e.sh  # run live kind e2e (Gateway API weights, Prometheus PromQL gating, crash recovery)
```

### Live `kind` E2E Suite

`test/e2e/run-kind-e2e.sh` (CI job `kind e2e`) installs RolloutGuard from the Helm chart into a `kind` cluster together with the Gateway API `HTTPRoute` CRD and a live Prometheus (`test/e2e/prometheus.yaml`, 2s scrape interval) that scrapes the demo-app stable/canary pods and the RolloutGuard controller `/metrics`. A background traffic generator sends real HTTP requests to the canary Service.

1. **Promotion + Gateway API weights + crash recovery (`v1 -> v2`):** the `CanaryRollout` uses `trafficRouting.httpRouteRef` and a `prometheus` `MetricTemplate` that computes the canary 5xx ratio from `demo_http_requests_total`. The suite verifies `HTTPRoute` backendRef weights shift through intermediate splits (e.g. `80/20`, `50/50`), deletes the controller pod while the rollout is `Analyzing`, waits for the replacement pod to become Ready and hold the leader lease, checks the rollout resumed from its persisted step, and verifies promotion to `Succeeded` with weights reset to `100/0` and canary replicas scaled to 0.
2. **Live PromQL SLO rollback (`v2 -> v3-bad`):** the fault-injecting `v3-bad` canary returns HTTP 500s, Prometheus records the real 5xx spike, and the suite verifies the Prometheus SLO gate triggers automatic rollback to `Degraded`, restores `HTTPRoute` weights to `100/0`, scales the canary to 0, checks `kubectl-rolloutguard list`/`status`, and queries Prometheus for RolloutGuard's own controller metrics (`rolloutguard_rollbacks_total`, `rolloutguard_analysis_evaluations_total`).

On failure the script dumps controller logs, `CanaryRollout` status, `HTTPRoute` YAML, Prometheus targets/series, and traffic generator logs, and always removes the traffic generator on exit.

## License

Apache License 2.0 — see [LICENSE](LICENSE).
