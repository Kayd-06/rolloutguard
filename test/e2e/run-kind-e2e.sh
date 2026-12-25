#!/usr/bin/env bash
set -euo pipefail

CLUSTER_NAME="${KIND_CLUSTER_NAME:-kind}"
NAMESPACE="default"
OPERATOR_NS="rolloutguard-system"

log() {
  echo "==> [e2e] $*"
}

dump_diagnostics() {
  echo "--- Diagnostics ---"
  kubectl get canaryrollouts -A -o wide || true
  kubectl describe canaryrollout demo-app -n "$NAMESPACE" || true
  kubectl get deployments,pods,svc -n "$NAMESPACE" -o wide || true
  kubectl logs -n "$OPERATOR_NS" -l app.kubernetes.io/name=rolloutguard --tail=100 || true
}
trap dump_diagnostics ERR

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

log "Installing RolloutGuard via Helm chart"
helm upgrade --install rolloutguard deploy/helm/rolloutguard   --namespace "$OPERATOR_NS"   --create-namespace   --set image.repository=rolloutguard   --set image.tag=e2e   --set image.pullPolicy=IfNotPresent   --wait --timeout 120s

log "Deploying demo-app v1, canary Service, and HTTP MetricTemplate"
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
    spec:
      containers:
        - name: app
          image: rolloutguard-demo:v1
          imagePullPolicy: IfNotPresent
          ports:
            - containerPort: 8080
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
apiVersion: rollout.kayd.dev/v1alpha1
kind: MetricTemplate
metadata:
  name: demo-http-health
spec:
  provider: http
  http:
    url: http://demo-app-canary.default.svc.cluster.local:8080/healthz
    method: GET
    expectedStatus: 200
    timeout: 2s
  interval: 3s
  failureLimit: 2
EOF

kubectl rollout status deployment/demo-app -n "$NAMESPACE" --timeout=90s

wait_for_phase() {
  local want="$1"
  local timeout_sec="$2"
  local elapsed=0
  while [ "$elapsed" -lt "$timeout_sec" ]; do
    phase="$(kubectl get canaryrollout demo-app -n "$NAMESPACE" -o jsonpath='{.status.phase}' 2>/dev/null || true)"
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

log "Scenario 1: Live progressive canary promotion (v1 -> v2)"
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
  steps:
    - setWeight: 25
      pause: 4s
    - setWeight: 50
      pause: 4s
    - setWeight: 100
      pause: 2s
  analysis:
    templates:
      - name: demo-http-health
    failureLimit: 10
EOF

wait_for_phase "Succeeded" 120

promoted_img="$(kubectl get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
canary_replicas="$(kubectl get deployment demo-app-canary -n "$NAMESPACE" -o jsonpath='{.spec.replicas}')"
log "Scenario 1 verified: stable image=$promoted_img, canary replicas=$canary_replicas"
test "$promoted_img" = "rolloutguard-demo:v2"
test "$canary_replicas" = "0"

log "Verifying kubectl-rolloutguard CLI output after Scenario 1"
./bin/kubectl-rolloutguard list -n "$NAMESPACE"
./bin/kubectl-rolloutguard status demo-app -n "$NAMESPACE"

log "Scenario 2: Live SLO-triggered automatic rollback (v2 -> v3-bad with ERROR_RATE=1.0)"
kubectl patch canaryrollout demo-app -n "$NAMESPACE" --type=merge -p '{
  "spec": {
    "canaryImage": "rolloutguard-demo:v3-bad",
    "analysis": {
      "templates": [{"name": "demo-http-health"}],
      "failureLimit": 2
    }
  }
}'

wait_for_phase "Degraded" 120

rolled_back_img="$(kubectl get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.template.spec.containers[0].image}')"
stable_replicas="$(kubectl get deployment demo-app -n "$NAMESPACE" -o jsonpath='{.spec.replicas}')"
canary_replicas="$(kubectl get deployment demo-app-canary -n "$NAMESPACE" -o jsonpath='{.spec.replicas}')"
log "Scenario 2 verified: stable image=$rolled_back_img, stable replicas=$stable_replicas, canary replicas=$canary_replicas"
test "$rolled_back_img" = "rolloutguard-demo:v2"
test "$stable_replicas" = "4"
test "$canary_replicas" = "0"

log "CLI status & events after automatic rollback:"
./bin/kubectl-rolloutguard status demo-app -n "$NAMESPACE"
kubectl get events -n "$NAMESPACE" --field-selector involvedObject.name=demo-app --sort-by=.lastTimestamp

log "All kind e2e scenarios PASSED!"
