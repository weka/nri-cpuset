# Weka NRI CPUSet Component

A Kubernetes NRI (Node Resource Interface) plugin that provides intelligent CPU and NUMA memory placement for containers with support for live reassignment and sibling core allocation.

[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Release](https://img.shields.io/github/v/release/wekafs/weka-nri-cpuset)](https://github.com/wekafs/weka-nri-cpuset/releases)


## Note
Project is in early stage of its life and needs more testing and feedback before being used in production environments.

## Overview

The Weka NRI CPUSet Component enables fine-grained CPU and NUMA memory management for containerized workloads in Kubernetes. It supports three types of workloads:

- **Annotated pods**: Pin exact CPUs via annotations (`weka.io/cores-ids`)
- **Integer pods**: Automatic exclusive CPU allocation for static CPU-manager eligible pods
- **Shared pods**: Dynamic shared pool management for remaining workloads

## Key Features

- 🎯 **Precise CPU Pinning**: Pin containers to specific logical CPUs using annotations
- 🚫 **Forbidden CPU Support**: Exclude specific CPUs from allocation using `weka.io/forbid-core-ids`, preserved across shared pool updates and plugin restarts
- 🔄 **Live Reassignment**: Dynamically reallocate integer containers when conflicts arise
- 🧠 **NUMA-Aware**: Annotated pods get memory bound to the NUMA nodes of their assigned CPUs (including through reallocation); integer and shared pods keep unrestricted memory access
- 🔧 **Sibling Core Optimization**: Prefer hyperthreaded siblings for better cache locality
- ⚡ **Conflict Resolution**: Automatic resolution when annotated pods conflict with integer pods; shared containers are live-updated off newly reserved CPUs
- 🛡️ **Transactional Updates**: Reallocation and shared-pool changes are carried in NRI responses and applied by the runtime as part of container creation/stop; a failed adjustment aborts the container instead of leaving partial state
- 🩹 **Restart Recovery**: On plugin restart the state is rebuilt from running containers, and containers created while the plugin was down (unpinned) are repaired with proper exclusive assignments

**Deployment-mode caveat**: only the direct host installation (runtime-launched plugin) guarantees pinning from the very first container after a node reboot. With the DaemonSet, containers started before the plugin pod comes up run unpinned until the plugin connects and repairs them; a dead runtime-launched plugin, conversely, is not restarted until containerd restarts. See [Deployment Methods](#deployment-methods).

## Quick Start

### Prerequisites

- Kubernetes cluster with an NRI-enabled containerd (1.7+ with NRI enabled, or 2.0+ where it is on by default). CRI-O has NRI support but is untested with this plugin.
- Go 1.24+ (for building from source)
- `kubectl` configured for your cluster

### Deployment Methods

#### Method 1: DaemonSet via Helm (Recommended)

**Prerequisite — disable the kubelet static CPU manager first.** The plugin
and the static CPU manager both write container cpusets and will fight over
them. Every node must run with `cpu-manager-policy=none` (the kubelet
default) **before** the plugin is installed; if any node used the `static`
policy, also delete `/var/lib/kubelet/cpu_manager_state` on it and restart
the kubelet. On k3s use `hack/reconfigure-k3s.sh`, or set in
`/etc/rancher/k3s/config.yaml`:

```yaml
kubelet-arg:
  - "cpu-manager-policy=none"
```

Releases publish the image to `quay.io/weka.io/weka-nri-cpuset` and the Helm
chart to `oci://quay.io/weka.io/helm/weka-nri-cpuset`, with the chart pinned
to the exact image it was released with (chart version == appVersion == image
tag). Pick a version from the [releases page](https://github.com/wekafs/weka-nri-cpuset/releases):

```bash
helm upgrade --install weka-nri-cpuset oci://quay.io/weka.io/helm/weka-nri-cpuset \
  --version <release-version> \
  --namespace kube-system
```

Or with raw manifests (edit the image tag in the DaemonSet first):

```bash
kubectl apply -f https://raw.githubusercontent.com/wekafs/weka-nri-cpuset/main/deploy/manifests/rbac.yaml
kubectl apply -f https://raw.githubusercontent.com/wekafs/weka-nri-cpuset/main/deploy/manifests/daemonset.yaml
```

#### Method 2: Direct Host Installation

For production deployments requiring cold-boot guarantees, install directly on
cluster nodes. Trade-off: containerd launches plugins from `/opt/nri/plugins`
only at startup — if the plugin process dies later it is **not** relaunched
until containerd restarts, whereas the DaemonSet is restarted by kubelet
automatically. For a supervised host installation, run the binary under
systemd (`Restart=always`) with `--socket=/var/run/nri/nri.sock` instead of
the `plugin_path` mechanism.

##### For standard Kubernetes clusters:

```bash
# Download the latest release
wget https://github.com/wekafs/weka-nri-cpuset/releases/download/v0.1.0/weka-cpuset-linux-amd64

# Install on each node
sudo cp weka-cpuset-linux-amd64 /opt/nri/plugins/99-weka-cpuset
sudo chmod +x /opt/nri/plugins/99-weka-cpuset

# Restart containerd to register the plugin
sudo systemctl restart containerd
```

##### For K3s clusters:

Use our automated configuration script that handles K3s-specific setup:

```bash
# Configure all nodes in the cluster
./hack/reconfigure-k3s.sh --kubeconfig ~/.kube/config

# Or configure a single node (useful for testing)
./hack/reconfigure-k3s.sh --kubeconfig ~/.kube/config --single-node 0
```

The K3s script:
- Builds and deploys the plugin binary to `/opt/nri/plugins/`
- Configures K3s for NRI support
- Disables static CPU manager (incompatible with NRI)
- Restarts K3s with proper settings
- Verifies installation

## Configuration

### Container Runtime Configuration

#### Containerd Configuration

Containerd 2.0+ ships with NRI **enabled by default** (socket at
`/var/run/nri/nri.sock`) — no configuration needed. This includes k3s
v1.31+. For containerd 1.7.x, enable NRI in `/etc/containerd/config.toml`:

```toml
[plugins."io.containerd.nri.v1.nri"]
  disable     = false
  plugin_path = "/opt/nri/plugins"
  socket_path = "/var/run/nri/nri.sock"
  plugin_registration_timeout = "15s"
```

#### K3s Configuration

For K3s, add to `/etc/rancher/k3s/config.yaml`:

```yaml
kubelet-arg:
  - "cpu-manager-policy=none"  # Disable static CPU manager
```

**Important**: The static CPU manager must be disabled as it conflicts with NRI-based CPU management.

## Usage Examples

### Annotated Pods

Pin containers to specific CPUs using the `weka.io/cores-ids` annotation:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: high-performance-app
  annotations:
    weka.io/cores-ids: "0,2-3,8"  # Pin to CPUs 0, 2, 3, and 8
spec:
  containers:
  - name: app
    image: my-app:latest
    resources:
      requests:
        cpu: "2"
        memory: "4Gi"
      limits:
        cpu: "4"
        memory: "4Gi"
```

### Integer Pods (Automatic Exclusive Allocation)

Guaranteed-QoS pods with integer CPU counts get exclusive CPUs automatically.
This requires requests == limits for **both** CPU and memory, and the CPU
count must be a whole number:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: compute-workload
spec:
  containers:
  - name: compute
    image: compute-app:latest
    resources:
      requests:
        cpu: "4"      # Integer CPU request
        memory: "8Gi"
      limits:
        cpu: "4"      # Must equal requests for exclusivity
        memory: "8Gi"
```

### Shared Pods

Regular pods share the remaining CPU pool:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: web-server
spec:
  containers:
  - name: web
    image: nginx:latest
    resources:
      requests:
        cpu: "100m"   # Fractional CPU - uses shared pool
        memory: "256Mi"
```

### Forbidden CPUs

Exclude specific CPUs from allocation for a pod using the `weka.io/forbid-core-ids` annotation:

```yaml
# Integer pod that avoids specific CPUs
apiVersion: v1
kind: Pod
metadata:
  name: exclusive-workload
  annotations:
    weka.io/forbid-core-ids: "0-3,8"  # Exclude cores 0, 1, 2, 3, and 8
spec:
  containers:
  - name: compute
    image: compute-app:latest
    resources:
      requests:
        cpu: "4"      # Will get 4 exclusive CPUs, but not from forbidden set
        memory: "8Gi"
      limits:
        cpu: "4"
        memory: "8Gi"

---
# Shared pod with forbidden CPUs creates a custom shared pool
apiVersion: v1
kind: Pod
metadata:
  name: isolated-service
  annotations:
    weka.io/forbid-core-ids: "1,3,5"  # Exclude odd-numbered cores
spec:
  containers:
  - name: service
    image: web-service:latest
    resources:
      requests:
        cpu: "500m"   # Uses shared pool minus forbidden CPUs
        memory: "1Gi"
```

**Note**: Annotated pods (with `weka.io/cores-ids`) ignore forbidden CPU annotations and always get their exact requested CPUs.

### Real-World Example: Mixed Workload

```yaml
# High-priority database pinned to specific cores
apiVersion: v1
kind: Pod
metadata:
  name: database
  annotations:
    weka.io/cores-ids: "0-3"  # Dedicated to cores 0-3
spec:
  containers:
  - name: db
    image: postgres:14
    resources:
      limits: { cpu: "4", memory: "8Gi" }

---
# ML training job gets exclusive cores automatically  
apiVersion: v1
kind: Pod
metadata:
  name: ml-training
spec:
  containers:
  - name: trainer
    image: tensorflow:latest
    resources:
      requests: { cpu: "8", memory: "16Gi" }
      limits: { cpu: "8", memory: "16Gi" }  # Integer = exclusive

---
# Web services share remaining cores
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web-tier
spec:
  replicas: 3
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
      - name: web
        image: nginx:latest
        resources:
          requests: { cpu: "200m", memory: "512Mi" }  # Shared pool
```

## CPU Allocation Strategy

### Sibling Core Preference

The plugin optimizes CPU allocation by preferring sibling cores (hyperthreads):

- **2 cores**: Prefer two siblings from the same physical core
- **3 cores**: Prefer one complete physical core (2 siblings) + one additional core
- **Additional cores**: Complete partially allocated cores before fragmenting new ones

### Live Reassignment

When annotated pods conflict with existing integer pod allocations:

1. **Conflict Detection**: Identify integer containers using conflicting CPUs
2. **Feasibility Check**: Verify sufficient free CPUs exist for reassignment
3. **Sibling-Aware Reallocation**: Apply sibling preference during reassignment
4. **Atomic Updates**: Execute all container updates atomically or fail entirely

### NUMA Memory Placement

- **Annotated pods**: Memory restricted to NUMA nodes containing assigned CPUs
- **Integer pods**: Unrestricted memory access for maximum flexibility during reassignment
- **Shared pods**: Unrestricted memory access

## Monitoring and Troubleshooting

### Check Plugin Status

```bash
# Verify plugin is loaded
kubectl get pods -n kube-system -l app=weka-nri-cpuset

# Check plugin logs
kubectl logs -n kube-system -l app=weka-nri-cpuset -f

# Verify NRI registration (on cluster nodes)
ls -la /opt/nri/plugins/
sudo lsof /run/nri/nri.sock
```

### Debug Container CPU Assignments

```bash
# Simplest: read the pinning as seen from inside the container
kubectl exec <pod> -- grep -E 'Cpus_allowed_list|Mems_allowed_list' /proc/self/status

# Or on the node, via cgroup v2 (modern clusters)
cat /sys/fs/cgroup/kubepods.slice/*/*/cpuset.cpus.effective

# cgroup v1 (legacy)
cat /sys/fs/cgroup/cpuset/kubepods/*/cpuset.cpus

# Monitor CPU usage by core
htop  # or similar tool
```

### Diagnosing frozen container lifecycle

If pods get stuck in `ContainerCreating` or `Terminating` on a node, an NRI
plugin problem may have wedged containerd's event dispatch:

```bash
# Report stuck pods and collect plugin logs
./hack/diagnose-nri.sh

# Also capture a Go goroutine dump from the plugin on affected nodes
# (restarts the plugin, which un-wedges the node and re-synchronizes state)
./hack/diagnose-nri.sh --dump
```

### Common Issues

**Plugin not loading**:
- Verify NRI is enabled in container runtime configuration
- Check plugin binary permissions and location
- Restart container runtime after configuration changes

**CPU conflicts**:
- Check for annotation syntax errors (`weka.io/cores-ids`)
- Verify sufficient free CPUs for integer pod allocation
- Review plugin logs for conflict resolution details

**Performance issues**:
- Monitor CPU usage distribution across cores
- Check for NUMA memory allocation mismatches
- Verify sibling core allocation is working as expected

## Development and Building

### Build from Source

```bash
# Clone the repository
git clone https://github.com/wekafs/weka-nri-cpuset.git
cd weka-nri-cpuset

# The Taskfile is the dev/CI contract; `task verify` is what CI gates on
task verify        # gofmt check + go vet + unit tests with -race

# Build for local testing
task build

# Build the image with plain docker (no Dagger)
task image TAG=dev

# Build image + package the chart exactly as a release would (no push)
task dist

# Publish image + chart to quay (needs QUAY_USERNAME/QUAY_PASSWORD)
task push

# Run unit tests
task test

# Run the full e2e suite against a local multi-node k3s-in-docker cluster
# (requires docker + k3d; no NUMA/SMT coverage, everything else runs)
make test-e2e-k3d

# Run end-to-end tests against a live cluster
make test-e2e-live KUBECONFIG=/path/to/kubeconfig
```

### Testing

The project includes:

- **Unit tests**: Test individual components and allocation logic
- **End-to-end tests**: Test complete workflows against a real cluster — either
  a disposable k3d cluster (`make test-e2e-k3d`) or a live cluster
  (`make test-e2e-live`)
- **Stress/chaos tests**: Separate suite (`make test-stress`) exercising the
  plugin under sustained load; intended for large nodes

## Architecture

### Components

- **`cmd/weka-cpuset/`**: Main plugin entry point and NRI interface
- **`pkg/allocator/`**: CPU allocation logic with sibling awareness
- **`pkg/state/`**: Container state management and live reallocation
- **`pkg/numa/`**: NUMA topology discovery and CPU parsing

### Ordering and Conflicts

The plugin registers with `index = 99` to execute after topology-aware plugins. NRI's transactional semantics ensure that conflicting changes abort container creation safely.

## Compatibility

### Container Runtimes

| Runtime | Version | NRI Support | Status |
|---------|---------|-------------|--------|
| containerd | 1.7.x | Native (must be enabled in config) | ✅ Supported |
| containerd | 2.0+ | Native (enabled by default) | ✅ Fully supported |

Kubernetes version follows the containerd requirement; k3s v1.31+ ships
containerd 2.x with NRI enabled out of the box.

### Operating Systems

| OS | Architecture | Status |
|----|--------------|--------|
| Linux | x86_64 | ✅ Fully supported |


## License

This project is licensed under the Apache License 2.0 - see the [LICENSE](LICENSE) file for details.

## Support

- 📖 **Documentation**: [docs/](docs/) directory contains detailed technical documentation
- 🐛 **Issues**: Report bugs via [GitHub Issues](https://github.com/wekafs/weka-nri-cpuset/issues)
- 💬 **Discussions**: Join conversations in [GitHub Discussions](https://github.com/wekafs/weka-nri-cpuset/discussions)

## Related Projects

- [containerd/nri](https://github.com/containerd/nri) - Node Resource Interface specification
- [containers/nri-plugins](https://github.com/containers/nri-plugins) - Community NRI plugins
- [kubernetes/node-feature-discovery](https://github.com/kubernetes-sigs/node-feature-discovery) - Node feature detection

---

**Weka NRI CPUSet Component** - Intelligent CPU and NUMA management for Kubernetes workloads. 
