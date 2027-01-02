#!/usr/bin/env bash
# Live kind e2e for RolloutGuard.
#
# Exercises, against a real cluster:
#   * Gateway API HTTPRoute weighted traffic splitting (backendRef weights)
#   * SLO gating from real PromQL queries against a live Prometheus that scrapes
#     the demo-app stable/canary pods and the RolloutGuard controller /metrics
#   * background HTTP traffic so Prometheus records real 200s (v2) and 500s (v3-bad)
#   * controller crash recovery mid-rollout (leader pod deleted while Analyzing)
set -euo pipefail

CLUSTER_NAME="${KIND_CLUSTER_NAME:-kind}"
NAMESPACE="default"
OPERATOR_NS="rolloutguard-system"
MONITORING_NS="monitoring"
ROUTE="demo-app-route"
PROM_PROXY="/api/v1/namespaces/${MONITORING_NS}/services/prometheus:9090/proxy"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TRAFFIC_POD="e2e-traffic-generator"
SUCCEEDED=false

log() {
  echo "==> [e2e] $*"
}

fail() {
  echo "!!! [e2e] FAIL: $*" >&2
  return 1
}

# prom_query <promql> prints the first sample value of an instant query, or "" if empty.
prom_query() {
  local query="$1"
  kubectl get --raw "${PROM_PROXY}/api/v1/query?query=$(jq -rn --arg q "$query" '$q|@uri')" 2>/dev/null \
    | jq -r 'if .status == "success" then
               (if .data.resultType == "scalar" then .data.result[1]
                elif (.data.result | length) > 0 then .data.result[0].value[1]
                else "" end)
             else "" end' 2>/dev/null || true
}

dump_diagnostics() {
  echo "--- Diagnostics ---"
  kubectl get canaryrollouts -A -o wide || true
  kubectl get canaryrollout demo-app -n "$NAMESPACE" -o yaml || true
  kubectl get httproute "$ROUTE" -n "$NAMESPACE" -o yaml || true
  kubectl get deployments,pods,svc -A -o wide || true
  kubectl get leases -n "$OPERATOR_NS" -o wide || true
  echo "--- RolloutGuard controller logs (all pods, including terminating) ---"
  kubectl logs -n "$OPERATOR_NS" -l app.kubernetes.io/name=rolloutguard --tail=200 --prefix || true
  echo "--- Prometheus targets ---"
  kubectl get --raw "${PROM_PROXY}/api/v1/targets" 2>/dev/null \
    | jq -r '.data.activeTargets[]? | "\(.labels.job)\t\(.labels.pod // .labels.instance)\trole=\(.labels.role // "-")\t\(.health)\t\(.lastError)"' || true
  echo "--- Prometheus demo-app series ---"
  kubectl get --raw "${PROM_PROXY}/api/v1/query?query=demo_http_requests_total" 2>/dev/null | jq -c '.data.result[]?' || true
  echo "--- Prometheus RolloutGuard controller series ---"
  kubectl get --raw "${PROM_PROXY}/api/v1/query?query=%7B__name__%3D~%22rolloutguard_.%2B%22%7D" 2>/dev/null | jq -c '.data.result[]?' || true
  echo "--- Prometheus logs ---"
  kubectl logs -n "$MONITORING_NS" deploy/prometheus --tail=50 || true
  echo "--- Traffic generator logs (tail) ---"
  kubectl logs -n "$NAMESPACE" "$TRAFFIC_POD" --tail=10 || true
  kubectl get events -n "$NAMESPACE" --sort-by=.lastTimestamp | tail -40 || true
}

cleanup() {
  local rc=$?
  if [ "$SUCCEEDED" != "true" ]; then
    dump_diagnostics
  fi
  log "Cleaning up background traffic generator"
  kubectl delete pod "$TRAFFIC_POD" -n "$NAMESPACE" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  return "$rc"
}
trap cleanup EXIT

command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

log "Building operator, CLI, and fault-injectable demo-app images"
go build -o bin/kubectl-rolloutguard ./cmd/kubectl-rolloutguard
docker build -t rolloutguard:e2e .
docker build --build-arg APP_VERSION=v1 --build-arg ERROR_RATE=0.0 -t rolloutguard-demo:v1 examples/demo-app
docker build --build-arg APP_VERSION=v2 --build-arg ERROR_RATE=0.0 -t rolloutguard-demo:v2 examples/demo-app
docker build --build-arg APP_VERSION=v3-bad --build-arg ERROR_RATE=1.0 -t rolloutguard-demo:v3-bad examples/demo-app

log "Loading images into kind cluster '$CLUSTER_NAME'"
kind load docker-image rolloutguard:e2e --name "$CLUSTER_NAME"
kind load docker-image rolloutguard-demo:v1 --name "$CLUSTER_NAME"
kind load docker-image rolloutguard-demo:v2 --name "$CLUSTER_NAME"
kind load docker-image rolloutguard-demo:v3-bad --name "$CLUSTER_NAME"

log "Installing Gateway API HTTPRoute CRD (standard channel, matches sigs.k8s.io/gateway-api in go.mod)"
kubectl apply --server-side -f "$SCRIPT_DIR/../crds/gateway.networking.k8s.io_httproutes.yaml"
kubectl wait --for=condition=Established crd/httproutes.gateway.networking.k8s.io --timeout=60s
kubectl get crd httproutes.gateway.networking.k8s.io -o jsonpath='{.metadata.annotations.gateway\.networking\.k8s\.io/bundle-version}{"\n"}'

log "Installing RolloutGuard via Helm chart"
helm upgrade --install rolloutguard deploy/helm/rolloutguard \
  --namespace "$OPERATOR_NS" \
  --create-namespace \
  --set image.repository=rolloutguard \
  --set image.tag=e2e \
  --set image.pullPolicy=IfNotPresent \
  --wait --timeout 120s

log "Deploying live Prometheus (2s scrape interval) in namespace '$MONITORING_NS'"
kubectl apply -f "$SCRIPT_DIR/prometheus.yaml"
kubectl rollout status deployment/prometheus -n "$MONITORING_NS" --timeout=180s

log "Deploying demo-app v1, stable + canary Services, Gateway API HTTPRoute, and Prometheus MetricTemplate"
kubectl apply -n "$NAMESPACE" -f - <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: demo-app
  labels:
    app: demo-app
spec:
  replicas: 4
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
          image: rolloutguard-demo:v1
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
  name: demo-app-route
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
# Canary 5xx error ratio computed from the demo-app's real /metrics counters,
# restricted to pods Prometheus discovered with role=canary. `or vector(0)`
# yields 0 when the canary has served no requests yet instead of an empty vector.
apiVersion: rollout.kayd.dev/v1alpha1
kind: MetricTemplate
metadata:
  name: demo-prometheus-error-rate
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
  failureLimit: 2
EOF

kubectl rollout status deployment/demo-app -n "$NAMESPACE" --timeout=90s

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

phase() { kubectl get canaryrollout demo-app -n "$NAMESPACE" -o jsonpath='{.status.phase}' 2>/dev/null || true; }
step_index() { local v; v="$(kubectl get canaryrollout demo-app -n "$NAMESPACE" -o jsonpath='{.status.currentStepIndex}' 2>/dev/null || true)"; echo "${v:-0}"; }
current_weight() { kubectl get canaryrollout demo-app -n "$NAMESPACE" -o jsonpath='{.status.currentWeight}' 2>/dev/null || true; }

# route_weights prints "<stableWeight>/<canaryWeight>" from the HTTPRoute backendRefs.
route_weights() {
  kubectl get httproute "$ROUTE" -n "$NAMESPACE" -o json 2>/dev/null | jq -r '
    [.spec.rules[].backendRefs[]] as $refs
    | ([ $refs[] | select(.name == "demo-app") | (.weight | if . == null then 1 else . end) ] | first // "?") as $s
    | ([ $refs[] | select(.name == "demo-app-canary") | (.weight | if . == null then 1 else . end) ] | first // "?") as $c
    | "\($s)/\($c)"' 2>/dev/null || true
}

wait_for_phase() {
  local want="$1"
  local timeout_sec="$2"
  local elapsed=0
  local phase=""
  while [ "$elapsed" -lt "$timeout_sec" ]; do
    phase="$(phase)"
    if [ "$phase" = "$want" ]; then
      log "CanaryRollout demo-app reached phase '$want' (${elapsed}s)"
      return 0
    fi
    sleep 2
    elapsed=$((elapsed + 2))
  done
  echo "Timed out waiting for phase '$want' (last phase: '$phase')"
  return 1
}

# wait_for_active_phase waits until the rollout is Progressing or Analyzing.
wait_for_active_phase() {
  local timeout_sec="$1"
  local elapsed=0
  local p=""
  while [ "$elapsed" -lt "$timeout_sec" ]; do
    p="$(phase)"
    if [ "$p" = "Progressing" ] || [ "$p" = "Analyzing" ]; then
      log "CanaryRollout demo-app is active in phase '$p' (step=$(step_index), weight=$(current_weight))"
      return 0
    fi
    sleep 1
    elapsed=$((elapsed + 1))
  done
  echo "Timed out waiting for Progressing/Analyzing (last phase: '$p')"
  return 1
}

assert_route_weights() {
  local want="$1"
  local got
  got="$(route_weights)"
  if [ "$got" != "$want" ]; then
    fail "HTTPRoute $ROUTE weights = '$got', want '$want'"
  fi
  log "HTTPRoute $ROUTE weights verified: stable/canary = $got"
}

canary_replicas() {
  kubectl get deployment demo-app-canary -n "$NAMESPACE" -o jsonpath='{.spec.replicas}' 2>/dev/null || true
}

controller_pod() {
  kubectl get pods -n "$OPERATOR_NS" -l app.kubernetes.io/name=rolloutguard \
    --field-selector=status.phase=Running \
    -o json 2>/dev/null | jq -r '[.items[] | select(.metadata.deletionTimestamp == null) | .metadata.name] | first // empty'
}

# ---------------------------------------------------------------------------
# Background traffic against the canary Service
# ---------------------------------------------------------------------------
log "Starting background HTTP traffic generator against demo-app-canary"
kubectl delete pod "$TRAFFIC_POD" -n "$NAMESPACE" --ignore-not-found --wait=true >/dev/null 2>&1 || true
kubectl run "$TRAFFIC_POD" -n "$NAMESPACE" --image=curlimages/curl:8.11.1 --restart=Never \
  --command -- /bin/sh -c '
    ok=0; err=0; other=0; n=0
    while true; do
      code="$(curl -s -o /dev/null -w "%{http_code}" --max-time 2 http://demo-app-canary.default.svc.cluster.local:8080/ || true)"
      case "$code" in
        200) ok=$((ok + 1)) ;;
        5*) err=$((err + 1)) ;;
        *) other=$((other + 1)) ;;
      esac
      n=$((n + 1))
      if [ $((n % 50)) -eq 0 ]; then
        echo "traffic: requests=$n 200=$ok 5xx=$err other=$other"
      fi
      sleep 0.1
    done'
kubectl wait --for=condition=Ready "pod/$TRAFFIC_POD" -n "$NAMESPACE" --timeout=120s

# ---------------------------------------------------------------------------
# Prometheus target health
# ---------------------------------------------------------------------------
log "Waiting for Prometheus to scrape demo-app stable pods and the RolloutGuard controller"
deadline=$((SECONDS + 120))
while true; do
  targets="$(kubectl get --raw "${PROM_PROXY}/api/v1/targets" 2>/dev/null || true)"
  demo_up="$(echo "$targets" | jq '[.data.activeTargets[]? | select(.labels.job == "demo-app" and .health == "up")] | length' 2>/dev/null || echo 0)"
  ctrl_up="$(echo "$targets" | jq '[.data.activeTargets[]? | select(.labels.job == "rolloutguard" and .health == "up")] | length' 2>/dev/null || echo 0)"
  if [ "${demo_up:-0}" -ge 1 ] && [ "${ctrl_up:-0}" -ge 1 ]; then
    break
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    fail "Prometheus targets not healthy (demo-app up=$demo_up, rolloutguard up=$ctrl_up)"
  fi
  sleep 2
done
echo "$targets" | jq -r '.data.activeTargets[] | "\(.labels.job)\t\(.labels.pod)\trole=\(.labels.role // "-")\t\(.scrapeUrl)\t\(.health)"'
ctrl_series="$(prom_query 'count({__name__=~"rolloutguard_.+", job="rolloutguard"})')"
log "Prometheus sees ${ctrl_series:-0} RolloutGuard controller metric series before any rollout"
demo_series="$(prom_query 'count(demo_http_requests_total{job="demo-app"})')"
log "Prometheus sees ${demo_series:-0} demo_http_requests_total series"

# ===========================================================================
# Test 1: promotion + Gateway API weights + mid-rollout controller crash (v1 -> v2)
# ===========================================================================
log "Test 1: Live progressive canary promotion v1 -> v2 with Gateway API HTTPRoute splitting and controller crash recovery"
assert_route_weights "100/0"

kubectl apply -n "$NAMESPACE" -f - <<'EOF'
apiVersion: rollout.kayd.dev/v1alpha1
kind: CanaryRollout
metadata:
  name: demo-app
spec:
  targetRef:
    name: demo-app
    containerName: app
  canaryImage: rolloutguard-demo:v2
  trafficRouting:
    httpRouteRef:
      name: demo-app-route
    stableServiceName: demo-app
    canaryServiceName: demo-app-canary
  steps:
    - setWeight: 20
      pause: 30s
    - setWeight: 50
      pause: 30s
    - setWeight: 80
      pause: 20s
    - setWeight: 100
      pause: 10s
  analysis:
    templates:
      - name: demo-prometheus-error-rate
    failureLimit: 5
EOF

wait_for_active_phase 90

# Observe HTTPRoute weights while the rollout advances; crash the controller once
# an intermediate split has been observed and the rollout is Analyzing.
declare -A SEEN_WEIGHTS=()
CRASH_DONE=false
OLD_POD=""
PRE_STEP=""
PRE_WEIGHT=""
PRE_PHASE=""
deadline=$((SECONDS + 300))
while true; do
  p="$(phase)"
  w="$(route_weights)"
  if [ -n "$w" ] && [ -z "${SEEN_WEIGHTS[$w]:-}" ]; then
    SEEN_WEIGHTS[$w]=1
    log "Observed HTTPRoute weights stable/canary = $w (phase=$p step=$(step_index) statusWeight=$(current_weight))"
  fi

  if [ "$p" = "Succeeded" ] || [ "$p" = "Degraded" ]; then
    if [ "$CRASH_DONE" != "true" ]; then
      fail "rollout reached terminal phase '$p' before the controller crash could be injected"
    fi
    break
  fi

  if [ "$CRASH_DONE" != "true" ] && [ "$p" = "Analyzing" ] \
     && { [ -n "${SEEN_WEIGHTS[80/20]:-}" ] || [ -n "${SEEN_WEIGHTS[50/50]:-}" ]; }; then
    PRE_STEP="$(step_index)"
    PRE_WEIGHT="$(current_weight)"
    PRE_PHASE="$p"
    PRE_ROUTE="$w"
    OLD_POD="$(controller_pod)"
    OLD_UID="$(kubectl get pod "$OLD_POD" -n "$OPERATOR_NS" -o jsonpath='{.metadata.uid}')"
    log "Crash recovery: rollout is $PRE_PHASE at step=$PRE_STEP weight=$PRE_WEIGHT route=$PRE_ROUTE; deleting controller pod $OLD_POD"
    kubectl delete pod "$OLD_POD" -n "$OPERATOR_NS" --wait=false
    CRASH_DONE=true

    log "Waiting for the crashed controller pod to disappear and a replacement to become Ready"
    kubectl wait --for=delete "pod/$OLD_POD" -n "$OPERATOR_NS" --timeout=90s || true
    kubectl rollout status deployment/rolloutguard -n "$OPERATOR_NS" --timeout=180s
    NEW_POD=""
    ready_deadline=$((SECONDS + 120))
    while [ "$SECONDS" -lt "$ready_deadline" ]; do
      NEW_POD="$(controller_pod)"
      if [ -n "$NEW_POD" ] && [ "$NEW_POD" != "$OLD_POD" ]; then
        if kubectl wait --for=condition=Ready "pod/$NEW_POD" -n "$OPERATOR_NS" --timeout=60s >/dev/null 2>&1; then
          break
        fi
      fi
      sleep 2
    done
    [ -n "$NEW_POD" ] && [ "$NEW_POD" != "$OLD_POD" ] || fail "no replacement controller pod became Ready"
    NEW_UID="$(kubectl get pod "$NEW_POD" -n "$OPERATOR_NS" -o jsonpath='{.metadata.uid}')"
    [ "$NEW_UID" != "$OLD_UID" ] || fail "replacement pod has the same UID as the deleted pod"
    log "Replacement controller pod $NEW_POD is Ready"

    # Leader election is enabled by default in the Helm chart; the lease holder identity is the pod hostname.
    lease_deadline=$((SECONDS + 90))
    holder=""
    while [ "$SECONDS" -lt "$lease_deadline" ]; do
      holder="$(kubectl get lease rolloutguard.rollout.kayd.dev -n "$OPERATOR_NS" -o jsonpath='{.spec.holderIdentity}' 2>/dev/null || true)"
      case "$holder" in
        "$NEW_POD"|"$NEW_POD"_*) break ;;
      esac
      sleep 2
    done
    case "$holder" in
      "$NEW_POD"|"$NEW_POD"_*) log "Replacement controller holds leader lease (holderIdentity=$holder)" ;;
      *) fail "leader lease not acquired by replacement pod $NEW_POD (holderIdentity='$holder')" ;;
    esac

    POST_PHASE="$(phase)"
    POST_STEP="$(step_index)"
    POST_WEIGHT="$(current_weight)"
    log "After recovery: phase=$POST_PHASE step=$POST_STEP weight=$POST_WEIGHT route=$(route_weights) (before crash: phase=$PRE_PHASE step=$PRE_STEP weight=$PRE_WEIGHT)"
    case "$POST_PHASE" in
      Progressing|Analyzing|Promoting|Succeeded) ;;
      *) fail "rollout phase after controller crash is '$POST_PHASE'; expected it to resume" ;;
    esac
    if [ "$POST_PHASE" != "Succeeded" ]; then
      [ -n "$POST_STEP" ] && [ "$POST_STEP" -ge "$PRE_STEP" ] \
        || fail "rollout lost progress across controller crash: step $PRE_STEP -> '$POST_STEP'"
    fi
    stable_img_mid="$(kubectl get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
    if [ "$POST_PHASE" != "Succeeded" ] && [ "$POST_PHASE" != "Promoting" ]; then
      [ "$stable_img_mid" = "rolloutguard-demo:v1" ] || fail "stable image changed unexpectedly mid-rollout: $stable_img_mid"
    fi
    log "Crash recovery verified: rollout resumed from persisted status without losing progress"
  fi

  if [ "$SECONDS" -ge "$deadline" ]; then
    fail "Test 1 timed out (phase=$p route=$w crash_done=$CRASH_DONE)"
  fi
  sleep 1
done

[ "$CRASH_DONE" = "true" ] || fail "controller crash was never injected"
wait_for_phase "Succeeded" 120

log "HTTPRoute weight transitions observed during Test 1: ${!SEEN_WEIGHTS[*]}"
intermediate=false
for split in "80/20" "50/50" "20/80"; do
  if [ -n "${SEEN_WEIGHTS[$split]:-}" ]; then intermediate=true; fi
done
[ "$intermediate" = "true" ] || fail "no intermediate HTTPRoute split (80/20, 50/50, 20/80) was observed"
assert_route_weights "100/0"

promoted_img="$(kubectl get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
canary_repl="$(canary_replicas)"
log "Test 1 result: stable image=$promoted_img, canary replicas=$canary_repl"
[ "$promoted_img" = "rolloutguard-demo:v2" ] || fail "stable image = $promoted_img, want rolloutguard-demo:v2"
[ "$canary_repl" = "0" ] || fail "canary replicas = $canary_repl, want 0"

log "Analysis message after Test 1: $(kubectl get canaryrollout demo-app -n "$NAMESPACE" -o jsonpath='{.status.lastAnalysisMessage}')"

log "Verifying kubectl-rolloutguard CLI output after Test 1"
./bin/kubectl-rolloutguard list -n "$NAMESPACE"
./bin/kubectl-rolloutguard status demo-app -n "$NAMESPACE"

# ===========================================================================
# Test 2: live Prometheus PromQL SLO breach -> automatic rollback (v2 -> v3-bad)
# ===========================================================================
log "Test 2: Live Prometheus PromQL SLO-triggered automatic rollback (v2 -> v3-bad with ERROR_RATE=1.0)"
kubectl patch canaryrollout demo-app -n "$NAMESPACE" --type=merge -p '{
  "spec": {
    "canaryImage": "rolloutguard-demo:v3-bad",
    "analysis": {
      "templates": [{"name": "demo-prometheus-error-rate"}],
      "failureLimit": 5
    }
  }
}'

wait_for_active_phase 90

declare -A SEEN_WEIGHTS_2=()
breach_seen=false
deadline=$((SECONDS + 240))
while true; do
  p="$(phase)"
  w="$(route_weights)"
  if [ -n "$w" ] && [ -z "${SEEN_WEIGHTS_2[$w]:-}" ]; then
    SEEN_WEIGHTS_2[$w]=1
    log "Observed HTTPRoute weights stable/canary = $w (phase=$p step=$(step_index))"
  fi
  msg="$(kubectl get canaryrollout demo-app -n "$NAMESPACE" -o jsonpath='{.status.lastAnalysisMessage}' 2>/dev/null || true)"
  if [ "$breach_seen" != "true" ] && [[ "$msg" == *"exceeds maxValue"* ]]; then
    breach_seen=true
    log "Prometheus SLO breach observed in status.lastAnalysisMessage: $msg"
  fi
  if [ "$p" = "Degraded" ]; then break; fi
  if [ "$p" = "Succeeded" ]; then
    fail "v3-bad rollout was promoted to Succeeded instead of rolling back"
  fi
  if [ "$SECONDS" -ge "$deadline" ]; then
    fail "Test 2 timed out waiting for Degraded (phase=$p)"
  fi
  sleep 1
done
log "CanaryRollout demo-app reached phase 'Degraded'"

final_msg="$(kubectl get canaryrollout demo-app -n "$NAMESPACE" -o jsonpath='{.status.lastAnalysisMessage}')"
failed_checks="$(kubectl get canaryrollout demo-app -n "$NAMESPACE" -o jsonpath='{.status.failedChecks}')"
log "Rollback analysis message: $final_msg (failedChecks=$failed_checks)"
[[ "$final_msg" == *"demo-prometheus-error-rate (prometheus)"* ]] \
  || fail "rollback was not attributed to the Prometheus MetricTemplate: $final_msg"
# The MetricTemplate failureLimit is 2, lower than the rollout-level limit of 5.
[[ "$final_msg" == *"reached its failureLimit (2/2)"* ]] \
  || fail "rollback was not triggered by the MetricTemplate failureLimit: $final_msg"
[ "${failed_checks:-0}" -eq 0 ] || fail "failedChecks = $failed_checks, want 0 (metric-level failures are counted separately)"

log "HTTPRoute weight transitions observed during Test 2: ${!SEEN_WEIGHTS_2[*]}"
assert_route_weights "100/0"

rolled_back_img="$(kubectl get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
stable_replicas="$(kubectl get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.replicas}')"
canary_repl="$(canary_replicas)"
log "Test 2 result: stable image=$rolled_back_img, stable replicas=$stable_replicas, canary replicas=$canary_repl"
[ "$rolled_back_img" = "rolloutguard-demo:v2" ] || fail "stable image = $rolled_back_img, want rolloutguard-demo:v2"
[ "$stable_replicas" = "4" ] || fail "stable replicas = $stable_replicas, want 4"
[ "$canary_repl" = "0" ] || fail "canary replicas = $canary_repl, want 0"

log "Traffic generator summary:"
kubectl logs -n "$NAMESPACE" "$TRAFFIC_POD" --tail=3 || true

# Real 5xx recorded by Prometheus from the v3-bad canary pods.
err_5xx="$(prom_query 'sum(demo_http_requests_total{job="demo-app",code="500",version="v3-bad"})')"
# The v2 canary pods are deleted after promotion, so look back over the whole run.
ok_200="$(prom_query 'sum(max_over_time(demo_http_requests_total{job="demo-app",code="200",version="v2",role="canary"}[1h]))')"
err_5xx="$(prom_query 'sum(max_over_time(demo_http_requests_total{job="demo-app",code="500",version="v3-bad",role="canary"}[1h]))')"
log "Prometheus demo-app counters: v3-bad 500s=${err_5xx:-none}, v2 200s=${ok_200:-none}"
[ -n "$err_5xx" ] && awk -v v="$err_5xx" 'BEGIN { exit !(v > 0) }' || fail "Prometheus recorded no v3-bad HTTP 500s"
[ -n "$ok_200" ] && awk -v v="$ok_200" 'BEGIN { exit !(v > 0) }' || fail "Prometheus recorded no v2 HTTP 200s"

log "CLI status & events after automatic rollback:"
./bin/kubectl-rolloutguard list -n "$NAMESPACE"
./bin/kubectl-rolloutguard status demo-app -n "$NAMESPACE"
kubectl get events -n "$NAMESPACE" --field-selector involvedObject.name=demo-app --sort-by=.lastTimestamp

# Controller telemetry scraped by the live Prometheus.
log "Verifying RolloutGuard controller metrics scraped by Prometheus"
deadline=$((SECONDS + 60))
rollbacks=""
prom_evals=""
while [ "$SECONDS" -lt "$deadline" ]; do
  rollbacks="$(prom_query 'sum(rolloutguard_rollbacks_total{reason="slo_breach"})')"
  prom_evals="$(prom_query 'sum(rolloutguard_analysis_evaluations_total{provider="prometheus"})')"
  if [ -n "$rollbacks" ] && [ -n "$prom_evals" ]; then break; fi
  sleep 2
done
kubectl get --raw "${PROM_PROXY}/api/v1/query?query=%7B__name__%3D~%22rolloutguard_.%2B%22%7D" \
  | jq -r '.data.result[]? | "\(.metric.__name__)\(.metric | del(.__name__) | tostring) = \(.value[1])"' | sort
step_promos="$(prom_query 'sum(rolloutguard_step_promotions_total)')"
log "Controller metrics via Prometheus: rollbacks(slo_breach)=${rollbacks:-none} prometheus_evaluations=${prom_evals:-none} step_promotions=${step_promos:-none}"
[ -n "$rollbacks" ] && awk -v v="$rollbacks" 'BEGIN { exit !(v >= 1) }' || fail "rolloutguard_rollbacks_total{reason=slo_breach} not scraped or < 1"
[ -n "$prom_evals" ] && awk -v v="$prom_evals" 'BEGIN { exit !(v >= 1) }' || fail "rolloutguard_analysis_evaluations_total{provider=prometheus} not scraped or < 1"

SUCCEEDED=true
log "All kind e2e scenarios PASSED (Gateway API weights, live Prometheus PromQL gating, controller crash recovery, controller metrics)!"
