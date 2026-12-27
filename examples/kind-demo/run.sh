#!/usr/bin/env bash
# One-command local kind demo for RolloutGuard.
#
#   ./examples/kind-demo/run.sh                 # setup + Act 1 (passing weighted canary) + Act 2 (fault -> rollback)
#   ./examples/kind-demo/run.sh --scenario blue-green
#   ./examples/kind-demo/run.sh --no-wait       # non-interactive / CI
#   ./examples/kind-demo/run.sh --cleanup
#
# Reuses the live kind e2e building blocks: the Gateway API HTTPRoute CRD from test/crds,
# the self-contained Prometheus manifest test/e2e/prometheus.yaml, the fault-injectable
# demo-app in examples/demo-app, and the local Helm chart in deploy/helm/rolloutguard.
set -euo pipefail

CLUSTER_NAME="rolloutguard-demo"
KUBE_CONTEXT="kind-${CLUSTER_NAME}"
NAMESPACE="default"
OPERATOR_NS="rolloutguard-system"
MONITORING_NS="monitoring"
RELEASE="rolloutguard"
UI_SERVICE="rolloutguard-ui"
ROUTE="demo-app-route"
ROLLOUT="demo-app"
BG_ROLLOUT="demo-bg"
TRAFFIC_POD="demo-traffic-generator"
IMG_CONTROLLER="rolloutguard:demo"
IMG_V1="rolloutguard-demo:v1"
IMG_V2="rolloutguard-demo:v2"
IMG_V3="rolloutguard-demo:v3"
IMG_PROMETHEUS="prom/prometheus:v3.13.7"
IMG_CURL="curlimages/curl:8.11.1"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

UI_PORT=8090
SCENARIO="canary"
NO_WAIT=false
CLEANUP=false
PF_PID=""
PF_LOG=""
DOCKER=(docker)
KIND=(kind)
START_SECONDS=$SECONDS
SUCCEEDED=false

if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
  C_BOLD=$'\033[1m'; C_CYAN=$'\033[36m'; C_GREEN=$'\033[32m'; C_YELLOW=$'\033[33m'; C_RED=$'\033[31m'; C_RESET=$'\033[0m'
else
  C_BOLD=""; C_CYAN=""; C_GREEN=""; C_YELLOW=""; C_RED=""; C_RESET=""
fi

log()  { printf '%s==> [demo]%s %s\n' "$C_CYAN" "$C_RESET" "$*"; }
act()  { printf '\n%s%s===== %s =====%s\n' "$C_BOLD" "$C_YELLOW" "$*" "$C_RESET"; }
ok()   { printf '%s  ✔ %s%s\n' "$C_GREEN" "$*" "$C_RESET"; }
note() { printf '    %s\n' "$*"; }
warn() { printf '%s!!! [demo] %s%s\n' "$C_RED" "$*" "$C_RESET" >&2; }

usage() {
  cat <<EOF
RolloutGuard one-command local kind demo

Usage:
  ./examples/kind-demo/run.sh [options]

Options:
  --scenario <canary|blue-green|all>
        canary      (default) Act 1 passing weighted canary + Act 2 fault-injected rollback
        blue-green  run only the Blue-Green preview + manual promotion + cutover walkthrough
        all         run Act 1, Act 2, and the Blue-Green walkthrough
  --ui-port <port>  Local port for the embedded live Web UI (default: 8090)
  --no-wait         Exit after the walkthrough instead of keeping the Web UI live until Ctrl+C
  --cleanup         Delete the '${CLUSTER_NAME}' kind cluster and exit
  -h, --help        Show this help

Prerequisites (on PATH):
  docker    container runtime (kind runs Kubernetes nodes as containers)
  kind      https://kind.sigs.k8s.io/docs/user/quick-start/#installation
  kubectl   https://kubernetes.io/docs/tasks/tools/
  helm      https://helm.sh/docs/intro/install/   (or the repo-local ./bin/helm)
  go        https://go.dev/dl/                    (builds the kubectl-rolloutguard CLI)

Examples:
  ./examples/kind-demo/run.sh
  ./examples/kind-demo/run.sh --ui-port 18090 --scenario all
  ./examples/kind-demo/run.sh --no-wait --scenario all && ./examples/kind-demo/run.sh --cleanup

While the demo runs, open http://localhost:8090 (or your --ui-port) to watch the live Web UI.
EOF
}

die() { warn "$*"; exit 1; }

while [ $# -gt 0 ]; do
  case "$1" in
    --scenario)
      [ $# -ge 2 ] || die "--scenario requires a value (canary, blue-green, or all)"
      SCENARIO="$2"; shift 2 ;;
    --scenario=*) SCENARIO="${1#*=}"; shift ;;
    --ui-port)
      [ $# -ge 2 ] || die "--ui-port requires a port number"
      UI_PORT="$2"; shift 2 ;;
    --ui-port=*) UI_PORT="${1#*=}"; shift ;;
    --no-wait) NO_WAIT=true; shift ;;
    --cleanup) CLEANUP=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; die "unknown argument: $1" ;;
  esac
done

case "$SCENARIO" in
  canary|blue-green|all) ;;
  *) die "invalid --scenario '$SCENARIO' (expected canary, blue-green, or all)" ;;
esac
case "$UI_PORT" in
  ''|*[!0-9]*) die "invalid --ui-port '$UI_PORT' (expected a port number)" ;;
esac
if [ "$UI_PORT" -lt 1 ] || [ "$UI_PORT" -gt 65535 ]; then
  die "invalid --ui-port '$UI_PORT' (expected 1-65535)"
fi

# ---------------------------------------------------------------------------
# Preflight
# ---------------------------------------------------------------------------
preflight() {
  local missing=0 tool
  for tool in docker kind kubectl helm go; do
    if [ "$tool" = "helm" ] && ! command -v helm >/dev/null 2>&1 && [ -x "${REPO_ROOT}/bin/helm" ]; then
      PATH="${REPO_ROOT}/bin:${PATH}"
    fi
    if command -v "$tool" >/dev/null 2>&1; then
      ok "found ${tool}: $(command -v "$tool")"
    elif [ "$CLEANUP" = "true" ] && [ "$tool" != "kind" ] && [ "$tool" != "docker" ]; then
      continue
    else
      warn "missing required tool: ${tool}"
      missing=1
    fi
  done
  if [ "$missing" -ne 0 ]; then
    cat >&2 <<'EOF'

Install the missing tools and re-run:
  docker   https://docs.docker.com/get-docker/
  kind     https://kind.sigs.k8s.io/docs/user/quick-start/#installation
  kubectl  https://kubernetes.io/docs/tasks/tools/
  helm     https://helm.sh/docs/intro/install/
  go       https://go.dev/dl/
EOF
    exit 1
  fi

  # Docker may require elevated privileges (e.g. the current user is not in the docker group).
  # Route docker and kind through passwordless sudo when that is the case.
  if docker info >/dev/null 2>&1; then
    DOCKER=(docker)
  elif command -v sudo >/dev/null 2>&1 && sudo -n docker info >/dev/null 2>&1; then
    DOCKER=(sudo -n docker)
    KIND=(sudo -n -E env "PATH=${PATH}" kind)
    note "docker requires sudo on this machine; using 'sudo -n docker'"
  else
    die "cannot talk to the Docker daemon (is Docker running, and does your user have access?)"
  fi
}

kc() { kubectl --context "$KUBE_CONTEXT" "$@"; }

stop_port_forward() {
  if [ -n "$PF_PID" ]; then
    # The background job is the kc shell function, so also stop the kubectl child it spawned.
    pkill -P "$PF_PID" >/dev/null 2>&1 || true
    kill "$PF_PID" >/dev/null 2>&1 || true
    wait "$PF_PID" 2>/dev/null || true
    PF_PID=""
  fi
}

# shellcheck disable=SC2317  # invoked indirectly by the EXIT trap
cleanup_background() {
  local rc=$?
  stop_port_forward
  [ -n "$PF_LOG" ] && rm -f "$PF_LOG"
  if [ "$SUCCEEDED" != "true" ] && [ "$CLEANUP" != "true" ] && "${KIND[@]}" get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
    echo "--- Diagnostics ---" >&2
    kc get canaryrollouts -n "$NAMESPACE" -o wide >&2 || true
    kc get deploy,pods,svc -n "$NAMESPACE" -o wide >&2 || true
    kc logs -n "$OPERATOR_NS" -l app.kubernetes.io/name=rolloutguard --tail=80 >&2 || true
  fi
  return "$rc"
}
trap cleanup_background EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

preflight

if [ "$CLEANUP" = "true" ]; then
  if "${KIND[@]}" get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
    log "Deleting kind cluster '${CLUSTER_NAME}'"
    "${KIND[@]}" delete cluster --name "$CLUSTER_NAME"
  else
    log "kind cluster '${CLUSTER_NAME}' does not exist; nothing to delete"
  fi
  SUCCEEDED=true
  exit 0
fi

cd "$REPO_ROOT"

# ---------------------------------------------------------------------------
# Cluster + images
# ---------------------------------------------------------------------------
if "${KIND[@]}" get clusters 2>/dev/null | grep -qx "$CLUSTER_NAME"; then
  log "Reusing existing kind cluster '${CLUSTER_NAME}'"
else
  log "Creating kind cluster '${CLUSTER_NAME}'"
  "${KIND[@]}" create cluster --name "$CLUSTER_NAME" --wait 120s
fi
kc cluster-info >/dev/null

log "Building the kubectl-rolloutguard CLI"
go build -o bin/kubectl-rolloutguard ./cmd/kubectl-rolloutguard
RG=(./bin/kubectl-rolloutguard --context "$KUBE_CONTEXT")
if "${RG[@]}" --help >/dev/null 2>&1; then :; else
  # Older builds may not accept --context before a subcommand; fall back to KUBECONFIG context switching.
  kc config use-context "$KUBE_CONTEXT" >/dev/null 2>&1 || true
  RG=(./bin/kubectl-rolloutguard)
fi

log "Building controller image and demo-app images (v1 stable, v2 healthy, v3 faulty with ERROR_RATE=1.0)"
"${DOCKER[@]}" build -q -t "$IMG_CONTROLLER" . >/dev/null
"${DOCKER[@]}" build -q --build-arg APP_VERSION=v1 --build-arg ERROR_RATE=0.0 -t "$IMG_V1" examples/demo-app >/dev/null
"${DOCKER[@]}" build -q --build-arg APP_VERSION=v2 --build-arg ERROR_RATE=0.0 -t "$IMG_V2" examples/demo-app >/dev/null
"${DOCKER[@]}" build -q --build-arg APP_VERSION=v3 --build-arg ERROR_RATE=1.0 -t "$IMG_V3" examples/demo-app >/dev/null

log "Loading images into kind cluster '${CLUSTER_NAME}'"
"${KIND[@]}" load docker-image "$IMG_CONTROLLER" "$IMG_V1" "$IMG_V2" "$IMG_V3" --name "$CLUSTER_NAME"

# Pull the third-party images on the host and side-load them, so the demo also works when the
# kind nodes cannot reach Docker Hub themselves (e.g. restricted or broken in-cluster DNS).
for img in "$IMG_PROMETHEUS" "$IMG_CURL"; do
  if ! "${DOCKER[@]}" image inspect "$img" >/dev/null 2>&1; then
    log "Pulling ${img}"
    "${DOCKER[@]}" pull -q "$img" >/dev/null
  fi
  "${KIND[@]}" load docker-image "$img" --name "$CLUSTER_NAME" >/dev/null
done

log "Installing the Gateway API HTTPRoute CRD (standard channel, vendored in test/crds)"
kc apply --server-side -f test/crds/gateway.networking.k8s.io_httproutes.yaml >/dev/null
kc wait --for=condition=Established crd/httproutes.gateway.networking.k8s.io --timeout=60s >/dev/null

log "Installing RolloutGuard from the local Helm chart with the embedded live Web UI enabled"
helm --kube-context "$KUBE_CONTEXT" upgrade --install "$RELEASE" deploy/helm/rolloutguard \
  --namespace "$OPERATOR_NS" --create-namespace \
  --set image.repository=rolloutguard \
  --set image.tag=demo \
  --set image.pullPolicy=IfNotPresent \
  --set ui.enabled=true \
  --wait --timeout 180s >/dev/null
# Make sure a reused cluster runs the freshly built controller image.
kc rollout restart deployment/"$RELEASE" -n "$OPERATOR_NS" >/dev/null
kc rollout status deployment/"$RELEASE" -n "$OPERATOR_NS" --timeout=180s >/dev/null
ok "RolloutGuard controller is running with the Web UI enabled"

log "Deploying the self-contained Prometheus from test/e2e/prometheus.yaml (2s scrape interval)"
kc apply -f test/e2e/prometheus.yaml >/dev/null
kc rollout status deployment/prometheus -n "$MONITORING_NS" --timeout=240s >/dev/null

# ---------------------------------------------------------------------------
# Demo workloads (reset on every run so the demo is repeatable)
# ---------------------------------------------------------------------------
log "Resetting demo workloads"
kc delete canaryrollout --all -n "$NAMESPACE" --ignore-not-found --wait=true >/dev/null
kc delete metrictemplate demo-canary-http demo-canary-health demo-canary-availability demo-bg-preview-smoke -n "$NAMESPACE" --ignore-not-found >/dev/null
kc delete deployment demo-app-canary demo-bg demo-bg-canary -n "$NAMESPACE" --ignore-not-found --wait=true >/dev/null
kc delete pod "$TRAFFIC_POD" -n "$NAMESPACE" --ignore-not-found --wait=true >/dev/null 2>&1 || true

log "Deploying demo-app v1, stable/canary Services, Gateway API HTTPRoutes, and MetricTemplates"
kc apply -n "$NAMESPACE" -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: demo-app
  labels:
    app: demo-app
spec:
  replicas: 3
  selector:
    matchLabels:
      app: demo-app
  template:
    metadata:
      labels:
        app: demo-app
        rollout.kayd.dev/role: stable
    spec:
      containers:
        - name: app
          image: ${IMG_V1}
          imagePullPolicy: IfNotPresent
          ports:
            - name: http
              containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: demo-app
spec:
  selector:
    app: demo-app
    rollout.kayd.dev/role: stable
  ports:
    - port: 8080
      targetPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: demo-app-canary
spec:
  selector:
    app: demo-app
    rollout.kayd.dev/role: canary
  ports:
    - port: 8080
      targetPort: 8080
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: ${ROUTE}
spec:
  parentRefs:
    - name: demo-gateway
  rules:
    - backendRefs:
        - name: demo-app
          port: 8080
          weight: 100
        - name: demo-app-canary
          port: 8080
          weight: 0
---
# Weighted metric 1 (weight 4, critical): canary 5xx ratio from the demo-app's real
# /metrics counters, restricted to pods Prometheus discovered with role=canary.
apiVersion: rollout.kayd.dev/v1beta1
kind: MetricTemplate
metadata:
  name: demo-canary-error-rate
spec:
  provider: prometheus
  prometheus:
    address: http://prometheus.monitoring.svc.cluster.local:9090
    query: |
      (sum(increase(demo_http_requests_total{namespace="{{.Namespace}}",role="canary",code="500"}[1m])) or vector(0))
      /
      clamp_min((sum(increase(demo_http_requests_total{namespace="{{.Namespace}}",role="canary"}[1m])) or vector(0)), 1)
  successCondition:
    maxValue: "0.05"
  interval: 3s
---
# Weighted metric 2 (weight 3): canary success (HTTP 200) ratio from the same counters.
# When the canary has served no requests yet, the numerator and denominator both fall back
# to 1, so the ratio is 1 (pass) instead of an empty vector.
apiVersion: rollout.kayd.dev/v1beta1
kind: MetricTemplate
metadata:
  name: demo-canary-success-rate
spec:
  provider: prometheus
  prometheus:
    address: http://prometheus.monitoring.svc.cluster.local:9090
    query: |
      (sum(increase(demo_http_requests_total{namespace="{{.Namespace}}",role="canary",code="200"}[1m])) or vector(1))
      /
      clamp_min((sum(increase(demo_http_requests_total{namespace="{{.Namespace}}",role="canary"}[1m])) or vector(1)), 1)
  successCondition:
    minValue: "0.95"
  interval: 3s
---
---
# Blue-Green demo workload (used by --scenario blue-green|all).
apiVersion: apps/v1
kind: Deployment
metadata:
  name: demo-bg
  labels:
    app: demo-bg
spec:
  replicas: 2
  selector:
    matchLabels:
      app: demo-bg
  template:
    metadata:
      labels:
        app: demo-bg
        rollout.kayd.dev/role: stable
    spec:
      containers:
        - name: app
          image: ${IMG_V1}
          imagePullPolicy: IfNotPresent
          ports:
            - name: http
              containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: demo-bg
spec:
  selector:
    app: demo-bg
    rollout.kayd.dev/role: stable
  ports:
    - port: 8080
      targetPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: demo-bg-preview
spec:
  selector:
    app: demo-bg
    rollout.kayd.dev/role: canary
  ports:
    - port: 8080
      targetPort: 8080
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: demo-bg-route
spec:
  parentRefs:
    - name: demo-gateway
  rules:
    - backendRefs:
        - name: demo-bg
          port: 8080
          weight: 100
        - name: demo-bg-preview
          port: 8080
          weight: 0
EOF

# Reset stable images on reused clusters.
kc set image deployment/demo-app app="$IMG_V1" -n "$NAMESPACE" >/dev/null
kc set image deployment/demo-bg app="$IMG_V1" -n "$NAMESPACE" >/dev/null
kc rollout status deployment/demo-app -n "$NAMESPACE" --timeout=120s >/dev/null
kc rollout status deployment/demo-bg -n "$NAMESPACE" --timeout=120s >/dev/null

log "Starting background HTTP traffic against the canary Service (so Prometheus records real 200s/500s)"
kc run "$TRAFFIC_POD" -n "$NAMESPACE" --image=curlimages/curl:8.11.1 --restart=Never \
  --command -- /bin/sh -c '
    while true; do
      curl -s -o /dev/null --max-time 2 http://demo-app-canary.default.svc.cluster.local:8080/ || true
      sleep 0.1
    done' >/dev/null
kc wait --for=condition=Ready "pod/${TRAFFIC_POD}" -n "$NAMESPACE" --timeout=180s >/dev/null

# Some hosts (restricted container kernels without the xt_statistic module) cannot run
# kube-proxy in its default iptables mode, so ClusterIP Services time out. Detect that and
# switch kube-proxy to nftables mode, which does not need that module.
if kc exec -n "$NAMESPACE" "$TRAFFIC_POD" -- curl -s -o /dev/null --max-time 5 http://demo-app.default.svc.cluster.local:8080/ >/dev/null 2>&1; then
  ok "ClusterIP Service networking is working"
else
  log "ClusterIP Services are unreachable; switching kube-proxy to nftables mode"
  kc get configmap kube-proxy -n kube-system -o json \
    | sed 's/mode: iptables/mode: nftables/' \
    | kc replace -f - >/dev/null
  kc rollout restart daemonset/kube-proxy -n kube-system >/dev/null
  kc rollout status daemonset/kube-proxy -n kube-system --timeout=120s >/dev/null
  svc_ok=false
  for _ in $(seq 1 30); do
    if kc exec -n "$NAMESPACE" "$TRAFFIC_POD" -- curl -s -o /dev/null --max-time 5 http://demo-app.default.svc.cluster.local:8080/ >/dev/null 2>&1; then
      svc_ok=true; break
    fi
    sleep 2
  done
  [ "$svc_ok" = "true" ] || die "ClusterIP Services are still unreachable after switching kube-proxy to nftables mode"
  ok "ClusterIP Service networking is working (kube-proxy nftables mode)"
fi

# ---------------------------------------------------------------------------
# Live Web UI port-forward
# ---------------------------------------------------------------------------
start_port_forward() {
  PF_LOG="$(mktemp)"
  kc port-forward -n "$OPERATOR_NS" "svc/${UI_SERVICE}" "${UI_PORT}:8090" >"$PF_LOG" 2>&1 &
  PF_PID=$!
  local i=0
  while [ "$i" -lt 60 ]; do
    if curl -fsS -o /dev/null "http://localhost:${UI_PORT}/api/healthz" 2>/dev/null; then
      ok "Live Web UI: http://localhost:${UI_PORT}  (JSON API: http://localhost:${UI_PORT}/api/rollouts)"
      return 0
    fi
    if ! kill -0 "$PF_PID" >/dev/null 2>&1; then
      cat "$PF_LOG" >&2 || true
      die "port-forward to svc/${UI_SERVICE} exited (is local port ${UI_PORT} already in use? try --ui-port)"
    fi
    sleep 1
    i=$((i + 1))
  done
  die "timed out waiting for the Web UI on http://localhost:${UI_PORT}"
}
start_port_forward

# ---------------------------------------------------------------------------
# Observation helpers
# ---------------------------------------------------------------------------
phase() { kc get canaryrollout "$1" -n "$NAMESPACE" -o jsonpath='{.status.phase}' 2>/dev/null || true; }
bg_state() { kc get canaryrollout "$1" -n "$NAMESPACE" -o jsonpath='{.status.blueGreen.state}' 2>/dev/null || true; }

route_weights() {
  local route="$1" stable="$2" canary="$3"
  kc get httproute "$route" -n "$NAMESPACE" \
    -o jsonpath="{range .spec.rules[*].backendRefs[*]}{.name}={.weight} {end}" 2>/dev/null \
    | awk -v s="$stable" -v c="$canary" '{
        for (i = 1; i <= NF; i++) {
          split($i, kv, "=")
          if (kv[1] == s) sw = (kv[2] == "" ? 1 : kv[2])
          if (kv[1] == c) cw = (kv[2] == "" ? 1 : kv[2])
        }
      } END { printf "%s/%s", (sw == "" ? "?" : sw), (cw == "" ? "?" : cw) }'
}

score_summary() {
  kc get canaryrollout "$1" -n "$NAMESPACE" \
    -o jsonpath='{.status.lastAnalysisScore.score}/{.status.lastAnalysisScore.verdict}' 2>/dev/null || true
}

# watch_rollout <name> <route> <stableSvc> <canarySvc> <timeout> <terminal phases...>
# Prints one line whenever phase, step, route weights, score, or Blue-Green state changes.
watch_rollout() {
  local name="$1" route="$2" stable="$3" canary="$4" timeout="$5"; shift 5
  local deadline=$((SECONDS + timeout)) last="" line p t
  while [ "$SECONDS" -lt "$deadline" ]; do
    p="$(phase "$name")"
    line="$(printf 'phase=%-11s step=%-2s weight=%-3s route(stable/canary)=%-7s score=%-12s%s' \
      "${p:-?}" \
      "$(kc get canaryrollout "$name" -n "$NAMESPACE" -o jsonpath='{.status.currentStepIndex}' 2>/dev/null)" \
      "$(kc get canaryrollout "$name" -n "$NAMESPACE" -o jsonpath='{.status.currentWeight}' 2>/dev/null)" \
      "$(route_weights "$route" "$stable" "$canary")" \
      "$(score_summary "$name")" \
      "$(bg_state "$name" | sed 's/^/ bgState=/')")"
    if [ "$line" != "$last" ]; then
      printf '    [%4ss] %s\n' "$((SECONDS - START_SECONDS))" "$line"
      last="$line"
    fi
    for t in "$@"; do
      if [ "$p" = "$t" ]; then return 0; fi
    done
    sleep 1
  done
  warn "timed out after ${timeout}s waiting for ${name} to reach: $* (last phase: '${p:-}')"
  return 1
}

wait_bg_state() {
  local name="$1" want="$2" timeout="$3"
  local deadline=$((SECONDS + timeout)) s=""
  while [ "$SECONDS" -lt "$deadline" ]; do
    s="$(bg_state "$name")"
    if [ "$s" = "$want" ]; then return 0; fi
    case "$(phase "$name")" in
      Degraded) warn "${name} became Degraded while waiting for Blue-Green state ${want}"; return 1 ;;
    esac
    sleep 1
  done
  warn "timed out waiting for ${name} Blue-Green state ${want} (last: '${s}')"
  return 1
}

print_score_breakdown() {
  local name="$1"
  kc get canaryrollout "$name" -n "$NAMESPACE" \
    -o jsonpath='{range .status.lastAnalysisScore.metrics[*]}      - {.name}: result={.outcome} weight={.weight} critical={.critical}{"\n"}{end}' 2>/dev/null || true
}

expect_phase() {
  local name="$1" want="$2" got
  got="$(phase "$name")"
  [ "$got" = "$want" ] || die "${name} phase is '${got}', want '${want}'"
}

# ---------------------------------------------------------------------------
# Act 1: passing weighted canary
# ---------------------------------------------------------------------------
run_act1() {
  act "Act 1: Passing weighted canary (v1 -> v2)"
  note "Two weighted Prometheus metrics computed from the demo-app's real request counters:"
  note "canary 5xx ratio (weight 6, critical) and canary success ratio (weight 4). Pass >= 80, Marginal >= 60."
  kc apply -n "$NAMESPACE" -f - <<EOF
apiVersion: rollout.kayd.dev/v1beta1
kind: CanaryRollout
metadata:
  name: ${ROLLOUT}
spec:
  targetRef:
    name: demo-app
    containerName: app
  canaryImage: ${IMG_V2}
  trafficRouting:
    httpRouteRef:
      name: ${ROUTE}
    stableServiceName: demo-app
    canaryServiceName: demo-app-canary
  steps:
    - setWeight: 20
      pause: 12s
    - setWeight: 50
      pause: 12s
    - setWeight: 100
      pause: 6s
  analysis:
    templates:
      - name: demo-canary-error-rate
        weight: 6
        critical: true
      - name: demo-canary-success-rate
        weight: 4
    failureLimit: 3
    scoring:
      passScore: 80
      marginalScore: 60
EOF
  watch_rollout "$ROLLOUT" "$ROUTE" demo-app demo-app-canary 300 Succeeded Degraded
  expect_phase "$ROLLOUT" Succeeded
  local img
  img="$(kc get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
  [ "$img" = "$IMG_V2" ] || die "stable image after Act 1 is ${img}, want ${IMG_V2}"
  [ "$(route_weights "$ROUTE" demo-app demo-app-canary)" = "100/0" ] || die "HTTPRoute weights not reset to 100/0 after Act 1"
  ok "Act 1 PASSED: healthy v2 canary scored and was promoted; stable image=${img}, route=100/0"
  note "Final weighted score: $(score_summary "$ROLLOUT")"
  print_score_breakdown "$ROLLOUT"
  "${RG[@]}" status "$ROLLOUT" -n "$NAMESPACE" || true
}

# ---------------------------------------------------------------------------
# Act 2: fault-injected automatic rollback + undo
# ---------------------------------------------------------------------------
run_act2() {
  act "Act 2: Fault-injected canary (v2 -> v3, ERROR_RATE=1.0) -> automatic rollback"
  if ! kc get canaryrollout "$ROLLOUT" -n "$NAMESPACE" >/dev/null 2>&1; then
    die "Act 2 needs the Act 1 rollout; run without --scenario blue-green or use --scenario all"
  fi
  kc patch canaryrollout "$ROLLOUT" -n "$NAMESPACE" --type=merge -p "{\"spec\":{\"canaryImage\":\"${IMG_V3}\",\"analysis\":{\"failureLimit\":2}}}" >/dev/null
  watch_rollout "$ROLLOUT" "$ROUTE" demo-app demo-app-canary 300 Degraded Succeeded
  expect_phase "$ROLLOUT" Degraded
  local img weights
  img="$(kc get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
  weights="$(route_weights "$ROUTE" demo-app demo-app-canary)"
  [ "$img" = "$IMG_V2" ] || die "stable image after rollback is ${img}, want ${IMG_V2}"
  [ "$weights" = "100/0" ] || die "HTTPRoute weights after rollback are ${weights}, want 100/0"
  ok "Act 2 PASSED: SLO violation detected, traffic automatically rolled back to 100% stable (route=${weights}), stable image=${img}, phase=Degraded"
  note "Weighted score at failure: $(score_summary "$ROLLOUT")"
  print_score_breakdown "$ROLLOUT"
  note "Analysis message: $(kc get canaryrollout "$ROLLOUT" -n "$NAMESPACE" -o jsonpath='{.status.lastAnalysisMessage}')"

  act "Revision history and undo (dry run)"
  "${RG[@]}" history "$ROLLOUT" -n "$NAMESPACE" || true
  note "Inspect the rollout:        kubectl rolloutguard status ${ROLLOUT}"
  note "Preview an undo safely:     kubectl rolloutguard undo ${ROLLOUT} --dry-run"
  note "Restore the last good one:  kubectl rolloutguard undo ${ROLLOUT}"
  "${RG[@]}" undo "$ROLLOUT" -n "$NAMESPACE" --dry-run
  expect_phase "$ROLLOUT" Degraded
}

# ---------------------------------------------------------------------------
# Optional: Blue-Green preview + manual promotion + cutover
# ---------------------------------------------------------------------------
run_blue_green() {
  act "Blue-Green: preview revision, manual promotion, cutover"
  kc apply -n "$NAMESPACE" -f - <<EOF
apiVersion: rollout.kayd.dev/v1beta1
kind: CanaryRollout
metadata:
  name: ${BG_ROLLOUT}
spec:
  targetRef:
    name: demo-bg
    containerName: app
  canaryImage: ${IMG_V2}
  trafficRouting:
    httpRouteRef:
      name: demo-bg-route
    stableServiceName: demo-bg
    canaryServiceName: demo-bg-preview
  blueGreen:
    activeService: demo-bg
    previewService: demo-bg-preview
    autoPromotionEnabled: false
    scaleDownDelaySeconds: 15
EOF
  local deadline=$((SECONDS + 240)) state=""
  while [ "$SECONDS" -lt "$deadline" ]; do
    state="$(bg_state "$BG_ROLLOUT")"
    [ "$state" = "WaitingApproval" ] && break
    [ "$(phase "$BG_ROLLOUT")" = "Degraded" ] && die "Blue-Green rollout became Degraded before approval (state=${state})"
    sleep 1
  done
  [ "$state" = "WaitingApproval" ] || die "Blue-Green rollout never reached WaitingApproval (last state='${state}')"
  ok "Preview revision is ready and waiting for manual promotion; live traffic is still 100% blue (route=$(route_weights demo-bg-route demo-bg demo-bg-preview))"
  note "Preview deployment image: $(kc get deployment "${BG_ROLLOUT}-canary" -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
  "${RG[@]}" status "$BG_ROLLOUT" -n "$NAMESPACE" || true
  note "Approving the cutover: kubectl rolloutguard promote ${BG_ROLLOUT}"
  "${RG[@]}" promote "$BG_ROLLOUT" -n "$NAMESPACE"
  watch_rollout "$BG_ROLLOUT" demo-bg-route demo-bg demo-bg-preview 240 Succeeded Degraded
  expect_phase "$BG_ROLLOUT" Succeeded
  local img
  img="$(kc get deployment demo-bg -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
  [ "$img" = "$IMG_V2" ] || die "Blue-Green stable image is ${img}, want ${IMG_V2}"
  ok "Blue-Green PASSED: cut over to green, previous revision kept warm during scaleDownDelay, finished with stable image=${img}, state=$(bg_state "$BG_ROLLOUT")"
  wait_bg_state "$BG_ROLLOUT" Completed 5 || true
}

case "$SCENARIO" in
  canary) run_act1; run_act2 ;;
  blue-green) run_blue_green ;;
  all) run_act1; run_act2; run_blue_green ;;
esac

act "Walkthrough complete ($((SECONDS - START_SECONDS))s since start)"
"${RG[@]}" list -n "$NAMESPACE" || true
UI_JSON="$(curl -fsS "http://localhost:${UI_PORT}/api/rollouts")" || die "Web UI API http://localhost:${UI_PORT}/api/rollouts did not respond"
ok "Web UI API http://localhost:${UI_PORT}/api/rollouts responded with $(printf '%s' "$UI_JSON" | wc -c | tr -d ' ') bytes of live JSON"
SUCCEEDED=true

if [ "$NO_WAIT" = "true" ]; then
  log "--no-wait set: stopping the Web UI port-forward and exiting (the kind cluster is kept; remove it with --cleanup)"
  stop_port_forward
  exit 0
fi

printf '\n%sThe live Web UI stays available at http://localhost:%s until you press Ctrl+C.%s\n' "$C_BOLD" "$UI_PORT" "$C_RESET"
note "Try: kubectl --context ${KUBE_CONTEXT} rolloutguard watch ${ROLLOUT}   (or ./bin/kubectl-rolloutguard ...)"
note "Tear down later with: ./examples/kind-demo/run.sh --cleanup"
while kill -0 "$PF_PID" >/dev/null 2>&1; do
  sleep 2
done
warn "port-forward exited unexpectedly"
exit 1
