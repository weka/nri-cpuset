#!/bin/bash
#
# diagnose-nri.sh — diagnose frozen container lifecycle caused by NRI plugin
# issues.
#
# Symptom: pods stuck in ContainerCreating or Terminating on a node. An NRI
# plugin bug can deadlock containerd's NRI event dispatch (a plugin-initiated
# UpdateContainers RPC racing a container lifecycle event over containerd's
# NRI mutex + a container status lock), which freezes EVERY container
# create/stop/remove on that node — workload pods and the plugin pod alike.
#
# This script:
#   1. Lists pods stuck in Terminating/ContainerCreating beyond a threshold
#   2. Collects recent plugin logs per node
#   3. With --dump: SIGQUITs the plugin on affected nodes to capture a full Go
#      goroutine dump in its logs. NOTE: this restarts the plugin, which also
#      tears down the NRI connection and un-wedges frozen containerd dispatch
#      — it is both the diagnosis and the recovery.
#
# Usage:
#   KUBECONFIG=... ./hack/diagnose-nri.sh            # report only
#   KUBECONFIG=... ./hack/diagnose-nri.sh --dump     # + goroutine dumps (restarts plugin on stuck nodes)
#   KUBECONFIG=... ./hack/diagnose-nri.sh --dump --all-nodes  # dump on every node

set -euo pipefail

STUCK_SECONDS=${STUCK_SECONDS:-60}
DO_DUMP=false
ALL_NODES=false
for arg in "$@"; do
    case "$arg" in
        --dump) DO_DUMP=true ;;
        --all-nodes) ALL_NODES=true ;;
        *) echo "unknown arg: $arg" >&2; exit 1 ;;
    esac
done

OUT_DIR=${OUT_DIR:-"/tmp/nri-diagnosis-$(date +%Y%m%d-%H%M%S)"}
mkdir -p "$OUT_DIR"
echo "Writing diagnosis to $OUT_DIR"

now_epoch=$(date +%s)

echo "== 1. Pods stuck in Terminating/ContainerCreating (> ${STUCK_SECONDS}s) =="
STUCK_NODES=()
{
    kubectl get pods -A -o json | python3 -c "
import json, sys, datetime

data = json.load(sys.stdin)
now = datetime.datetime.now(datetime.timezone.utc)
threshold = $STUCK_SECONDS
stuck_nodes = set()

def age(ts):
    t = datetime.datetime.strptime(ts, '%Y-%m-%dT%H:%M:%S%z')
    return (now - t).total_seconds()

for pod in data['items']:
    meta, spec, status = pod['metadata'], pod['spec'], pod.get('status', {})
    node = spec.get('nodeName', '')
    reason = None
    if meta.get('deletionTimestamp') and age(meta['deletionTimestamp']) > threshold:
        reason = 'Terminating for %ds' % age(meta['deletionTimestamp'])
    elif status.get('phase') == 'Pending' and meta.get('creationTimestamp') and age(meta['creationTimestamp']) > threshold:
        for cs in status.get('containerStatuses', []):
            w = cs.get('state', {}).get('waiting')
            if w and w.get('reason') == 'ContainerCreating':
                reason = 'ContainerCreating for %ds' % age(meta['creationTimestamp'])
    if reason:
        print('%s/%s on %s: %s' % (meta['namespace'], meta['name'], node, reason))
        if node:
            stuck_nodes.add(node)

with open('$OUT_DIR/stuck-nodes.txt', 'w') as f:
    f.write('\n'.join(sorted(stuck_nodes)))
"
} | tee "$OUT_DIR/stuck-pods.txt"

if [[ -s "$OUT_DIR/stuck-nodes.txt" ]]; then
    mapfile -t STUCK_NODES < "$OUT_DIR/stuck-nodes.txt"
    echo "Affected nodes: ${STUCK_NODES[*]}"
else
    echo "No stuck pods found."
fi

echo
echo "== 2. Plugin pods and logs =="
kubectl get pods -n kube-system -l app=weka-nri-cpuset -o wide | tee "$OUT_DIR/plugin-pods.txt"
for pod in $(kubectl get pods -n kube-system -l app=weka-nri-cpuset -o name | cut -d/ -f2); do
    node=$(kubectl get pod -n kube-system "$pod" -o jsonpath='{.spec.nodeName}')
    kubectl logs -n kube-system "$pod" --tail=500 > "$OUT_DIR/plugin-log-$node.txt" 2>&1 || true
done
echo "Plugin logs saved per node in $OUT_DIR"

if [[ "$DO_DUMP" == "true" ]]; then
    echo
    echo "== 3. Goroutine dumps (SIGQUIT; restarts the plugin, un-wedges frozen NRI dispatch) =="
    for pod in $(kubectl get pods -n kube-system -l app=weka-nri-cpuset -o name | cut -d/ -f2); do
        node=$(kubectl get pod -n kube-system "$pod" -o jsonpath='{.spec.nodeName}')
        if [[ "$ALL_NODES" != "true" ]]; then
            # only dump on nodes with stuck pods
            grep -qx "$node" "$OUT_DIR/stuck-nodes.txt" 2>/dev/null || continue
        fi
        echo "Dumping goroutines on $node (pod $pod)..."
        # hostPID: PID 1 here is the HOST's init (on k3s: the k3s process
        # itself) — always target the plugin process by name, never PID 1
        kubectl exec -n kube-system "$pod" -- sh -c 'kill -QUIT $(pgrep -o weka-cpuset)' || true
        sleep 3
        kubectl logs -n kube-system "$pod" --previous --tail=4000 > "$OUT_DIR/goroutine-dump-$node.txt" 2>&1 \
            || kubectl logs -n kube-system "$pod" --tail=4000 > "$OUT_DIR/goroutine-dump-$node.txt" 2>&1 || true
        echo "  -> $OUT_DIR/goroutine-dump-$node.txt"
    done
fi

echo
echo "Diagnosis complete: $OUT_DIR"
echo "If nodes were frozen and --dump was used, the plugin restart should have recovered them;"
echo "re-run this script to confirm stuck pods are draining."
