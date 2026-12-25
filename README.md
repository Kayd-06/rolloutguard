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

Enable HA leader election, admission webhooks (with `cert-manager`), and Prometheus Operator `ServiceMonitor`:

```bash
helm upgrade --install rolloutguard deploy/helm/rolloutguard   --namespace rolloutguard-system   --create-namespace   --set replicaCount=2   --set webhooks.enabled=true   --set webhooks.certManager.enabled=true   --set metrics.serviceMonitor.enabled=true   --wait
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
  successCondition:
    maxValue: "0.01"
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
bash test/e2e/run-kind-e2e.sh  # run live kind e2e promotion + SLO rollback test
```

## License

Apache License 2.0 — see [LICENSE](LICENSE).
