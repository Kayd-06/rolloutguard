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

#### Dark-Launch Header Routing & Manual Approval Gates

For zero-risk QA verification before shifting public traffic, pair Gateway API `headerRouting` with a `0%` `manualGate` step:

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

# Live terminal dashboard (Ctrl+C to exit)
kubectl rolloutguard watch sample-api-rollout
kubectl rolloutguard watch sample-api-rollout --until-complete          # exit on Succeeded or Degraded
kubectl rolloutguard watch sample-api-rollout --plain                   # ASCII, no colors or cursor control
kubectl rolloutguard status sample-api-rollout --dashboard              # print one dashboard frame
kubectl rolloutguard status sample-api-rollout -w --dashboard           # same dashboard from status --watch
```

`watch` redraws a dashboard in place on a terminal: the rollout name and namespace, a phase badge (`[ ANALYZING ]`, `[ SUCCEEDED ]`, `[ DEGRADED ]`, ...; colored on a TTY or with `--color`), the stable and canary images, a canary traffic weight bar such as `Canary Weight   [████████░░░░░░░░░░░░] 40% (step 1/4)`, analysis counters (`Failed: 0/2 | Inconclusive: 0/3`) with the latest analysis message, and the most recent Kubernetes Events for that `CanaryRollout` (deduplicated, newest first, bounded by `--events`, default 8). When output is not a terminal, or with `--plain`, it prints plain ASCII frames and only reprints when something changed. Plain `status` and `status --watch` output is unchanged.

#### Install the CLI from a release or with Krew

Release archives are built by GoReleaser for `linux`, `darwin`, and `windows` on `amd64` and `arm64`:

```bash
VERSION=1.0.0   # release version without the leading "v"
curl -sSfL -o rolloutguard.tar.gz   "https://github.com/Kayd-06/rolloutguard/releases/download/v${VERSION}/rolloutguard_${VERSION}_linux_amd64.tar.gz"
curl -sSfL -o checksums.txt   "https://github.com/Kayd-06/rolloutguard/releases/download/v${VERSION}/checksums.txt"
sha256sum --ignore-missing -c checksums.txt
tar -xzf rolloutguard.tar.gz kubectl-rolloutguard
sudo install kubectl-rolloutguard /usr/local/bin/kubectl-rolloutguard
kubectl rolloutguard version
```

The Krew manifest template lives at [`deploy/krew/rolloutguard.yaml`](deploy/krew/rolloutguard.yaml). Fill in the release tag and the `sha256` values from that release's `checksums.txt`, then:

```bash
kubectl krew install --manifest rolloutguard.yaml
kubectl rolloutguard watch sample-api-rollout
```

## Supply Chain: SBOM and Signatures

- **Container images** (`ghcr.io/kayd-06/rolloutguard`) are built for `linux/amd64` and `linux/arm64` by `.github/workflows/images.yml`. The `Dockerfile` compiles the manager on the builder's native platform (`FROM --platform=$BUILDPLATFORM`) and cross-compiles with `GOOS=$TARGETOS GOARCH=$TARGETARCH`, and the distroless final stage has no `RUN` steps, so `arm64` images build without QEMU emulation. Buildx attaches an SBOM and max-mode provenance attestations, and the pushed image digest is signed with keyless Cosign (GitHub OIDC).
- **CLI releases** are built by GoReleaser (`.goreleaser.yaml`, `.github/workflows/release.yml`) on `v*` tags and publish archives, `checksums.txt`, an SPDX SBOM (`*.sbom.json`) per archive, and a keyless Cosign signature and certificate for `checksums.txt` (`checksums.txt.sig`, `checksums.txt.pem`).

```bash
# Verify the container image signature
cosign verify ghcr.io/kayd-06/rolloutguard:<tag> \
  --certificate-identity-regexp '^https://github.com/Kayd-06/rolloutguard/\.github/workflows/images\.yml@refs/(heads/main|tags/v.*)$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# Inspect the SBOM and provenance attestations attached to the image
docker buildx imagetools inspect ghcr.io/kayd-06/rolloutguard:<tag> --format '{{ json .SBOM }}'
docker buildx imagetools inspect ghcr.io/kayd-06/rolloutguard:<tag> --format '{{ json .Provenance }}'

# Verify the CLI release checksums signature
cosign verify-blob checksums.txt \
  --signature checksums.txt.sig \
  --certificate checksums.txt.pem \
  --certificate-identity-regexp '^https://github.com/Kayd-06/rolloutguard/\.github/workflows/release\.yml@refs/tags/v.*$' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Build the multi-arch image locally without pushing:

```bash
docker buildx build --platform linux/amd64,linux/arm64 --output type=oci,dest=rolloutguard-multiarch.tar .
goreleaser check && goreleaser release --snapshot --clean   # local snapshot release of kubectl-rolloutguard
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
