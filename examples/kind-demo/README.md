# One-Command Local `kind` Demo

`examples/kind-demo/run.sh` spins up a local [`kind`](https://kind.sigs.k8s.io/) cluster named `rolloutguard-demo` and runs a narrated, live walkthrough of RolloutGuard. It uses the same building blocks as the live kind e2e suite (`test/e2e/run-kind-e2e.sh`): the vendored Gateway API `HTTPRoute` CRD in `test/crds`, the self-contained Prometheus manifest `test/e2e/prometheus.yaml`, the fault-injectable `examples/demo-app`, and the local Helm chart. It does not need a Gateway controller, an external Helm repo, or any paid service.

## Prerequisites

These must be on your `PATH`: `docker`, `kind`, `kubectl`, `helm`, and `go`. If `helm` is not on your `PATH`, the script falls back to the repo-local `./bin/helm`. The preflight check names any missing tool and prints an install link. If `docker` only works through passwordless `sudo`, the script detects that and runs `docker` and `kind` through `sudo -n`.

The first run pulls the kind node image, the Go build images, `prom/prometheus:v3.13.7`, and `curlimages/curl:8.11.1`. Prometheus and curl are pulled on the host and loaded into kind, so the demo also works when the kind nodes cannot reach Docker Hub themselves.

## Commands

```bash
# Default: set up the cluster, then run Act 1 and Act 2, then keep the Web UI live until Ctrl+C
./examples/kind-demo/run.sh

# Also run the Blue-Green preview + manual promotion + cutover walkthrough
./examples/kind-demo/run.sh --scenario all

# Only the Blue-Green walkthrough
./examples/kind-demo/run.sh --scenario blue-green

# Non-interactive / CI: exit as soon as the walkthrough finishes
./examples/kind-demo/run.sh --no-wait --scenario all

# Use a different local port for the Web UI
./examples/kind-demo/run.sh --ui-port 18090

# Delete the rolloutguard-demo kind cluster
./examples/kind-demo/run.sh --cleanup

./examples/kind-demo/run.sh --help
```

While the demo runs, open <http://localhost:8090> (or your `--ui-port`) to watch the embedded live Web UI. The JSON API is at <http://localhost:8090/api/rollouts>.

## What the script sets up

1. Creates the `rolloutguard-demo` kind cluster, or reuses it if it already exists.
2. Builds the `kubectl-rolloutguard` CLI, the controller image `rolloutguard:demo`, and three demo-app images: `rolloutguard-demo:v1` (stable), `:v2` (healthy), and `:v3` (faulty, `ERROR_RATE=1.0`). It loads all of them into kind.
3. Installs the Gateway API `HTTPRoute` CRD and RolloutGuard from `deploy/helm/rolloutguard` with `ui.enabled=true`.
4. Deploys Prometheus, which scrapes the demo-app pods every 2s, plus demo-app v1, the stable and canary Services, the Gateway API `HTTPRoute`s, and the `MetricTemplate`s.
5. Starts a background traffic generator that sends real HTTP requests to the canary Service.
6. Port-forwards the embedded live Web UI Service to `localhost:<ui-port>`. The port-forward is always stopped when the script exits.

Each run resets the demo workloads first, so you can re-run it on the same cluster.

If ClusterIP Services are unreachable, which happens on restricted container hosts whose kernel lacks the `xt_statistic` module that kube-proxy's iptables mode needs, the script switches kube-proxy to `nftables` mode and checks again.

## Act 1: Passing weighted canary (v1 -> v2)

A `CanaryRollout` moves traffic through steps of 20%, 50%, and 100%. Two weighted Prometheus `MetricTemplate`s score it, both computed from the demo-app's real `demo_http_requests_total` counters:

| Metric | Weight | Condition |
| --- | --- | --- |
| `demo-canary-error-rate` (canary 5xx ratio) | 6, critical | `maxValue: "0.05"` |
| `demo-canary-success-rate` (canary HTTP 200 ratio) | 4 | `minValue: "0.95"` |

The scoring thresholds are `passScore: 80` and `marginalScore: 60`. The script prints each change of phase, step, `HTTPRoute` weights, and weighted score. The healthy v2 canary scores **100 / Pass** and is promoted to `Succeeded`, and the stable Deployment ends on `rolloutguard-demo:v2`.

## Act 2: Fault-injected automatic rollback + `undo`

The script changes `spec.canaryImage` to the faulty `rolloutguard-demo:v3`. That version returns HTTP 500 for every request. Prometheus records the real 5xx spike, the critical error-rate metric fails, and the weighted score drops to **0 / Fail**. RolloutGuard automatically rolls traffic back to 100% stable (`HTTPRoute` weights `100/0`), the stable Deployment stays on `rolloutguard-demo:v2`, and the rollout ends `Degraded`.

The script then prints `kubectl rolloutguard history`, the `status` and `undo` commands, and runs `kubectl rolloutguard undo demo-app --dry-run`. The dry run shows that undo would restore revision 1 (`rolloutguard-demo:v2`) without changing the cluster.

## Blue-Green walkthrough (`--scenario blue-green` or `--scenario all`)

A separate `demo-bg` workload runs a Blue-Green `CanaryRollout`. RolloutGuard starts the green preview Deployment while live traffic stays on blue. The script waits for `WaitingApproval`, approves the cutover with `kubectl rolloutguard promote demo-bg`, and follows the `HTTPRoute` flip to green, the `scaleDownDelaySeconds` window (15s) that keeps blue warm, and finalization to `Succeeded` / `Completed`.

`--scenario blue-green` runs only this walkthrough. `--scenario all` runs Act 1, Act 2, and then Blue-Green.

## Timing

On a warm machine, with images already pulled and the cluster reused, the default walkthrough took about 2 minutes end to end, and `--scenario all` took about 2 minutes 10 seconds. The first run takes longer because it creates the cluster and pulls images.
