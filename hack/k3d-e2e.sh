#!/bin/bash
#
# k3d-based e2e test runner: runs the e2e suite against a multi-node
# k3s-in-docker cluster. Works locally (Docker Desktop) and in CI.
#
# Why k3d (vs kind):
#  - Production clusters run k3s; k3d IS k3s in docker (best parity).
#  - k3s >= v1.31 ships containerd 2.x with NRI enabled by default at
#    /var/run/nri/nri.sock — exactly what deploy/manifests/daemonset.yaml
#    expects. Zero containerd reconfiguration needed.
#
# Limitations vs real hardware:
#  - All "nodes" share the host kernel: single NUMA node, and every node
#    sees the same host CPU set (no real isolation between nodes).
#  - No SMT siblings on Apple Silicon / most VMs — sibling-aware
#    allocation exercises its single-thread fallback path.
#  - NUMA memory-binding behavior degenerates to the single-node case.

set -euo pipefail

K3D_CLUSTER_NAME=${K3D_CLUSTER_NAME:-weka-e2e}
K3D_AGENTS=${K3D_AGENTS:-2}
K3S_IMAGE=${K3S_IMAGE:-}                  # empty = k3d default (latest k3s)
PLUGIN_IMAGE=${PLUGIN_IMAGE:-weka/nri-cpuset:latest}
TEST_TIMEOUT=${TEST_TIMEOUT:-30m}
TEST_PARALLEL=${TEST_PARALLEL:-}          # empty = serial; max = agents+1 nodes
GINKGO_FOCUS=${GINKGO_FOCUS:-}
SKIP_CLEANUP=${SKIP_CLEANUP:-false}
SKIP_BUILD=${SKIP_BUILD:-false}

GREEN='\033[0;32m'; RED='\033[0;31m'; NC='\033[0m'
log_info() { echo -e "${GREEN}[INFO]${NC} $1"; }
log_error() { echo -e "${RED}[ERROR]${NC} $1"; }

cleanup() {
    if [[ "$SKIP_CLEANUP" != "true" ]]; then
        log_info "Deleting k3d cluster $K3D_CLUSTER_NAME"
        k3d cluster delete "$K3D_CLUSTER_NAME" || true
    else
        log_info "Skipping cleanup (SKIP_CLEANUP=true); cluster $K3D_CLUSTER_NAME preserved"
    fi
}
trap cleanup EXIT

cd "$(dirname "$0")/.."

command -v k3d >/dev/null || { log_error "k3d is not installed (https://k3d.io)"; exit 1; }

# Build plugin image for the host's native architecture (k3d nodes run
# natively; the amd64-only `make image` target is for production pushes).
if [[ "$SKIP_BUILD" != "true" ]]; then
    log_info "Building plugin image: $PLUGIN_IMAGE"
    docker build -t "$PLUGIN_IMAGE" .
fi

log_info "Creating k3d cluster: $K3D_CLUSTER_NAME (1 server + $K3D_AGENTS agents)"
k3d cluster delete "$K3D_CLUSTER_NAME" 2>/dev/null || true
K3D_IMAGE_ARGS=()
[[ -n "$K3S_IMAGE" ]] && K3D_IMAGE_ARGS+=(--image "$K3S_IMAGE")
k3d cluster create "$K3D_CLUSTER_NAME" \
    --agents "$K3D_AGENTS" \
    "${K3D_IMAGE_ARGS[@]}" \
    --k3s-arg "--disable=traefik@server:0" \
    --wait --timeout 240s

export KUBECONFIG="$(mktemp)"
k3d kubeconfig get "$K3D_CLUSTER_NAME" > "$KUBECONFIG"

log_info "Verifying NRI is enabled on nodes"
docker exec "k3d-$K3D_CLUSTER_NAME-server-0" test -S /var/run/nri/nri.sock || {
    log_error "NRI socket not found — k3s image too old? Need k3s >= v1.31 (containerd 2.x)."
    exit 1
}

log_info "Importing plugin image into cluster"
k3d image import "$PLUGIN_IMAGE" -c "$K3D_CLUSTER_NAME"

log_info "Deploying plugin DaemonSet"
kubectl apply -f deploy/manifests/rbac.yaml
sed "s|image: PLACEHOLDER_IMAGE_TAG|image: $PLUGIN_IMAGE|" deploy/manifests/daemonset.yaml | kubectl apply -f -
kubectl rollout status daemonset/weka-nri-cpuset -n kube-system --timeout=180s

log_info "Plugin pods:"
kubectl get pods -n kube-system -l app=weka-nri-cpuset -o wide

log_info "Running e2e tests"
# Note: the suite labels EVERY spec "e2e" at RunSpecs level, so excluding
# stress/chaos requires the negation (same as hack/e2e-live.sh)
GINKGO_ARGS=(-r --timeout="$TEST_TIMEOUT" --label-filter="e2e && !stress")
[[ -n "$TEST_PARALLEL" ]] && GINKGO_ARGS+=(-p --procs="$TEST_PARALLEL")
[[ -n "$GINKGO_FOCUS" ]] && GINKGO_ARGS+=(--focus="$GINKGO_FOCUS")

set +e
if command -v ginkgo >/dev/null; then
    ginkgo "${GINKGO_ARGS[@]}" ./test/e2e/
else
    go run github.com/onsi/ginkgo/v2/ginkgo "${GINKGO_ARGS[@]}" ./test/e2e/
fi
test_exit_code=$?
set -e

if [[ $test_exit_code -ne 0 ]]; then
    log_error "e2e tests failed (exit code: $test_exit_code)"
    echo "=== Plugin Pod Status ==="
    kubectl get pods -n kube-system -l app=weka-nri-cpuset -o wide
    echo "=== Plugin Logs ==="
    kubectl logs -n kube-system -l app=weka-nri-cpuset --tail=100
    echo "=== Test Pods ==="
    kubectl get pods -A -o wide | grep wekaplugin || true
else
    log_info "All e2e tests passed!"
fi

exit $test_exit_code
