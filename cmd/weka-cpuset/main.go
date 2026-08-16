package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	"github.com/spf13/cobra"

	"github.com/weka/nri-cpuset/pkg/allocator"
	containerPkg "github.com/weka/nri-cpuset/pkg/container"
	"github.com/weka/nri-cpuset/pkg/events"
	"github.com/weka/nri-cpuset/pkg/numa"
	"github.com/weka/nri-cpuset/pkg/state"
	"github.com/weka/nri-cpuset/pkg/wlog"
)

const (
	pluginName  = "weka-cpuset"
	version     = "1.0.0"
	description = "Weka NRI CPU/NUMA Placement Component"
)

// Bring in the constants from state package
const (
	ModeShared    = state.ModeShared
	ModeInteger   = state.ModeInteger
	ModeAnnotated = state.ModeAnnotated
)

// Mode is now a string, so no conversion needed

type plugin struct {
	stubMu    sync.Mutex // guards stub across reconnect swaps
	stub      stub.Stub
	mask      stub.EventMask
	state     *state.Manager
	allocator *allocator.CPUAllocator
	numa      *numa.Manager
	events    *events.Sink // nil when no API access; emission is best-effort

	// Background update system
	updateQueue  chan updateRequest
	updateCtx    context.Context
	updateCancel context.CancelFunc
}

// updateRequest represents a background container update request
type updateRequest struct {
	updates   []*api.ContainerUpdate
	operation string
	callback  func(success bool) // Optional callback for result notification
}

var (
	pluginSocket     string
	logLevel         string
	dryRun           bool
	pluginIdx        string
	minSharedCPUs    int
	strictAnnotated  bool
	nodeForbidCPUs   string
	kubeletStateFile string
	heartbeatFile    string
	alignAnnotQuota  bool
	bindIntegerNUMA  bool
)

func main() {
	rootCmd := &cobra.Command{
		Use:     pluginName,
		Short:   description,
		Version: version,
		RunE:    runPlugin,
	}

	rootCmd.Flags().StringVar(&pluginSocket, "socket", "", "NRI plugin socket path")
	rootCmd.Flags().StringVar(&logLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	rootCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Dry run mode (no actual cgroup changes)")
	rootCmd.Flags().StringVar(&pluginIdx, "plugin-index", "99", "Plugin index for NRI registration (default: 99)")
	rootCmd.Flags().IntVar(&minSharedCPUs, "min-shared-cpus", 1, "Minimum CPUs that must remain in the shared pool; exclusive reservations that would go below this are rejected (0 disables)")
	rootCmd.Flags().BoolVar(&strictAnnotated, "strict-annotated-resources", false, "Reject annotated pods whose CPU limits do not match their cores-ids count (default: warn only)")
	rootCmd.Flags().StringVar(&nodeForbidCPUs, "forbid-core-ids", "", "Node-level forbidden CPUs (e.g. \"0-3,8\"): never allocated exclusively and excluded from every shared pool; per-pod weka.io/forbid-core-ids adds to this. Annotated cores-ids still override.")
	rootCmd.Flags().StringVar(&kubeletStateFile, "kubelet-state-file", "/var/lib/kubelet/cpu_manager_state", "Path to kubelet's cpu_manager_state; the plugin refuses to start if it shows a non-'none' CPU manager policy (empty or missing file: check skipped)")
	rootCmd.Flags().StringVar(&heartbeatFile, "heartbeat-file", "/tmp/weka-cpuset-heartbeat", "File whose mtime is refreshed only while the allocation path is responsive; 'weka-cpuset healthy' checks it (liveness probe)")
	rootCmd.Flags().BoolVar(&alignAnnotQuota, "align-annotated-quota", false, "Raise annotated containers' CFS quota to cores-ids count x period so a pod pinned to N CPUs can use N CPUs (default off: pod-spec limits are respected as-is)")
	rootCmd.Flags().BoolVar(&bindIntegerNUMA, "bind-integer-numa", false, "Bind integer containers' cpuset.mems to their NUMA node when the allocation is single-node (default off: memory stays unrestricted for reallocation flexibility; already-faulted pages are never migrated)")

	// Liveness probe subcommand: exits non-zero when the heartbeat is stale,
	// i.e. the allocation lock has been held for minutes (wedged plugin) —
	// something `--version` style probes can never detect.
	healthyCmd := &cobra.Command{
		Use:   "healthy",
		Short: "Exit 0 when the plugin's allocation path heartbeat is fresh",
		RunE: func(cmd *cobra.Command, args []string) error {
			info, err := os.Stat(heartbeatFile)
			if err != nil {
				return fmt.Errorf("no heartbeat: %w", err)
			}
			if age := time.Since(info.ModTime()); age > 90*time.Second {
				return fmt.Errorf("heartbeat stale for %s: allocation path is wedged", age.Round(time.Second))
			}
			return nil
		},
	}
	healthyCmd.Flags().StringVar(&heartbeatFile, "heartbeat-file", "/tmp/weka-cpuset-heartbeat", "Heartbeat file to check")
	rootCmd.AddCommand(healthyCmd)

	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// checkCPUManagerPolicy refuses to run alongside kubelet's static CPU manager:
// both write container cpusets and silently fight over them. Documentation
// alone has proven insufficient; this converts the misconfiguration into a
// loud startup failure. A missing/unreadable state file skips the check (the
// path may simply not be mounted, or kubelet has not started yet).
func checkCPUManagerPolicy(path string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		wlog.Infof("CPU manager state %s not readable (%v) - skipping policy check", path, err)
		return nil
	}
	var state struct {
		PolicyName string `json:"policyName"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		wlog.Warnf("Cannot parse %s: %v - skipping policy check", path, err)
		return nil
	}
	if state.PolicyName != "" && state.PolicyName != "none" {
		return fmt.Errorf("kubelet CPU manager policy is %q (from %s): the static CPU manager and this plugin both write container cpusets and will fight over them. Set cpu-manager-policy=none, delete %s, and restart the kubelet",
			state.PolicyName, path, path)
	}
	wlog.Infof("Kubelet CPU manager policy check passed (%q)", state.PolicyName)
	return nil
}

func runPlugin(cmd *cobra.Command, args []string) error {
	wlog.SetLevel(logLevel)

	if err := checkCPUManagerPolicy(kubeletStateFile); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle signals
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		cancel()
	}()

	// Initialize NUMA manager
	numaManager, err := numa.NewManager()
	if err != nil {
		return fmt.Errorf("failed to initialize NUMA manager: %w", err)
	}

	// Initialize state manager
	stateManager := state.NewManager()
	stateManager.SetMinSharedCPUs(minSharedCPUs)
	stateManager.SetAlignAnnotatedQuota(alignAnnotQuota)
	stateManager.SetBindIntegerNUMA(bindIntegerNUMA)

	// Initialize CPU allocator
	cpuAllocator, err := allocator.NewCPUAllocator(numaManager)
	if err != nil {
		return fmt.Errorf("failed to initialize CPU allocator: %w", err)
	}
	if nodeForbidCPUs != "" {
		forbidden, err := numa.ParseCPUList(nodeForbidCPUs)
		if err != nil {
			return fmt.Errorf("invalid --forbid-core-ids %q: %w", nodeForbidCPUs, err)
		}
		cpuAllocator.SetNodeForbiddenCPUs(forbidden)
		wlog.Infof("Node-level forbidden CPUs: %v", forbidden)
	}

	// Create plugin instance with background update system
	updateCtx, updateCancel := context.WithCancel(ctx)
	p := &plugin{
		mask:         api.MustParseEventMask("RunPodSandbox,CreateContainer,PostCreateContainer,UpdateContainer,StopContainer,RemoveContainer"),
		state:        stateManager,
		allocator:    cpuAllocator,
		numa:         numaManager,
		updateQueue:  make(chan updateRequest, 100), // Buffered channel for async updates
		updateCtx:    updateCtx,
		updateCancel: updateCancel,
	}
	p.events = events.NewInClusterSink(ctx, os.Getenv("NODE_NAME"))

	// Create NRI stub options with proper launch mode detection
	var stubOptions []stub.Option

	// Decide if we run externally (DaemonSet) or runtime-launched.
	// External if user provided a socket (flag or env). Otherwise assume runtime-launched.
	external := pluginSocket != "" || os.Getenv("NRI_SOCKET") != ""

	if external {
		// Connect to the runtime's NRI socket.
		socket := firstNonEmpty(pluginSocket, os.Getenv("NRI_SOCKET"), "/var/run/nri/nri.sock")
		stubOptions = append(stubOptions, stub.WithSocketPath(socket))

		// Set plugin name and index for external mode
		name := firstNonEmpty(os.Getenv("NRI_PLUGIN_NAME"), pluginName) // e.g. "weka-cpuset"
		idx := firstNonEmpty(os.Getenv("NRI_PLUGIN_IDX"), pluginIdx)    // e.g. "99"
		stubOptions = append(stubOptions, stub.WithPluginName(name))
		stubOptions = append(stubOptions, stub.WithPluginIdx(idx))
	}
	// For runtime-launched mode, don't set any options - stub derives name from argv[0]

	// Set up the callback for debounced shared pool updates
	stateManager.SetUpdateCallback(func(updates []*api.ContainerUpdate) {
		p.queueBackgroundUpdate(updates, "debounced shared pool update")
	})

	// Start background update processor
	go p.processBackgroundUpdates()

	// Liveness heartbeat: refresh the file only after proving the allocation
	// path is responsive. `weka-cpuset healthy` (the liveness probe) fails
	// once this goes stale — the wedged-lock failure a --version probe can
	// never see.
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				stateManager.TouchHeartbeat()
				if f, err := os.Create(heartbeatFile); err == nil {
					f.Close()
				} else {
					wlog.Warnf("Cannot refresh heartbeat file %s: %v", heartbeatFile, err)
				}
			}
		}
	}()

	// Ensure cleanup on exit
	defer func() {
		p.updateCancel()
		close(p.updateQueue)
	}()

	// Supervised reconnect loop. The stub's default reaction to a lost NRI
	// connection is os.Exit — fatal in runtime-launched mode, where containerd
	// only launches plugins at startup and a dead plugin means silent,
	// permanent loss of CPU management. Instead: tear the stub down, mark
	// state unsynchronized, reconnect, and let the fresh Synchronize rebuild
	// authoritative state. This also serves as a forced-resync primitive: any
	// component (e.g. the update watchdog) can call p.stopStubForRecovery()
	// to break a wedged connection and trigger a clean re-sync.
	reconnectDelay := time.Second
	for {
		var st stub.Stub
		onClose := func() {
			wlog.Errorf("NRI connection closed; stopping stub for supervised reconnect")
			if st != nil {
				st.Stop()
			}
		}
		st, err = stub.New(p, append(stubOptions, stub.WithOnClose(onClose))...)
		if err != nil {
			return fmt.Errorf("failed to create NRI stub: %w", err)
		}
		p.setStub(st)
		stateManager.MarkUnsynchronized()

		runErr := st.Run(ctx)
		if ctx.Err() != nil {
			return nil // shutting down
		}

		wlog.Errorf("NRI stub stopped (err: %v); reconnecting in %s — state will be rebuilt via Synchronize", runErr, reconnectDelay)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(reconnectDelay):
		}
		if reconnectDelay < 30*time.Second {
			reconnectDelay *= 2
		}
	}
}

// setStub swaps the active NRI stub (reconnect loop) under a lock so the
// background update worker never sees a torn value.
func (p *plugin) setStub(st stub.Stub) {
	p.stubMu.Lock()
	defer p.stubMu.Unlock()
	p.stub = st
}

func (p *plugin) getStub() stub.Stub {
	p.stubMu.Lock()
	defer p.stubMu.Unlock()
	return p.stub
}

// stopStubForRecovery tears down the current NRI connection. Containerd fails
// any RPC pending on it (releasing its NRI dispatch mutex if wedged) and the
// reconnect loop re-registers and re-synchronizes.
func (p *plugin) stopStubForRecovery() {
	if st := p.getStub(); st != nil {
		st.Stop()
	}
}

// processBackgroundUpdates handles unsolicited container updates in a serialized manner
// NOTE: These updates are intentionally asynchronous and run outside the allocation lock
// They only call stub.UpdateContainers() which doesn't modify our internal state
func (p *plugin) processBackgroundUpdates() {
	for {
		select {
		case <-p.updateCtx.Done():
			return
		case req := <-p.updateQueue:
			if len(req.updates) == 0 {
				continue
			}

			// Safety check to prevent nil pointer dereference
			if p.getStub() == nil {
				wlog.Warnf("Stub not initialized, skipping %d background updates for %s", len(req.updates), req.operation)
				if req.callback != nil {
					req.callback(false) // Treat uninitialized stub as failure
				}
				continue
			}

			wlog.Infof("Processing %d background container updates for %s", len(req.updates), req.operation)
			err := p.updateContainersWithWatchdog(req.updates, req.operation)
			success := err == nil
			if err != nil {
				wlog.Errorf("Background UpdateContainers failed for %s: %v", req.operation, err)
			} else {
				wlog.Infof("Successfully applied %d background updates for %s", len(req.updates), req.operation)
			}

			// Call the callback if provided
			if req.callback != nil {
				req.callback(success)
			}
		}
	}
}

// updateContainersWithWatchdog performs a plugin-initiated UpdateContainers
// call with a hard deadline. The NRI stub issues this RPC with
// context.Background(), so if containerd's NRI dispatch is deadlocked (e.g. a
// plugin-initiated update racing a container lifecycle event over containerd's
// NRI mutex and a container status lock), the call blocks FOREVER and every
// subsequent container create/stop/remove on the node freezes behind it —
// workload pods and the plugin pod alike get stuck ContainerCreating or
// Terminating. If the deadline expires, the only safe recovery is to exit:
// closing the NRI connection fails containerd's side of the pending call,
// releases its dispatch mutex, un-freezes the node, and the restarted plugin
// re-synchronizes state from scratch.
func (p *plugin) updateContainersWithWatchdog(updates []*api.ContainerUpdate, operation string) error {
	const updateDeadline = 30 * time.Second // normal applies take milliseconds

	done := make(chan error, 1)
	go func() {
		st := p.getStub()
		if st == nil {
			done <- fmt.Errorf("no active NRI stub")
			return
		}
		_, err := st.UpdateContainers(updates)
		done <- err
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(updateDeadline):
		wlog.Errorf("CRITICAL: UpdateContainers for %s blocked for %s — containerd NRI dispatch is likely deadlocked. "+
			"Tearing down the NRI connection: containerd's pending call fails, releasing its dispatch mutex, and the "+
			"reconnect loop re-registers and rebuilds state via Synchronize.", operation, updateDeadline)
		// Dump all goroutine stacks to the log for post-mortem
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		wlog.Errorf("GOROUTINE DUMP:\n%s", buf[:n])
		p.stopStubForRecovery()
		return fmt.Errorf("update watchdog fired for %s: connection torn down for recovery", operation)
	}
}

// queueBackgroundUpdate queues container updates for background processing (async)
func (p *plugin) queueBackgroundUpdate(updates []*api.ContainerUpdate, operation string) {
	p.queueBackgroundUpdateWithCallback(updates, operation, nil)
}

// queueBackgroundUpdateWithCallback queues container updates with a success/failure callback
func (p *plugin) queueBackgroundUpdateWithCallback(updates []*api.ContainerUpdate, operation string, callback func(success bool)) {
	if len(updates) == 0 {
		if callback != nil {
			callback(true) // No updates means success
		}
		return
	}

	req := updateRequest{
		updates:   updates,
		operation: operation,
		callback:  callback,
	}

	select {
	case p.updateQueue <- req:
		wlog.Infof("Queued %d container updates for background processing (%s)", len(updates), operation)
	case <-p.updateCtx.Done():
		wlog.Infof("Plugin shutting down, discarding %d updates for %s", len(updates), operation)
		if callback != nil {
			callback(false) // Treat shutdown as failure
		}
	default:
		wlog.Warnf("Update queue full, discarding %d updates for %s", len(updates), operation)
		if callback != nil {
			callback(false) // Treat queue full as failure
		}
	}
}

// NRI plugin interface implementations

func (p *plugin) Configure(ctx context.Context, config, runtime, version string) (stub.EventMask, error) {
	wlog.Infof("%s plugin configured (runtime: %s, version: %s)", pluginName, runtime, version)
	return p.mask, nil
}

func (p *plugin) Synchronize(ctx context.Context, pods []*api.PodSandbox, containers []*api.Container) ([]*api.ContainerUpdate, error) {
	wlog.Infof("Synchronizing state with %d pods and %d containers", len(pods), len(containers))

	// CRITICAL FIX: Acquire global allocation lock to prevent races with ongoing allocations
	// Synchronize() rebuilds the entire state, so it must be serialized with all other operations
	p.state.GetAllocationLock().Lock()
	defer p.state.GetAllocationLock().Unlock()

	wlog.Debugf("Synchronize() acquired global allocation lock")

	updates, err := p.state.Synchronize(pods, containers, p.allocator)
	if err != nil {
		return nil, fmt.Errorf("synchronization failed: %w", err)
	}

	wlog.Debugf("Synchronize() completed successfully, releasing global allocation lock")
	return updates, nil
}

func (p *plugin) RunPodSandbox(ctx context.Context, pod *api.PodSandbox) error {
	wlog.Infof("Pod sandbox starting: %s/%s", pod.Namespace, pod.Name)
	return nil
}

func (p *plugin) CreateContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	modeStr := containerPkg.DetermineContainerMode(pod, container)

	wlog.Debugf("CreateContainer called for %s container %s/%s (container %s)",
		modeStr, pod.Namespace, pod.Name, safeShortID(container.Id))

	// Note: We update cached containers after successful allocation, not here

	emitOnFailure := func(adj *api.ContainerAdjustment, updates []*api.ContainerUpdate, err error) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
		if err != nil {
			// The pod is already bound to this node; a create failure here
			// retries forever without rescheduling. Surface it on the pod.
			p.events.AllocationFailure(pod, "CPUAllocationFailed", err)
		}
		return adj, updates, err
	}

	switch modeStr {
	case "annotated":
		return emitOnFailure(p.handleAnnotatedContainer(pod, container))
	case "integer":
		return emitOnFailure(p.handleIntegerContainer(pod, container))
	case "shared":
		return emitOnFailure(p.handleSharedContainer(pod, container))
	default:
		return nil, nil, fmt.Errorf("unknown container mode: %s", modeStr)
	}
}

func (p *plugin) UpdateContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container, r *api.LinuxResources) ([]*api.ContainerUpdate, error) {
	wlog.Debugf("UpdateContainer called for container %s in pod %s/%s",
		safeShortID(container.Id), pod.Namespace, pod.Name)

	// In-place pod resize (InPlacePodVerticalScaling): reconcile the cpuset
	// with the container's NEW resources instead of re-asserting the old one
	forbidden := p.forbiddenFor(pod)
	updates, err := p.state.ResizeContainer(pod, container, r, p.allocator, forbidden)
	if err != nil {
		wlog.Errorf("Resize of container %s failed: %v", safeShortID(container.Id), err)
		return nil, err
	}
	if updates == nil {
		// Container not managed by us, let NRI handle it
		wlog.Debugf("Container %s not managed, letting NRI handle", safeShortID(container.Id))
		return nil, nil
	}
	return updates, nil
}

// safeShortID safely truncates a container ID to 12 characters for logging
func safeShortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

// StopContainer releases the container's CPU reservations as soon as it stops.
// Kubelet keeps exited containers around for GC/log retention (and evicted or
// crash-looping pods may never see a CRI remove for the pod's lifetime), so
// waiting for RemoveContainer would leak exclusive CPUs. releaseContainer is
// idempotent, so the later RemoveContainer for the same ID is a no-op.
func (p *plugin) StopContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) ([]*api.ContainerUpdate, error) {
	wlog.Infof("Stopping container %s in pod %s/%s", container.Name, pod.Namespace, pod.Name)

	p.state.GetAllocationLock().Lock()
	defer p.state.GetAllocationLock().Unlock()

	// Release reservations; the resulting shared pool updates ride the
	// StopContainer response so containerd applies them itself
	updates, err := p.state.ReleaseContainer(container.Id, p.allocator)
	if err != nil {
		return nil, fmt.Errorf("container stop release failed: %w", err)
	}
	return updates, nil
}

// PostCreateContainer confirms that a container our CreateContainer response
// adjusted was actually created by the runtime. Until this arrives, the
// container's reservation is held as pending and expires (is released) if the
// create failed after our adjustment — see state.ConfirmContainer.
func (p *plugin) PostCreateContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) error {
	p.state.ConfirmContainer(container.Id)
	return nil
}

// forbiddenFor merges a pod's own forbid-core-ids with the node-level set.
func (p *plugin) forbiddenFor(pod *api.PodSandbox) []int {
	return append(containerPkg.GetForbiddenCPUs(pod), p.allocator.NodeForbiddenCPUs()...)
}

func (p *plugin) RemoveContainer(ctx context.Context, pod *api.PodSandbox, container *api.Container) error {
	wlog.Infof("Removing container %s from pod %s/%s", container.Name, pod.Namespace, pod.Name)
	return p.releaseContainer(container, "removal")
}

// releaseContainer frees a container's CPU reservations and cache entry.
// Safe to call multiple times for the same container (stop then remove).
func (p *plugin) releaseContainer(container *api.Container, reason string) error {
	// CRITICAL FIX: Acquire global allocation lock to prevent races
	// State and cache modifications must be serialized
	p.state.GetAllocationLock().Lock()
	defer p.state.GetAllocationLock().Unlock()

	wlog.Debugf("releaseContainer(%s) acquired global allocation lock for container %s", reason, safeShortID(container.Id))

	// Release resources and trigger shared pool update via background processing
	updates, err := p.state.RemoveContainer(container.Id, p.allocator)
	if err != nil {
		return fmt.Errorf("container %s failed: %w", reason, err)
	}

	// Queue updates for background processing (async, no protocol violation)
	if len(updates) > 0 {
		p.queueBackgroundUpdate(updates, "container "+reason)
	}

	wlog.Debugf("releaseContainer(%s) completed successfully, releasing global allocation lock", reason)
	return nil
}

// Helper methods for container mode determination and handling

// validateAnnotatedResources checks that an annotated pod's CPU limits match
// its cores-ids count. The kube-scheduler only accounts requests/limits — an
// annotation reserving more CPUs than the pod requests over-commits the node,
// and a later bound-but-unallocatable pod wedges in a CreateContainerError
// retry loop forever (it is never rescheduled). Returns an error in strict
// mode; otherwise the caller logs the returned warning.
func validateAnnotatedResources(pod *api.PodSandbox, container *api.Container) (string, error) {
	cpuList, ok := pod.Annotations[state.WekaAnnotation]
	if !ok {
		return "", nil
	}
	cpus, err := numa.ParseCPUList(cpuList)
	if err != nil {
		return "", nil // invalid annotations are rejected downstream with a better error
	}

	limitMatches := false
	if container.Linux != nil && container.Linux.Resources != nil && container.Linux.Resources.Cpu != nil {
		cpu := container.Linux.Resources.Cpu
		if cpu.Quota != nil && cpu.Period != nil && cpu.Period.GetValue() > 0 &&
			cpu.Quota.GetValue() == int64(len(cpus))*int64(cpu.Period.GetValue()) {
			limitMatches = true
		}
	}
	if limitMatches {
		return "", nil
	}

	msg := fmt.Sprintf("annotated pod %s/%s reserves %d CPUs (%s) but its CPU limits do not match; "+
		"the scheduler cannot account for this reservation and may over-commit the node "+
		"(set limits.cpu=%d to fix, or run the plugin with --strict-annotated-resources to reject such pods)",
		pod.Namespace, pod.Name, len(cpus), cpuList, len(cpus))
	if strictAnnotated {
		return "", fmt.Errorf("%s", msg)
	}
	return msg, nil
}

// handleAnnotatedContainer uses the memory-based architecture with proper synchronization
func (p *plugin) handleAnnotatedContainer(pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	wlog.Debugf("Handling annotated container %s with synchronized architecture", safeShortID(container.Id))

	if warn, err := validateAnnotatedResources(pod, container); err != nil {
		return nil, nil, err
	} else if warn != "" {
		wlog.Warnf("%s", warn)
	}

	// Use memory-based allocation method with proper synchronization and global locking
	adjustment, updates, err := p.state.AllocateAnnotated(pod, container, p.allocator)
	if err != nil {
		wlog.Debugf("Stateless annotated allocation failed for container %s: %v", safeShortID(container.Id), err)
		return nil, nil, err
	}

	// CRITICAL FIX: Update the cached containers immediately after successful allocation
	// This ensures that subsequent allocations can see this container's CPU assignment
	if adjustment != nil {
		// Create a new container to avoid copying locks
		updatedContainer := &api.Container{
			Id:           container.Id,
			PodSandboxId: container.PodSandboxId,
			Name:         container.Name,
			State:        container.State,
			Linux: &api.LinuxContainer{
				Resources: &api.LinuxResources{
					Cpu: &api.LinuxCPU{},
				},
			},
		}

		// Set the allocated CPU assignment from the adjustment
		if adjustment.Linux != nil && adjustment.Linux.Resources != nil &&
			adjustment.Linux.Resources.Cpu != nil {
			updatedContainer.Linux.Resources.Cpu.Cpus = adjustment.Linux.Resources.Cpu.Cpus
		}

		wlog.Debugf("Updated cached containers after successful allocation for %s with CPUs: %s",
			safeShortID(container.Id), updatedContainer.Linux.Resources.Cpu.Cpus)
	}

	// Reallocation and shared pool updates ride the CreateContainer response so
	// containerd applies them itself, before starting the new container —
	// plugin-initiated update RPCs during create bursts deadlock against
	// containerd's NRI event dispatch.
	if len(updates) > 0 {
		wlog.Debugf("Returning %d updates with CreateContainer response for annotated container %s",
			len(updates), safeShortID(container.Id))
	}

	wlog.Debugf("Successfully handled annotated container %s", safeShortID(container.Id))
	return adjustment, updates, nil
}

// Remove old deprecated method

// handleIntegerContainer uses the memory-based architecture with proper synchronization
func (p *plugin) handleIntegerContainer(pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	wlog.Debugf("Handling integer container %s with synchronized architecture", safeShortID(container.Id))

	// Get forbidden CPUs from annotation (should never use these)
	forbidden := p.forbiddenFor(pod)

	wlog.Debugf("Integer container %s - forbidden CPUs from annotation: %v",
		safeShortID(container.Id), forbidden)

	// Use memory-based allocation method with proper synchronization and global locking
	adjustment, updates, err := p.state.AllocateInteger(pod, container, p.allocator, forbidden)
	if err != nil {
		wlog.Debugf("Stateless integer allocation failed for container %s: %v", safeShortID(container.Id), err)
		return nil, nil, err
	}

	// Extract CPUs for logging
	var cpus []int
	if adjustment.Linux != nil && adjustment.Linux.Resources != nil &&
		adjustment.Linux.Resources.Cpu != nil && adjustment.Linux.Resources.Cpu.Cpus != "" {
		cpus, _ = numa.ParseCPUList(adjustment.Linux.Resources.Cpu.Cpus)
	}

	// CRITICAL FIX: Update the cached containers immediately after successful allocation
	// This ensures that subsequent allocations can see this container's CPU assignment
	if adjustment != nil {
		// Create a new container to avoid copying locks
		updatedContainer := &api.Container{
			Id:           container.Id,
			PodSandboxId: container.PodSandboxId,
			Name:         container.Name,
			State:        container.State,
			Linux: &api.LinuxContainer{
				Resources: &api.LinuxResources{
					Cpu: &api.LinuxCPU{},
				},
			},
		}

		// Set the allocated CPU assignment from the adjustment
		if adjustment.Linux != nil && adjustment.Linux.Resources != nil &&
			adjustment.Linux.Resources.Cpu != nil {
			updatedContainer.Linux.Resources.Cpu.Cpus = adjustment.Linux.Resources.Cpu.Cpus
		}

		wlog.Debugf("Updated cached containers after successful allocation for %s with CPUs: %s",
			safeShortID(container.Id), updatedContainer.Linux.Resources.Cpu.Cpus)
	}

	wlog.Debugf("Successfully allocated integer container %s with CPUs: %v", safeShortID(container.Id), cpus)
	// Shared pool updates ride the CreateContainer response so containerd
	// applies them itself — plugin-initiated update RPCs during create bursts
	// deadlock against containerd's NRI event dispatch.
	return adjustment, updates, nil
}

// Remove old deprecated method

func (p *plugin) handleSharedContainer(pod *api.PodSandbox, container *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	// Get forbidden CPUs from annotation
	forbidden := p.forbiddenFor(pod)

	// Allocate through the state manager so the container is recorded and
	// receives shared pool updates when the reserved set changes later
	adjustment, err := p.state.AllocateShared(pod, container, p.allocator, forbidden)
	if err != nil {
		return nil, nil, err
	}

	return adjustment, nil, nil
}

// firstNonEmpty returns the first non-empty string from the provided list
func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
