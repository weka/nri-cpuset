package state

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/weka/nri-cpuset/pkg/allocator"
	containerutil "github.com/weka/nri-cpuset/pkg/container"
	"github.com/weka/nri-cpuset/pkg/numa"
	"github.com/weka/nri-cpuset/pkg/wlog"
)

// safeShortID safely truncates a container ID to 12 characters for logging
func safeShortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

const (
	WekaAnnotation = "weka.io/cores-ids"
)

// Container mode constants
const (
	ModeShared    = "shared"
	ModeInteger   = "integer"
	ModeAnnotated = "annotated"
)

type ContainerInfo struct {
	ID        string
	Mode      string
	CPUs      []int
	PodID     string
	PodUID    string
	Forbidden []int // per-pod weka.io/forbid-core-ids, honored on every shared pool update
	CreatedAt time.Time
}

// subtractCPUs returns pool minus forbidden, preserving order.
func subtractCPUs(pool, forbidden []int) []int {
	if len(forbidden) == 0 {
		return pool
	}
	forbiddenSet := make(map[int]bool, len(forbidden))
	for _, cpu := range forbidden {
		forbiddenSet[cpu] = true
	}
	result := make([]int, 0, len(pool))
	for _, cpu := range pool {
		if !forbiddenSet[cpu] {
			result = append(result, cpu)
		}
	}
	return result
}

type Manager struct {
	// GLOBAL ALLOCATION LOCK - all allocation operations must acquire this
	// This eliminates all race conditions between allocation, reallocation, and state updates
	allocationMu sync.Mutex

	// State access lock - separate from allocation lock to prevent deadlocks
	mu sync.RWMutex

	// Synchronization state tracking
	synchronized bool       // True after initial Synchronize() completes
	syncCond     *sync.Cond // Condition variable to wait for synchronization

	// Minimum CPUs that must remain unreserved for the shared pool. Exclusive
	// reservations (integer or annotated) that would go below this are
	// rejected at CreateContainer, where the failure is attributable —
	// instead of silently strangling shared/system workloads. 0 disables.
	minSharedCPUs int

	// Opt-in behavior flags (see the corresponding CLI flags for semantics)
	alignAnnotatedQuota bool // set CFS quota to match cores-ids count
	bindIntegerNUMA     bool // bind cpuset.mems when an integer allocation is single-NUMA

	// annotRef[cpu] -> refcount (annotated sharing)
	annotRef map[int]int

	// intOwner[cpu] -> containerID (integer exclusivity)
	intOwner map[int]string

	// byCID -> ContainerInfo (reverse lookup)
	byCID map[string]*ContainerInfo

	// Two-phase allocation commit: reservations made at CreateContainer are
	// recorded in the live maps immediately (concurrent allocations must see
	// them) but tracked here until the runtime confirms the container was
	// actually created (PostCreateContainer). If the create fails after our
	// adjustment — another plugin errors, image missing, request timeout —
	// no confirmation ever arrives, and the reservation is released when it
	// expires instead of describing a world that never happened.
	pendingConfirm        map[string]time.Time
	pendingConfirmTimeout time.Duration

	// Debouncing for shared pool updates during rapid container removals
	sharedPoolUpdatePending bool
	sharedPoolDebounceTimer *time.Timer
	pendingUpdateCallback   func([]*api.ContainerUpdate)

	// Note: In true stateless architecture, no cleanup timers needed
	// State is always queried fresh from the runtime
}

// GetAllocationLock returns the global allocation lock for external synchronization
// This allows callers like Synchronize() to participate in the global locking protocol
func (m *Manager) GetAllocationLock() *sync.Mutex {
	return &m.allocationMu
}

// waitForSynchronization blocks until initial Synchronize() completes
// All allocation operations must call this first to ensure consistent state
func (m *Manager) waitForSynchronization() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for !m.synchronized {
		wlog.Debugf("Waiting for initial synchronization to complete...")
		m.syncCond.Wait()
	}
	wlog.Debugf("Initial synchronization confirmed - proceeding with operation")
}

func NewManager() *Manager {
	m := &Manager{
		annotRef:              make(map[int]int),
		intOwner:              make(map[int]string),
		byCID:                 make(map[string]*ContainerInfo),
		pendingConfirm:        make(map[string]time.Time),
		pendingConfirmTimeout: 30 * time.Second,
		synchronized:          false,
		// Note: We maintain state based on Synchronize() + incremental updates
	}
	m.syncCond = sync.NewCond(&m.mu)
	return m
}

// ConfirmContainer promotes a pending allocation: the runtime reported the
// container as actually created (PostCreateContainer), so its reservation is
// now backed by reality.
func (m *Manager) ConfirmContainer(containerID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.pendingConfirm[containerID]; ok {
		delete(m.pendingConfirm, containerID)
		wlog.Debugf("Confirmed allocation for container %s", safeShortID(containerID))
	}
}

// markPendingLocked records that a just-made allocation awaits runtime
// confirmation. Caller must hold m.mu.
func (m *Manager) markPendingLocked(containerID string) {
	m.pendingConfirm[containerID] = time.Now().Add(m.pendingConfirmTimeout)
}

// expirePendingLocked releases reservations whose creates were never
// confirmed within the timeout. Runs lazily at the start of allocations, so
// an expired ghost reservation cannot starve real workloads for longer than
// the confirmation window. Caller must hold m.mu (write).
func (m *Manager) expirePendingLocked() {
	if len(m.pendingConfirm) == 0 {
		return
	}
	now := time.Now()
	for cid, deadline := range m.pendingConfirm {
		if !now.After(deadline) {
			continue
		}
		delete(m.pendingConfirm, cid)
		if m.byCID[cid] == nil {
			continue
		}
		wlog.Warnf("Allocation for container %s was never confirmed by the runtime (create likely failed after our adjustment); releasing its reservation", safeShortID(cid))
		m.releaseContainerLocked(cid)
	}
}

// TouchHeartbeat acquires and releases the global allocation lock, proving
// the allocation path is currently responsive. The liveness heartbeat calls
// this before refreshing its file, so a plugin wedged on the lock stops
// heartbeating and fails its probe.
func (m *Manager) TouchHeartbeat() {
	m.allocationMu.Lock()
	//nolint:staticcheck // empty critical section is the point
	m.allocationMu.Unlock()
}

// MarkUnsynchronized gates allocations until the next Synchronize completes.
// Called by the reconnect loop before re-registering with the runtime, so a
// fresh authoritative Synchronize rebuilds state before any allocation runs.
func (m *Manager) MarkUnsynchronized() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.synchronized = false
}

// SetAlignAnnotatedQuota makes annotated adjustments raise the container's
// CFS quota to cores-ids count x period, so a pod pinned to N CPUs can
// actually use N CPUs (the PRD promises unrestricted access to the listed
// CPUs; a lower limit throttles the pod while still reserving all N).
// Must be called before the plugin starts serving (flags are read lock-free
// on hot paths, some of which already hold the state lock).
func (m *Manager) SetAlignAnnotatedQuota(v bool) {
	m.alignAnnotatedQuota = v
}

// SetBindIntegerNUMA makes integer allocations bind cpuset.mems to their NUMA
// node when the allocation is single-node. New page allocations then stay
// NUMA-local; already-faulted pages are not migrated on later reallocation.
// Must be called before the plugin starts serving (see SetAlignAnnotatedQuota).
func (m *Manager) SetBindIntegerNUMA(v bool) {
	m.bindIntegerNUMA = v
}

// SetMinSharedCPUs configures the minimum shared-pool floor (0 disables).
func (m *Manager) SetMinSharedCPUs(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.minSharedCPUs = n
}

// ensureSharedFloorLocked verifies that reserving newExclusive additional
// CPUs still leaves at least minSharedCPUs unreserved for shared and system
// workloads. Caller must hold m.mu (read or write).
func (m *Manager) ensureSharedFloorLocked(alloc Allocator, newExclusive int) error {
	if m.minSharedCPUs <= 0 {
		return nil
	}
	free := len(alloc.GetOnlineCPUs()) - len(m.getReservedCPUsUnsafe())
	if free-newExclusive < m.minSharedCPUs {
		return fmt.Errorf("insufficient CPUs: reserving %d more would leave %d in the shared pool (minimum %d required for shared and system workloads)",
			newExclusive, free-newExclusive, m.minSharedCPUs)
	}
	return nil
}

// SetUpdateCallback sets the callback function for debounced shared pool updates
func (m *Manager) SetUpdateCallback(callback func([]*api.ContainerUpdate)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pendingUpdateCallback = callback
}

// scheduleSharedPoolUpdate schedules a debounced shared pool update
// buildSharedPoolUpdatesLocked recomputes the shared pool and returns cpuset
// updates for every recorded shared container whose per-pod forbidden CPUs are
// subtracted. Caller must hold m.mu.
func (m *Manager) buildSharedPoolUpdatesLocked(alloc Allocator) []*api.ContainerUpdate {
	updates := make([]*api.ContainerUpdate, 0)
	newSharedPool := m.computeSharedPool(alloc.GetOnlineCPUs())
	if len(newSharedPool) == 0 {
		return updates
	}

	for _, containerInfo := range m.byCID {
		if containerInfo.Mode != ModeShared {
			continue
		}
		containerPool := subtractCPUs(newSharedPool, containerInfo.Forbidden)
		if len(containerPool) == 0 {
			// Never leave a shared container with an empty cpuset
			continue
		}
		update := &api.ContainerUpdate{
			ContainerId: containerInfo.ID,
			Linux: &api.LinuxContainerUpdate{
				Resources: &api.LinuxResources{
					Cpu: &api.LinuxCPU{
						Cpus: numa.FormatCPUList(containerPool),
					},
				},
			},
		}
		// Shared-pool squeezes are best-effort by nature: these updates ride
		// other containers' create/stop responses, and a shared container
		// that exited between the state read and the runtime applying the
		// batch must not fail an unrelated pod's operation. Reallocation
		// updates (moving integer containers to make room for an annotated
		// pod) deliberately do NOT set this — there, failing the creation is
		// the transactional intent.
		update.SetIgnoreFailure()
		updates = append(updates, update)
		containerInfo.CPUs = containerPool
	}
	return updates
}

func (m *Manager) scheduleSharedPoolUpdate(alloc Allocator) {
	const debounceDelay = 500 * time.Millisecond

	// Cancel existing timer if any
	if m.sharedPoolDebounceTimer != nil {
		m.sharedPoolDebounceTimer.Stop()
	}

	// Set the update as pending
	m.sharedPoolUpdatePending = true

	// Schedule new timer
	m.sharedPoolDebounceTimer = time.AfterFunc(debounceDelay, func() {
		wlog.Debugf("scheduleSharedPoolUpdate timer fired, acquiring locks")
		// CRITICAL FIX: Acquire global allocation lock first to prevent races with allocations
		// This ensures shared pool updates don't interfere with ongoing container allocations
		m.allocationMu.Lock()
		defer m.allocationMu.Unlock()

		m.mu.Lock()
		wlog.Debugf("scheduleSharedPoolUpdate acquired locks")

		if !m.sharedPoolUpdatePending {
			wlog.Debugf("scheduleSharedPoolUpdate update not pending, releasing lock")
			m.mu.Unlock()
			return // Update was already processed or cancelled
		}

		// Generate updates for all shared containers
		updates := m.buildSharedPoolUpdatesLocked(alloc)

		m.sharedPoolUpdatePending = false

		// Extract callback and updates under lock, then release lock before calling
		var callback func([]*api.ContainerUpdate)
		if len(updates) > 0 && m.pendingUpdateCallback != nil {
			callback = m.pendingUpdateCallback
		}

		// Always unlock here - no defer needed since we handle all paths explicitly
		wlog.Debugf("scheduleSharedPoolUpdate releasing lock before callback")
		m.mu.Unlock()

		// Call the callback outside the lock to prevent deadlock
		if callback != nil {
			wlog.Debugf("scheduleSharedPoolUpdate calling callback with %d updates", len(updates))
			callback(updates)
			wlog.Debugf("scheduleSharedPoolUpdate callback completed")
		} else {
			wlog.Debugf("scheduleSharedPoolUpdate no callback to call")
		}
	})
}

// ContainerExists checks if a container exists in the state manager
func (m *Manager) ContainerExists(containerID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, exists := m.byCID[containerID]
	return exists
}

type Allocator interface {
	GetOnlineCPUs() []int
	AllocateExclusiveCPUs(count int, reserved []int) ([]int, error)
	// Add the new unified allocation method
	AllocateContainerCPUs(pod *api.PodSandbox, container *api.Container, reserved []int) ([]int, string, error)
	// Add method for allocation with forbidden CPUs
	AllocateContainerCPUsWithForbidden(pod *api.PodSandbox, container *api.Container, reserved []int, forbidden []int) ([]int, string, error)
	// Add the specific method for annotated containers with integer conflict checking
	HandleAnnotatedContainerWithIntegerConflictCheck(pod *api.PodSandbox, integerReserved []int) (*allocator.AllocationResult, error)
	// Add method for checking reallocation feasibility
	CanReallocateInteger(currentCPUs []int, conflictCPUs []int, allReserved []int) ([]int, bool)
	// NUMA memory nodes covering a CPU set (for annotated memory binding)
	GetMemNodesForCPUs(cpus []int) []int
}

// ReallocationPlan represents a plan for reallocating integer containers
type ReallocationPlan struct {
	ContainerID string
	OldCPUs     []int
	NewCPUs     []int
	MemNodes    []int
}

// pendingReallocationPlan removed - now instance-based in Manager struct

// AllocateAnnotated performs allocation of annotated containers with proper synchronization
// DESIGN PRINCIPLE: Wait for initial Synchronize(), then use in-memory state with global locking
func (m *Manager) AllocateAnnotated(pod *api.PodSandbox, container *api.Container, alloc Allocator) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	// STEP 1: Wait for initial synchronization to complete
	m.waitForSynchronization()

	// STEP 2: GLOBAL ALLOCATION LOCK - prevents ALL race conditions
	m.allocationMu.Lock()
	defer m.allocationMu.Unlock()

	wlog.Debugf("AllocateAnnotated acquired global lock for container %s", safeShortID(container.Id))

	// STEP 3: Get current state from memory (synchronized from Synchronize() + incremental updates)
	m.mu.Lock()
	m.expirePendingLocked()
	currentIntegerReserved := m.getIntegerReservedCPUsUnsafe()
	currentAnnotatedReserved := m.getAnnotatedCPUsUnsafe()
	m.mu.Unlock()

	wlog.Debugf("Memory state - integer reserved: %v, annotated reserved: %v", currentIntegerReserved, currentAnnotatedReserved)

	// STEP 2: Try direct allocation (no conflicts)
	result, err := alloc.HandleAnnotatedContainerWithIntegerConflictCheck(pod, currentIntegerReserved)
	if err == nil {
		// SUCCESS: No conflicts, record atomically and return
		wlog.Debugf("No conflicts for annotated container %s, recording atomically", safeShortID(container.Id))
		adjustment := m.createAnnotatedAdjustment(result)
		if quota := m.annotatedQuota(container, len(result.CPUs)); quota != nil {
			adjustment.Linux.Resources.Cpu.Quota = quota
		}

		// Record state atomically
		m.mu.Lock()
		// Enforce the shared-pool floor on the CPUs this annotation newly
		// reserves (already-annotated CPUs are refcounted, not new)
		newlyReserved := 0
		for _, cpu := range result.CPUs {
			if m.annotRef[cpu] == 0 {
				newlyReserved++
			}
		}
		if err := m.ensureSharedFloorLocked(alloc, newlyReserved); err != nil {
			m.mu.Unlock()
			return nil, nil, err
		}
		m.recordAnnotatedContainerUnsafe(container, pod, result.CPUs)
		m.markPendingLocked(container.Id)
		// The reserved set grew, so running shared containers must be squeezed
		// off the newly reserved CPUs (PRD 3.2). Returned synchronously so NRI
		// applies them with the CreateContainer response.
		updates := m.buildSharedPoolUpdatesLocked(alloc)
		m.mu.Unlock()

		return adjustment, updates, nil
	}

	// STEP 3: Check if error is a conflict (can be resolved) vs invalid annotation (cannot be resolved)
	if strings.Contains(err.Error(), "invalid CPU list") ||
		strings.Contains(err.Error(), "not online") ||
		strings.Contains(err.Error(), "missing") {
		wlog.Debugf("Invalid annotation for annotated container %s: %v", safeShortID(container.Id), err)
		return nil, nil, err
	}

	// STEP 4: Handle conflicts with reallocation
	wlog.Debugf("Conflicts detected for annotated container %s, attempting reallocation: %v", safeShortID(container.Id), err)

	cpuList, exists := pod.Annotations[WekaAnnotation]
	if !exists {
		return nil, nil, fmt.Errorf("missing %s annotation", WekaAnnotation)
	}

	requestedCPUs, err := numa.ParseCPUList(cpuList)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid CPU list in annotation: %w", err)
	}

	// STEP 5: Calculate reallocation plan atomically
	reallocationPlan, adjustment, err := m.calculateReallocationPlan(requestedCPUs, container, alloc)
	if err != nil {
		wlog.Debugf("Reallocation planning failed: %v", err)
		return nil, nil, fmt.Errorf("cannot reallocate conflicting containers: %w", err)
	}

	// STEP 6: Execute reallocation and record new state atomically
	updates, err := m.executeReallocationPlanAtomic(reallocationPlan, container, pod, requestedCPUs)
	if err != nil {
		return nil, nil, fmt.Errorf("reallocation execution failed: %w", err)
	}

	// The reserved set changed; squeeze shared containers off the new CPUs.
	// Combined with the reallocation updates so NRI applies everything with
	// the CreateContainer response.
	m.mu.Lock()
	updates = append(updates, m.buildSharedPoolUpdatesLocked(alloc)...)
	m.mu.Unlock()

	wlog.Debugf("Successfully planned reallocation of %d containers for annotated container %s",
		len(reallocationPlan), safeShortID(container.Id))

	return adjustment, updates, nil
}

// updateReservedSetForPlan updates the reserved set by removing old CPUs and adding new ones
func (m *Manager) updateReservedSetForPlan(reserved []int, oldCPUs []int, newCPUs []int) []int {
	reservedSet := make(map[int]struct{})
	for _, cpu := range reserved {
		reservedSet[cpu] = struct{}{}
	}

	// Remove old CPUs
	for _, cpu := range oldCPUs {
		delete(reservedSet, cpu)
	}

	// Add new CPUs
	for _, cpu := range newCPUs {
		reservedSet[cpu] = struct{}{}
	}

	var result []int
	for cpu := range reservedSet {
		result = append(result, cpu)
	}

	return result
}

// createAnnotatedAdjustment creates a container adjustment for an annotated container
// annotatedQuotaLocked returns the aligned CFS quota for an annotated
// container (cores-ids count x its period), or nil when alignment is off.
func (m *Manager) annotatedQuota(container *api.Container, cpuCount int) *api.OptionalInt64 {
	if !m.alignAnnotatedQuota {
		return nil
	}
	period := uint64(100000)
	if container != nil && container.Linux != nil && container.Linux.Resources != nil &&
		container.Linux.Resources.Cpu != nil && container.Linux.Resources.Cpu.Period != nil &&
		container.Linux.Resources.Cpu.Period.GetValue() > 0 {
		period = container.Linux.Resources.Cpu.Period.GetValue()
	}
	return &api.OptionalInt64{Value: int64(cpuCount) * int64(period)}
}

func (m *Manager) createAnnotatedAdjustment(result *allocator.AllocationResult) *api.ContainerAdjustment {
	// Use comma-separated format instead of range format for annotated containers
	// This might fix NRI/containerd compatibility issues
	cpuList := formatCPUListCommaSeparated(result.CPUs)
	wlog.Debugf("createAnnotatedAdjustment received CPUs: %v, formatted as: %s (comma-separated)", result.CPUs, cpuList)
	adjustment := &api.ContainerAdjustment{
		Linux: &api.LinuxContainerAdjustment{
			Resources: &api.LinuxResources{
				Cpu: &api.LinuxCPU{
					Cpus: cpuList,
				},
			},
		},
	}

	// Set memory nodes for exclusive containers
	if len(result.MemNodes) > 0 {
		adjustment.Linux.Resources.Cpu.Mems = numa.FormatCPUList(result.MemNodes)
	}

	return adjustment
}

// formatCPUListCommaSeparated formats a CPU list as comma-separated values (e.g., "0,1,2")
// instead of using range notation (e.g., "0-2")
func formatCPUListCommaSeparated(cpus []int) string {
	if len(cpus) == 0 {
		return ""
	}

	sort.Ints(cpus)
	strs := make([]string, len(cpus))
	for i, cpu := range cpus {
		strs[i] = fmt.Sprintf("%d", cpu)
	}
	return strings.Join(strs, ",")
}

// GetContainerInfo returns container information by container ID
func (m *Manager) GetContainerInfo(containerID string) *ContainerInfo {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.byCID[containerID]
}

func (m *Manager) Synchronize(pods []*api.PodSandbox, containers []*api.Container, alloc Allocator) ([]*api.ContainerUpdate, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	// Count containers by state for debugging phantom container issues
	stoppedCount := 0
	for _, container := range containers {
		if container != nil && container.GetState() == api.ContainerState_CONTAINER_STOPPED {
			stoppedCount++
		}
	}
	if stoppedCount > 0 {
		wlog.Infof("Synchronizing: filtering out %d stopped containers from %d total", stoppedCount, len(containers))
	}

	// Clear existing state (including any invalid containers from previous runs)
	wlog.Debugf("CRITICAL DEBUG: Synchronize() CLEARING STATE - before clear: intOwner=%d entries, annotRef=%d entries, byCID=%d entries", len(m.intOwner), len(m.annotRef), len(m.byCID))
	if wlog.DebugEnabled() {
		for cpu, owner := range m.intOwner {
			wlog.Debugf("CRITICAL DEBUG: Synchronize() CLEARING intOwner - CPU %d was owned by %s", cpu, safeShortID(owner))
		}
	}
	m.annotRef = make(map[int]int)
	m.intOwner = make(map[int]string)
	m.byCID = make(map[string]*ContainerInfo)
	m.pendingConfirm = make(map[string]time.Time)
	wlog.Debugf("CRITICAL DEBUG: Synchronize() STATE CLEARED - now: intOwner=%d entries, annotRef=%d entries, byCID=%d entries", len(m.intOwner), len(m.annotRef), len(m.byCID))
	// Separate containers by type for prioritized processing
	var annotatedContainers []*api.Container
	var integerContainers []*api.Container
	var sharedContainers []*api.Container

	for _, container := range containers {
		// Add safety checks to prevent panics
		if container == nil || container.PodSandboxId == "" {
			wlog.Warnf("Skipping nil container or container with empty PodSandboxId")
			continue
		}

		// Filter out terminated containers to avoid managing phantom containers
		if container.GetState() == api.ContainerState_CONTAINER_STOPPED {
			wlog.Infof("Skipping stopped container %s", safeShortID(container.Id))
			continue
		}

		pod := m.findPod(pods, container.PodSandboxId)
		if pod == nil {
			continue
		}

		mode := m.determineContainerMode(pod, container)
		switch mode {
		case "annotated":
			annotatedContainers = append(annotatedContainers, container)
		case "integer":
			integerContainers = append(integerContainers, container)
		case "shared":
			sharedContainers = append(sharedContainers, container)
		default:
			wlog.Warnf("Unknown container mode '%s' for container %s", mode, safeShortID(container.Id))
		}
	}

	updates := make([]*api.ContainerUpdate, 0)

	// Phase 1: Process annotated containers (highest priority)
	// Note: No need for live reallocation during sync since we're rebuilding state

	var skippedContainers []string
	for _, container := range annotatedContainers {
		pod := m.findPod(pods, container.PodSandboxId)
		if pod == nil {
			wlog.Warnf("Pod not found for annotated container %s, skipping", container.Id)
			skippedContainers = append(skippedContainers, container.Id)
			continue
		}

		// For annotated containers, we need to check only for conflicts with INTEGER containers
		// Sharing between annotated containers is allowed
		integerReserved := make([]int, 0)
		for cpu := range m.intOwner {
			integerReserved = append(integerReserved, cpu)
		}

		result, err := alloc.HandleAnnotatedContainerWithIntegerConflictCheck(pod, integerReserved)
		if err != nil {
			// Enhanced error handling: Log detailed information and track the container
			cpuAnnotation := ""
			if pod.Annotations != nil {
				cpuAnnotation = pod.Annotations[WekaAnnotation]
			}
			wlog.Warnf("Skipping annotated container %s (pod %s/%s) due to invalid CPU annotation '%s': %v",
				container.Id, pod.Namespace, pod.Name, cpuAnnotation, err)

			// Track this container as problematic for debugging purposes
			// These invalid containers won't interfere with normal allocation since they have no CPUs
			info := &ContainerInfo{
				ID:        container.Id,
				Mode:      "invalid-annotated", // Special mode for problematic containers
				CPUs:      nil,                 // No CPUs allocated
				PodID:     container.PodSandboxId,
				PodUID:    pod.Uid,
				CreatedAt: time.Now(),
			}
			m.byCID[container.Id] = info
			skippedContainers = append(skippedContainers, container.Id)
			continue
		}

		// Annotated container allocation successful
		info := &ContainerInfo{
			ID:        container.Id,
			Mode:      ModeAnnotated,
			CPUs:      result.CPUs,
			PodID:     container.PodSandboxId,
			PodUID:    pod.Uid,
			CreatedAt: time.Now(),
		}

		m.byCID[container.Id] = info

		// Update annotation reference counts
		for _, cpu := range result.CPUs {
			m.annotRef[cpu]++
		}

		// Create container update to apply CPU restrictions during synchronization
		// This ensures annotated containers discovered during sync get proper CPU assignments
		if len(result.CPUs) > 0 {
			update := &api.ContainerUpdate{
				ContainerId: container.Id,
				Linux: &api.LinuxContainerUpdate{
					Resources: &api.LinuxResources{
						Cpu: &api.LinuxCPU{
							Cpus: numa.FormatCPUList(result.CPUs),
						},
					},
				},
			}

			// Set memory nodes if specified
			if len(result.MemNodes) > 0 {
				update.Linux.Resources.Cpu.Mems = numa.FormatCPUList(result.MemNodes)
			}

			updates = append(updates, update)
			wlog.Debugf("Adding CPU restriction update for annotated container %s: %v", safeShortID(container.Id), result.CPUs)
		}
	}

	if len(skippedContainers) > 0 {
		wlog.Infof("State synchronization completed with %d skipped containers: %v", len(skippedContainers), skippedContainers)
	}

	// Phase 2: Process integer containers (medium priority)
	for _, container := range integerContainers {
		pod := m.findPod(pods, container.PodSandboxId)
		if pod == nil {
			wlog.Warnf("Pod not found for integer container %s, skipping", container.Id)
			skippedContainers = append(skippedContainers, container.Id)
			continue
		}

		// CRITICAL FIX: During synchronization, we need to discover what CPUs the container
		// already has, NOT reallocate new ones. The container is already running with specific CPUs.

		// Get current CPU assignment from container's Linux resources
		var currentCPUs []int

		// DEBUG: Log what NRI data is available for this container
		if container.Linux != nil && container.Linux.Resources != nil && container.Linux.Resources.Cpu != nil {
			wlog.Debugf("Container %s NRI CPU data - Cpus: '%s', Quota: %v, Period: %v",
				safeShortID(container.Id),
				container.Linux.Resources.Cpu.Cpus,
				container.Linux.Resources.Cpu.Quota,
				container.Linux.Resources.Cpu.Period)
		} else {
			wlog.Debugf("Container %s has no NRI CPU resource data", safeShortID(container.Id))
		}

		if container.Linux != nil && container.Linux.Resources != nil &&
			container.Linux.Resources.Cpu != nil && container.Linux.Resources.Cpu.Cpus != "" {
			var err error
			currentCPUs, err = numa.ParseCPUList(container.Linux.Resources.Cpu.Cpus)
			if err != nil {
				wlog.Warnf("Skipping integer container %s (pod %s/%s) due to invalid CPU assignment '%s': %v",
					container.Id, pod.Namespace, pod.Name, container.Linux.Resources.Cpu.Cpus, err)

				// During synchronization, don't track problematic containers to avoid state pollution
				// They will be handled during next container creation/update cycle
				wlog.Debugf("Skipping problematic container %s during sync to avoid state corruption", container.Id)
				skippedContainers = append(skippedContainers, container.Id)
				continue
			}

			// Validate CPUs are actually online
			invalidCPUs := []int{}
			onlineCPUSet := make(map[int]struct{})
			for _, onlineCPU := range alloc.GetOnlineCPUs() {
				onlineCPUSet[onlineCPU] = struct{}{}
			}

			for _, cpu := range currentCPUs {
				if _, isOnline := onlineCPUSet[cpu]; !isOnline {
					invalidCPUs = append(invalidCPUs, cpu)
				}
			}

			if len(invalidCPUs) > 0 {
				wlog.Warnf("Integer container %s has invalid CPU assignments %v (not online), skipping", container.Id, invalidCPUs)

				// Track this container as problematic for debugging purposes
				info := &ContainerInfo{
					ID:     container.Id,
					Mode:   "invalid-integer", // Special mode for problematic containers
					CPUs:   nil,               // No CPUs allocated
					PodID:  container.PodSandboxId,
					PodUID: pod.Uid,
				}
				m.byCID[container.Id] = info
				skippedContainers = append(skippedContainers, container.Id)
				continue
			}

			// CRITICAL FIX: Validate that the existing CPU assignment makes sense for an integer container
			// Calculate expected CPU count from container resource requirements
			expectedCPUCount := 0
			if container.Linux.Resources.Cpu != nil &&
				container.Linux.Resources.Cpu.Quota != nil &&
				container.Linux.Resources.Cpu.Period != nil {
				quota := container.Linux.Resources.Cpu.Quota.GetValue()
				period := int64(container.Linux.Resources.Cpu.Period.GetValue())
				if quota > 0 && period > 0 {
					expectedCPUCount = int(quota / period)
				}
			}

			// If the current CPU assignment is far wider than the quota, the
			// container was almost certainly created while the plugin was down
			// and inherited the node-wide cpuset. Skipping it would let its
			// CPUs be handed out as "free" while it keeps running wide, so
			// instead allocate a proper exclusive set now — the unconditional
			// restriction update below applies it to the running container.
			if expectedCPUCount > 0 && len(currentCPUs) > expectedCPUCount*4 {
				wlog.Debugf("Integer container %s has %d CPUs but expected ~%d (unrestricted cpuset, plugin was likely down at creation) - repairing with fresh allocation",
					container.Id, len(currentCPUs), expectedCPUCount)
				reserved := m.getReservedCPUsUnsafe()
				repairedCPUs, _, err := alloc.AllocateContainerCPUs(pod, container, reserved)
				if err != nil {
					wlog.Errorf("Failed to repair unrestricted integer container %s during sync: %v - skipping", container.Id, err)
					continue
				}
				currentCPUs = repairedCPUs
			}

			wlog.Debugf("Synchronizing integer container %s with existing CPUs %v (expected ~%d CPUs)",
				container.Id, currentCPUs, expectedCPUCount)
		} else {
			// Fallback: If we can't discover current CPUs, allocate new ones
			wlog.Debugf("Cannot discover existing CPUs for integer container %s, fallback to allocation", container.Id)
			reserved := m.getReservedCPUsUnsafe()
			var err error
			currentCPUs, _, err = alloc.AllocateContainerCPUs(pod, container, reserved)
			if err != nil {
				wlog.Infof("Error allocating CPUs for integer container %s: %v", container.Id, err)
				continue
			}
		}

		// Integer container allocation successful

		info := &ContainerInfo{
			ID:     container.Id,
			Mode:   ModeInteger,
			CPUs:   currentCPUs,
			PodID:  container.PodSandboxId,
			PodUID: pod.Uid,
		}

		m.byCID[container.Id] = info

		// Check for conflicts with annotated containers and reallocate if needed
		var conflictFreeCPUs []int
		var hasConflicts bool

		for _, cpu := range currentCPUs {
			if _, hasAnnotated := m.annotRef[cpu]; hasAnnotated {
				hasConflicts = true
				wlog.Warnf("CPU %d conflict detected - integer container %s conflicts with annotated containers during sync", cpu, container.Id)
			} else {
				conflictFreeCPUs = append(conflictFreeCPUs, cpu)
			}
		}

		// If we have conflicts, REALLOCATE the integer container to available CPUs
		var finalCPUs []int
		if hasConflicts {
			wlog.Debugf("Integer container %s has %d CPU conflicts, attempting reallocation during sync",
				container.Id, len(currentCPUs)-len(conflictFreeCPUs))

			// Build reserved CPU list for reallocation (annotated + other integer containers)
			reserved := make([]int, 0)
			for cpu := range m.annotRef {
				reserved = append(reserved, cpu)
			}
			for cpu := range m.intOwner {
				if m.intOwner[cpu] != container.Id { // Don't count our own CPUs as reserved
					reserved = append(reserved, cpu)
				}
			}

			// Attempt reallocation using the allocator
			newCPUs, _, err := alloc.AllocateContainerCPUs(pod, container, reserved)
			if err != nil {
				// Reallocation failed - this is a critical error during sync
				wlog.Errorf("Failed to reallocate integer container %s during sync: %v", container.Id, err)
				// Use only non-conflicting CPUs as fallback (may be empty)
				finalCPUs = conflictFreeCPUs
			} else {
				finalCPUs = newCPUs
				wlog.Debugf("Successfully reallocated integer container %s from %v to %v during sync",
					container.Id, currentCPUs, finalCPUs)
			}
		} else {
			// No conflicts, use original CPUs
			finalCPUs = currentCPUs
		}

		// Update integer ownership mapping for the final CPU assignment
		for _, cpu := range finalCPUs {
			m.intOwner[cpu] = container.Id
		}

		// Update container info with final CPU assignment
		info.CPUs = finalCPUs
		currentCPUs = finalCPUs // Update for the container update below

		// Create container update to apply CPU restrictions during synchronization
		// This ensures containers discovered during sync get proper CPU assignments
		if len(currentCPUs) > 0 {
			update := &api.ContainerUpdate{
				ContainerId: container.Id,
				Linux: &api.LinuxContainerUpdate{
					Resources: &api.LinuxResources{
						Cpu: &api.LinuxCPU{
							Cpus: numa.FormatCPUList(currentCPUs),
						},
					},
				},
			}
			updates = append(updates, update)
			wlog.Debugf("Adding CPU restriction update for integer container %s: %v", safeShortID(container.Id), currentCPUs)
		}
	}

	// Phase 3: Process shared containers (lowest priority)
	sharedPool := m.computeSharedPool(alloc.GetOnlineCPUs())

	for _, container := range sharedContainers {
		pod := m.findPod(pods, container.PodSandboxId)
		if pod == nil {
			continue
		}

		forbidden := containerutil.GetForbiddenCPUs(pod)
		containerPool := subtractCPUs(sharedPool, forbidden)

		info := &ContainerInfo{
			ID:        container.Id,
			Mode:      ModeShared,
			CPUs:      containerPool,
			PodID:     container.PodSandboxId,
			PodUID:    pod.Uid,
			Forbidden: forbidden,
			CreatedAt: time.Now(),
		}

		m.byCID[container.Id] = info

		// Create update for shared container to use current shared pool
		if len(containerPool) > 0 {
			update := &api.ContainerUpdate{
				ContainerId: container.Id,
				Linux: &api.LinuxContainerUpdate{
					Resources: &api.LinuxResources{
						Cpu: &api.LinuxCPU{
							Cpus: numa.FormatCPUList(containerPool),
						},
					},
				},
			}
			updates = append(updates, update)
		}
	}

	// Mark synchronization as complete and notify waiting operations
	// NOTE: We already hold m.mu lock from the beginning of this function
	m.synchronized = true
	m.syncCond.Broadcast() // Wake up any operations waiting for synchronization

	wlog.Debugf("Synchronize() completed - state manager now synchronized")
	return updates, nil
}

// ReleaseContainer frees a stopped container's reservations and returns the
// resulting shared pool updates synchronously, so the caller can hand them to
// NRI in the StopContainer response instead of issuing an update RPC that can
// race containerd's event dispatch. Idempotent: unknown IDs are a no-op.
func (m *Manager) ReleaseContainer(containerID string, alloc Allocator) ([]*api.ContainerUpdate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	info := m.releaseContainerLocked(containerID)
	if info == nil {
		return nil, nil
	}
	if info.Mode == ModeShared {
		// Releasing a shared container does not change the pool
		return nil, nil
	}
	return m.buildSharedPoolUpdatesLocked(alloc), nil
}

// releaseContainerLocked releases a container's reservations and drops it from
// state. Returns the released info, or nil if the container was unknown.
// Caller must hold m.mu.
func (m *Manager) releaseContainerLocked(containerID string) *ContainerInfo {
	delete(m.pendingConfirm, containerID)
	info := m.byCID[containerID]
	if info == nil {
		wlog.Debugf("release called for unknown container %s (not in state)", safeShortID(containerID))
		return nil
	}

	wlog.Debugf("releasing container %s mode=%s CPUs=%v (before: intOwner=%d entries, annotRef=%d entries)",
		safeShortID(containerID), info.Mode, info.CPUs, len(m.intOwner), len(m.annotRef))

	// Release reservations with enhanced validation
	switch info.Mode {
	case ModeAnnotated:
		for _, cpu := range info.CPUs {
			if count := m.annotRef[cpu]; count > 1 {
				m.annotRef[cpu] = count - 1
				wlog.Debugf("Decremented annotation count for CPU %d to %d", cpu, count-1)
			} else {
				delete(m.annotRef, cpu)
				wlog.Debugf("Released annotated CPU %d from container %s", cpu, safeShortID(containerID))
			}
		}
	case ModeInteger:
		// Only release CPUs this container actually owns — deleting another
		// container's ownership entry would let its CPUs be double-allocated
		for _, cpu := range info.CPUs {
			if currentOwner := m.intOwner[cpu]; currentOwner != containerID {
				wlog.Warnf("CPU %d ownership mismatch during removal - expected %s, found %s - leaving ownership intact",
					cpu, safeShortID(containerID), safeShortID(currentOwner))
				continue
			}
			delete(m.intOwner, cpu)
			wlog.Debugf("Released integer CPU %d from container %s", cpu, safeShortID(containerID))
		}
	case ModeShared:
		// No specific reservations to release for shared containers
	case "invalid-annotated", "invalid-integer":
		// Invalid containers don't have CPU reservations to release
		wlog.Debugf("Removing invalid container %s (mode: %s)", safeShortID(containerID), info.Mode)
	}

	delete(m.byCID, containerID)

	wlog.Debugf("released container %s (after: intOwner=%d entries, annotRef=%d entries)",
		safeShortID(containerID), len(m.intOwner), len(m.annotRef))

	// CRITICAL FIX: Validate state consistency after removal
	m.validateStateConsistency()

	return info
}

func (m *Manager) RemoveContainer(containerID string, alloc Allocator) ([]*api.ContainerUpdate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if info := m.releaseContainerLocked(containerID); info == nil {
		return nil, nil
	}

	// If we have a callback set up, use debounced updates to prevent explosion during rapid deletions
	if m.pendingUpdateCallback != nil {
		m.scheduleSharedPoolUpdate(alloc)
		return nil, nil // Updates will be handled by debounced callback
	}

	// Fallback to immediate updates for backwards compatibility (tests, etc.)
	// Kept as an inline loop only for the no-callback path; mirrors
	// buildSharedPoolUpdatesLocked including the best-effort marking.
	updates := make([]*api.ContainerUpdate, 0)
	newSharedPool := m.computeSharedPool(alloc.GetOnlineCPUs())

	for _, containerInfo := range m.byCID {
		if containerInfo.Mode == ModeShared && len(newSharedPool) > 0 {
			containerPool := subtractCPUs(newSharedPool, containerInfo.Forbidden)
			if len(containerPool) == 0 {
				continue
			}
			update := &api.ContainerUpdate{
				ContainerId: containerInfo.ID,
				Linux: &api.LinuxContainerUpdate{
					Resources: &api.LinuxResources{
						Cpu: &api.LinuxCPU{
							Cpus: numa.FormatCPUList(containerPool),
						},
					},
				},
			}
			update.SetIgnoreFailure()
			updates = append(updates, update)
			containerInfo.CPUs = containerPool
		}
	}

	return updates, nil
}

func (m *Manager) GetReservedCPUs() []int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.getReservedCPUsUnsafe()
}

// AllocateShared allocates the shared pool (minus per-pod forbidden CPUs) for a
// shared container and records it in state so later shared pool updates reach
// it. Uses the same synchronization gate and global allocation lock as the
// integer/annotated paths to avoid racing in-flight exclusive allocations.
func (m *Manager) AllocateShared(pod *api.PodSandbox, container *api.Container, alloc Allocator, forbidden []int) (*api.ContainerAdjustment, error) {
	m.waitForSynchronization()

	m.allocationMu.Lock()
	defer m.allocationMu.Unlock()

	m.mu.Lock()
	m.expirePendingLocked()
	reserved := m.getReservedCPUsUnsafe()
	m.mu.Unlock()

	cpus, _, err := alloc.AllocateContainerCPUsWithForbidden(pod, container, reserved, forbidden)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.byCID[container.Id] = &ContainerInfo{
		ID:        container.Id,
		Mode:      ModeShared,
		CPUs:      cpus,
		PodID:     container.PodSandboxId,
		PodUID:    pod.Uid,
		Forbidden: forbidden,
		CreatedAt: time.Now(),
	}
	m.markPendingLocked(container.Id)
	m.mu.Unlock()

	return &api.ContainerAdjustment{
		Linux: &api.LinuxContainerAdjustment{
			Resources: &api.LinuxResources{
				Cpu: &api.LinuxCPU{
					Cpus: numa.FormatCPUList(cpus),
				},
			},
		},
	}, nil
}

// AllocateInteger performs allocation of integer containers with proper synchronization
// DESIGN PRINCIPLE: Wait for initial Synchronize(), then use in-memory state with global locking
func (m *Manager) AllocateInteger(pod *api.PodSandbox, container *api.Container, alloc Allocator, forbidden []int) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	// STEP 1: Wait for initial synchronization to complete
	m.waitForSynchronization()

	// STEP 2: GLOBAL ALLOCATION LOCK - prevents ALL race conditions
	m.allocationMu.Lock()
	defer m.allocationMu.Unlock()

	wlog.Debugf("AllocateInteger acquired global lock for container %s", safeShortID(container.Id))

	// CRITICAL DEBUG: Log current state when entering allocation
	m.mu.RLock()
	wlog.Debugf("AllocateInteger ENTRY STATE - intOwner has %d entries, annotRef has %d entries, byCID has %d entries", len(m.intOwner), len(m.annotRef), len(m.byCID))
	if wlog.DebugEnabled() {
		for cpu, owner := range m.intOwner {
			wlog.Debugf("AllocateInteger ENTRY STATE - CPU %d owned by %s", cpu, safeShortID(owner))
		}
	}
	m.mu.RUnlock()

	// STEP 3: Get current state from memory (synchronized from Synchronize() + incremental updates)
	m.mu.Lock()
	m.expirePendingLocked()
	currentReserved := m.getReservedCPUsUnsafe()
	currentAnnotated := m.getAnnotatedCPUsUnsafe()
	floorErr := m.ensureSharedFloorLocked(alloc, containerutil.IntegerCPUCount(container))
	m.mu.Unlock()
	if floorErr != nil {
		return nil, nil, floorErr
	}

	wlog.Debugf("Memory state - reserved: %v, annotated: %v, forbidden: %v", currentReserved, currentAnnotated, forbidden)

	// STEP 2: Check for conflicts with annotated containers (REJECT if conflict)
	annotatedSet := make(map[int]struct{})
	for _, cpu := range currentAnnotated {
		annotatedSet[cpu] = struct{}{}
	}

	// STEP 3: Combine all unavailable CPUs
	allUnavailable := make(map[int]struct{})
	for _, cpu := range currentReserved {
		allUnavailable[cpu] = struct{}{}
	}
	for _, cpu := range currentAnnotated {
		allUnavailable[cpu] = struct{}{}
	}
	for _, cpu := range forbidden {
		allUnavailable[cpu] = struct{}{}
	}

	var unavailableSlice []int
	for cpu := range allUnavailable {
		unavailableSlice = append(unavailableSlice, cpu)
	}

	// STEP 4: Attempt allocation
	cpus, _, err := alloc.AllocateContainerCPUsWithForbidden(pod, container, unavailableSlice, nil)
	if err != nil {
		// Check if this is due to annotated container conflict
		if len(currentAnnotated) > 0 {
			conflictCPUs := make([]int, 0)
			for _, cpu := range forbidden {
				if _, isAnnotated := annotatedSet[cpu]; isAnnotated {
					conflictCPUs = append(conflictCPUs, cpu)
				}
			}
			if len(conflictCPUs) > 0 {
				return nil, nil, fmt.Errorf("integer container allocation rejected: conflicts with annotated containers on CPUs %v", conflictCPUs)
			}
		}

		wlog.Debugf("Integer allocation failed for container %s: %v", safeShortID(container.Id), err)
		return nil, nil, fmt.Errorf("failed to allocate CPUs: %w", err)
	}

	// STEP 5: Validate no CPU ownership conflicts (double-check)
	m.mu.RLock()
	var conflicts []int
	var conflictOwners []string

	for _, cpu := range cpus {
		if existingOwner := m.intOwner[cpu]; existingOwner != "" {
			conflicts = append(conflicts, cpu)
			conflictOwners = append(conflictOwners, safeShortID(existingOwner))
		}
		// Also check annotated conflicts (should not happen but safety check)
		if _, hasAnnotated := m.annotRef[cpu]; hasAnnotated {
			wlog.Errorf("Integer container %s attempted to allocate annotated CPU %d", safeShortID(container.Id), cpu)
			conflicts = append(conflicts, cpu)
		}
	}
	m.mu.RUnlock()

	if len(conflicts) > 0 {
		return nil, nil, fmt.Errorf("CPU conflict detected during integer allocation: CPUs %v already owned by %v", conflicts, conflictOwners)
	}

	// STEP 6: Record allocation in internal state for consistency
	// Even in "stateless" architecture, we need to track containers for RemoveContainer() calls
	// The "stateless" part refers to querying fresh reserved CPUs, not avoiding all state
	m.mu.Lock()

	info := &ContainerInfo{
		ID:        container.Id,
		Mode:      ModeInteger,
		CPUs:      cpus,
		PodID:     container.PodSandboxId,
		PodUID:    pod.Uid,
		CreatedAt: time.Now(),
	}

	m.byCID[container.Id] = info

	// Record integer CPU ownership, pending runtime confirmation
	for _, cpu := range cpus {
		m.intOwner[cpu] = container.Id
		wlog.Debugf("StatelessAllocateInteger - assigned CPU %d to container %s", cpu, safeShortID(container.Id))
	}
	m.markPendingLocked(container.Id)

	// The reserved set grew, so running shared containers must be squeezed off
	// the newly exclusive CPUs (PRD 3.2). Returned synchronously so NRI applies
	// them as part of the CreateContainer response — plugin-initiated update
	// RPCs during create bursts deadlock against containerd's event dispatch.
	updates := m.buildSharedPoolUpdatesLocked(alloc)

	m.mu.Unlock()

	wlog.Debugf("StatelessAllocateInteger - recorded container %s in state with CPUs %v", safeShortID(container.Id), cpus)

	// STEP 7: Create adjustment
	adjustment := &api.ContainerAdjustment{
		Linux: &api.LinuxContainerAdjustment{
			Resources: &api.LinuxResources{
				Cpu: &api.LinuxCPU{
					Cpus: numa.FormatCPUList(cpus),
				},
			},
		},
	}
	if mems := m.integerMems(alloc, cpus); mems != "" {
		adjustment.Linux.Resources.Cpu.Mems = mems
	}

	wlog.Debugf("Successfully allocated integer container %s with CPUs %v", safeShortID(container.Id), cpus)
	wlog.Debugf("TRUE STATELESS - allocation recorded by NRI, will be discovered in next query")
	return adjustment, updates, nil
}

func (m *Manager) GetIntegerReservedCPUs() []int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.getIntegerReservedCPUsUnsafe()
}

func (m *Manager) getIntegerReservedCPUsUnsafe() []int {
	var reserved []int
	for cpu := range m.intOwner {
		reserved = append(reserved, cpu)
	}
	wlog.Debugf("getIntegerReservedCPUsUnsafe() returning %v, intOwner map has %d entries", reserved, len(m.intOwner))
	return reserved
}

// NEW STATELESS HELPER METHODS - these fetch fresh state every time

// getAnnotatedCPUsUnsafe returns CPUs reserved by annotated containers from memory (caller must hold lock)
func (m *Manager) getAnnotatedCPUsUnsafe() []int {
	var annotated []int
	for cpu := range m.annotRef {
		annotated = append(annotated, cpu)
	}
	return annotated
}

// recordAnnotatedContainerUnsafe records an annotated container without locking (caller must hold lock)
func (m *Manager) recordAnnotatedContainerUnsafe(container *api.Container, pod *api.PodSandbox, cpus []int) {
	info := &ContainerInfo{
		ID:        container.Id,
		Mode:      ModeAnnotated,
		CPUs:      cpus,
		PodID:     container.PodSandboxId,
		PodUID:    pod.Uid,
		CreatedAt: time.Now(),
	}

	m.byCID[container.Id] = info

	// Update annotation reference counts
	for _, cpu := range cpus {
		m.annotRef[cpu]++
	}

	wlog.Debugf("Recorded annotated container %s with CPUs %v", safeShortID(container.Id), cpus)
}

// calculateReallocationPlan calculates what integer containers need to be moved
func (m *Manager) calculateReallocationPlan(requestedCPUs []int, annotatedContainer *api.Container, alloc Allocator) ([]ReallocationPlan, *api.ContainerAdjustment, error) {
	// Find conflicting integer containers from in-memory state (already synchronized)
	m.mu.RLock()
	// Net pool cost of this annotation: CPUs not already annotated. CPUs taken
	// over from integer containers still cost the pool, because those
	// containers get relocated onto previously-free CPUs.
	newlyReserved := 0
	for _, cpu := range requestedCPUs {
		if m.annotRef[cpu] == 0 {
			newlyReserved++
		}
	}
	floorErr := m.ensureSharedFloorLocked(alloc, newlyReserved)
	conflictingContainers := make(map[string]*ContainerInfo)
	for _, cpu := range requestedCPUs {
		if containerID, exists := m.intOwner[cpu]; exists {
			if container := m.byCID[containerID]; container != nil && container.Mode == ModeInteger {
				conflictingContainers[containerID] = container
				wlog.Debugf("Found conflicting integer container %s on CPU %d", safeShortID(containerID), cpu)
			}
		}
	}
	m.mu.RUnlock()
	if floorErr != nil {
		return nil, nil, floorErr
	}

	if len(conflictingContainers) == 0 {
		// No conflicts found - this means the CPUs are available for direct allocation
		wlog.Debugf("No conflicting containers found for requested CPUs %v - direct allocation possible", requestedCPUs)

		// Create adjustment for direct allocation
		adjustment := &api.ContainerAdjustment{
			Linux: &api.LinuxContainerAdjustment{
				Resources: &api.LinuxResources{
					Cpu: &api.LinuxCPU{
						Cpus: numa.FormatCPUList(requestedCPUs),
					},
				},
			},
		}

		// Return empty reallocation plan and valid adjustment
		return []ReallocationPlan{}, adjustment, nil
	}

	wlog.Debugf("Found %d conflicting containers for reallocation", len(conflictingContainers))

	// Plan reallocation for each conflicting container
	var plans []ReallocationPlan
	allReserved := m.getReservedCPUsUnsafe()

	for containerID, container := range conflictingContainers {
		newCPUs, canReallocate := alloc.CanReallocateInteger(container.CPUs, requestedCPUs, allReserved)
		if !canReallocate {
			return nil, nil, fmt.Errorf("cannot reallocate integer container %s", containerID)
		}

		plans = append(plans, ReallocationPlan{
			ContainerID: containerID,
			OldCPUs:     container.CPUs,
			NewCPUs:     newCPUs,
			MemNodes:    nil, // No NUMA binding for integer containers
		})

		// Update allReserved for next iteration
		allReserved = m.updateReservedSetForPlan(allReserved, container.CPUs, newCPUs)
	}

	// Create adjustment for the annotated container, including NUMA memory
	// binding — the reallocation path must match createAnnotatedAdjustment
	adjustment := &api.ContainerAdjustment{
		Linux: &api.LinuxContainerAdjustment{
			Resources: &api.LinuxResources{
				Cpu: &api.LinuxCPU{
					Cpus: formatCPUListCommaSeparated(requestedCPUs),
				},
			},
		},
	}
	if memNodes := alloc.GetMemNodesForCPUs(requestedCPUs); len(memNodes) > 0 {
		adjustment.Linux.Resources.Cpu.Mems = numa.FormatCPUList(memNodes)
	}
	if quota := m.annotatedQuota(annotatedContainer, len(requestedCPUs)); quota != nil {
		adjustment.Linux.Resources.Cpu.Quota = quota
	}

	return plans, adjustment, nil
}

// executeReallocationPlanAtomic applies the reallocation plan and records the new annotated container
func (m *Manager) executeReallocationPlanAtomic(plans []ReallocationPlan, annotatedContainer *api.Container, pod *api.PodSandbox, requestedCPUs []int) ([]*api.ContainerUpdate, error) {
	// Create container updates for reallocation
	var updates []*api.ContainerUpdate

	for _, plan := range plans {
		update := &api.ContainerUpdate{
			ContainerId: plan.ContainerID,
			Linux: &api.LinuxContainerUpdate{
				Resources: &api.LinuxResources{
					Cpu: &api.LinuxCPU{
						Cpus: numa.FormatCPUList(plan.NewCPUs),
					},
				},
			},
		}
		updates = append(updates, update)
	}

	// Apply state changes atomically
	m.mu.Lock()

	// Remove old integer container assignments
	for _, plan := range plans {
		for _, cpu := range plan.OldCPUs {
			if m.intOwner[cpu] == plan.ContainerID {
				delete(m.intOwner, cpu)
			}
		}
	}

	// Add new integer container assignments
	for _, plan := range plans {
		container := m.byCID[plan.ContainerID]
		if container != nil {
			container.CPUs = plan.NewCPUs
			for _, cpu := range plan.NewCPUs {
				m.intOwner[cpu] = plan.ContainerID
			}
		}
	}

	// Record the annotated container, pending runtime confirmation
	m.recordAnnotatedContainerUnsafe(annotatedContainer, pod, requestedCPUs)
	m.markPendingLocked(annotatedContainer.Id)

	m.mu.Unlock()

	return updates, nil
}

// StatelessUpdateContainer handles UpdateContainer calls with global locking
// This prevents race conditions with unsolicited UpdateContainer calls
// integerMems returns the cpuset.mems value for an integer allocation when
// --bind-integer-numa is on and the CPUs sit on a single NUMA node; empty
// string otherwise (no binding).
// Lock-free flag read; safe to call with or without m.mu held.
func (m *Manager) integerMems(alloc Allocator, cpus []int) string {
	if !m.bindIntegerNUMA {
		return ""
	}
	if memNodes := alloc.GetMemNodesForCPUs(cpus); len(memNodes) == 1 {
		return numa.FormatCPUList(memNodes)
	}
	return ""
}

// ResizeContainer handles an in-place pod resize (InPlacePodVerticalScaling)
// for a managed container. The kubelet adjusts CFS quota itself; our job is
// to keep the cpuset consistent with the container's NEW resources:
//
//   - annotated: pinning follows the annotation, not resources — re-assert.
//   - integer -> integer: grow allocates additional exclusive CPUs (floor
//     enforced, shared pool squeezed), shrink releases the excess back.
//   - integer -> shared (limits became fractional): release all exclusive
//     CPUs and move the container onto the shared pool.
//   - shared -> integer: allocate exclusive CPUs like a fresh integer create.
//   - shared -> shared: re-assert the pool.
//
// Returns the update for the resized container first, followed by best-effort
// shared-pool updates for other containers when the reserved set changed.
func (m *Manager) ResizeContainer(pod *api.PodSandbox, container *api.Container, newResources *api.LinuxResources, alloc Allocator, forbidden []int) ([]*api.ContainerUpdate, error) {
	m.waitForSynchronization()

	m.allocationMu.Lock()
	defer m.allocationMu.Unlock()

	m.mu.Lock()
	defer m.mu.Unlock()

	info := m.byCID[container.Id]
	if info == nil {
		wlog.Debugf("ResizeContainer: container %s not managed", safeShortID(container.Id))
		return nil, nil
	}

	// Classify against the NEW resources
	effective := &api.Container{Linux: &api.LinuxContainer{Resources: newResources}}
	newMode := ModeShared
	if pod.Annotations != nil {
		if _, ok := pod.Annotations[WekaAnnotation]; ok {
			newMode = ModeAnnotated
		}
	}
	if newMode != ModeAnnotated && containerutil.HasIntegerSemantics(effective) {
		newMode = ModeInteger
	}

	selfUpdate := func(cpus []int, mode string) *api.ContainerUpdate {
		u := &api.ContainerUpdate{
			ContainerId: container.Id,
			Linux: &api.LinuxContainerUpdate{
				Resources: &api.LinuxResources{
					Cpu: &api.LinuxCPU{
						Cpus: m.formatCPUListForMode(cpus, mode),
					},
				},
			},
		}
		if mode == ModeInteger {
			if mems := m.integerMems(alloc, cpus); mems != "" {
				u.Linux.Resources.Cpu.Mems = mems
			}
		}
		return u
	}

	releaseIntegerCPUsLocked := func() {
		for _, cpu := range info.CPUs {
			if m.intOwner[cpu] == container.Id {
				delete(m.intOwner, cpu)
			}
		}
	}

	switch {
	case info.Mode == ModeAnnotated || newMode == ModeAnnotated:
		// Pinning follows the annotation; the resize only moves quota
		wlog.Debugf("ResizeContainer: annotated container %s keeps pinned CPUs %v", safeShortID(container.Id), info.CPUs)
		return []*api.ContainerUpdate{selfUpdate(info.CPUs, info.Mode)}, nil

	case info.Mode == ModeInteger && newMode == ModeInteger:
		newCount := containerutil.IntegerCPUCount(effective)
		cur := len(info.CPUs)
		switch {
		case newCount == cur:
			return []*api.ContainerUpdate{selfUpdate(info.CPUs, info.Mode)}, nil
		case newCount > cur:
			delta := newCount - cur
			if err := m.ensureSharedFloorLocked(alloc, delta); err != nil {
				return nil, fmt.Errorf("resize of %s to %d CPUs rejected: %w", safeShortID(container.Id), newCount, err)
			}
			reserved := append(m.getReservedCPUsUnsafe(), forbidden...)
			extra, err := alloc.AllocateExclusiveCPUs(delta, reserved)
			if err != nil {
				return nil, fmt.Errorf("resize of %s to %d CPUs failed: %w", safeShortID(container.Id), newCount, err)
			}
			info.CPUs = append(info.CPUs, extra...)
			for _, cpu := range extra {
				m.intOwner[cpu] = container.Id
			}
			wlog.Infof("Resized integer container %s: %d -> %d exclusive CPUs (added %v)", safeShortID(container.Id), cur, newCount, extra)
			updates := []*api.ContainerUpdate{selfUpdate(info.CPUs, info.Mode)}
			return append(updates, m.buildSharedPoolUpdatesLocked(alloc)...), nil
		default: // shrink
			sort.Ints(info.CPUs)
			keep, release := info.CPUs[:newCount], info.CPUs[newCount:]
			for _, cpu := range release {
				if m.intOwner[cpu] == container.Id {
					delete(m.intOwner, cpu)
				}
			}
			info.CPUs = keep
			wlog.Infof("Resized integer container %s: %d -> %d exclusive CPUs (released %v)", safeShortID(container.Id), cur, newCount, release)
			updates := []*api.ContainerUpdate{selfUpdate(info.CPUs, info.Mode)}
			return append(updates, m.buildSharedPoolUpdatesLocked(alloc)...), nil
		}

	case info.Mode == ModeInteger && newMode == ModeShared:
		releaseIntegerCPUsLocked()
		pool := subtractCPUs(m.computeSharedPool(alloc.GetOnlineCPUs()), forbidden)
		if len(pool) == 0 {
			return nil, fmt.Errorf("resize of %s to shared rejected: shared pool is empty", safeShortID(container.Id))
		}
		info.Mode = ModeShared
		info.CPUs = pool
		info.Forbidden = forbidden
		wlog.Infof("Resized container %s: integer -> shared (pool %v)", safeShortID(container.Id), pool)
		updates := []*api.ContainerUpdate{selfUpdate(info.CPUs, info.Mode)}
		return append(updates, m.buildSharedPoolUpdatesLocked(alloc)...), nil

	case info.Mode == ModeShared && newMode == ModeInteger:
		count := containerutil.IntegerCPUCount(effective)
		if err := m.ensureSharedFloorLocked(alloc, count); err != nil {
			return nil, fmt.Errorf("resize of %s to %d exclusive CPUs rejected: %w", safeShortID(container.Id), count, err)
		}
		reserved := append(m.getReservedCPUsUnsafe(), forbidden...)
		cpus, err := alloc.AllocateExclusiveCPUs(count, reserved)
		if err != nil {
			return nil, fmt.Errorf("resize of %s to %d exclusive CPUs failed: %w", safeShortID(container.Id), count, err)
		}
		info.Mode = ModeInteger
		info.CPUs = cpus
		info.Forbidden = nil
		for _, cpu := range cpus {
			m.intOwner[cpu] = container.Id
		}
		wlog.Infof("Resized container %s: shared -> integer (%v)", safeShortID(container.Id), cpus)
		updates := []*api.ContainerUpdate{selfUpdate(info.CPUs, info.Mode)}
		return append(updates, m.buildSharedPoolUpdatesLocked(alloc)...), nil

	default: // shared -> shared
		pool := subtractCPUs(m.computeSharedPool(alloc.GetOnlineCPUs()), info.Forbidden)
		if len(pool) > 0 {
			info.CPUs = pool
		}
		return []*api.ContainerUpdate{selfUpdate(info.CPUs, info.Mode)}, nil
	}
}

// formatCPUListForMode formats CPU list appropriately for the container mode
func (m *Manager) formatCPUListForMode(cpus []int, mode string) string {
	if len(cpus) == 0 {
		return ""
	}

	// Use comma-separated format for annotated containers for better NRI compatibility
	if mode == ModeAnnotated {
		return formatCPUListCommaSeparated(cpus)
	}

	// Use standard format for other containers
	return numa.FormatCPUList(cpus)
}

func (m *Manager) getReservedCPUsUnsafe() []int {
	reserved := make(map[int]struct{})

	// Add annotated CPUs
	for cpu := range m.annotRef {
		reserved[cpu] = struct{}{}
	}

	// Add integer CPUs
	for cpu := range m.intOwner {
		reserved[cpu] = struct{}{}
	}

	var result []int
	for cpu := range reserved {
		result = append(result, cpu)
	}

	return result
}

func (m *Manager) computeSharedPool(onlineCPUs []int) []int {
	reserved := make(map[int]struct{})

	// Add annotated CPUs
	for cpu := range m.annotRef {
		reserved[cpu] = struct{}{}
	}

	// Add integer CPUs
	for cpu := range m.intOwner {
		reserved[cpu] = struct{}{}
	}

	var sharedPool []int
	for _, cpu := range onlineCPUs {
		if _, isReserved := reserved[cpu]; !isReserved {
			sharedPool = append(sharedPool, cpu)
		}
	}

	return sharedPool
}

func (m *Manager) findPod(pods []*api.PodSandbox, sandboxID string) *api.PodSandbox {
	for _, pod := range pods {
		if pod.Id == sandboxID {
			return pod
		}
	}
	return nil
}

func (m *Manager) determineContainerMode(pod *api.PodSandbox, container *api.Container) string {
	// Check for annotation first
	if pod.Annotations != nil {
		if _, hasAnnotation := pod.Annotations[WekaAnnotation]; hasAnnotation {
			return "annotated"
		}
	}

	// Check for integer semantics
	if containerutil.HasIntegerSemantics(container) {
		return "integer"
	}

	return "shared"
}

func (m *Manager) IsReserved(cpu int) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	_, isAnnotated := m.annotRef[cpu]
	_, isInteger := m.intOwner[cpu]

	return isAnnotated || isInteger
}

func (m *Manager) IsExclusive(cpu int) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	_, isInteger := m.intOwner[cpu]
	return isInteger
}

func (m *Manager) RecordIntegerContainer(container *api.Container, pod *api.PodSandbox, adjustment *api.ContainerAdjustment) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if adjustment.Linux == nil || adjustment.Linux.Resources == nil || adjustment.Linux.Resources.Cpu == nil {
		return fmt.Errorf("invalid adjustment for integer container")
	}

	cpuList := adjustment.Linux.Resources.Cpu.Cpus
	if cpuList == "" {
		return fmt.Errorf("no CPU list in adjustment")
	}

	cpus, err := numa.ParseCPUList(cpuList)
	if err != nil {
		return fmt.Errorf("error parsing CPU list for container %s: %w", container.Id, err)
	}

	// CRITICAL FIX: Atomic conflict detection and rejection
	// Check for CPU conflicts BEFORE recording and REJECT conflicting allocations
	var conflicts []int
	var conflictOwners []string

	for _, cpu := range cpus {
		if existingOwner := m.intOwner[cpu]; existingOwner != "" {
			conflicts = append(conflicts, cpu)
			conflictOwners = append(conflictOwners, safeShortID(existingOwner))
			wlog.Errorf("CPU %d ownership conflict - new container %s conflicts with existing %s",
				cpu, safeShortID(container.Id), safeShortID(existingOwner))
		}
	}

	// REJECT allocation if any conflicts detected
	if len(conflicts) > 0 {
		return fmt.Errorf("CPU exclusivity violation: container %s attempted to use CPUs %v already owned by containers %v - allocation rejected",
			safeShortID(container.Id), conflicts, conflictOwners)
	}

	// ENHANCED DEBUG LOG FOR RECORDING
	wlog.Debugf("Recording integer container %s with CPUs %v (before: intOwner=%d entries)",
		safeShortID(container.Id), cpus, len(m.intOwner))

	// Create container info
	info := &ContainerInfo{
		ID:        container.Id,
		Mode:      ModeInteger,
		CPUs:      cpus,
		PodID:     container.PodSandboxId,
		PodUID:    pod.Uid,
		CreatedAt: time.Now(),
	}

	m.byCID[container.Id] = info

	// Update integer ownership map (now safe since conflicts were checked)
	for _, cpu := range cpus {
		m.intOwner[cpu] = container.Id
		wlog.Debugf("Assigned CPU %d to integer container %s", cpu, safeShortID(container.Id))
	}

	wlog.Debugf("Recorded integer container %s with CPUs %v (after: intOwner=%d entries)",
		safeShortID(container.Id), cpus, len(m.intOwner))

	// CRITICAL FIX: Validate state consistency after recording
	m.validateStateConsistency()

	return nil
}

// validateStateConsistency detects and reports state corruption issues
func (m *Manager) validateStateConsistency() {
	// Check for orphaned intOwner entries
	orphanedOwners := 0
	orphanedCPUs := make([]int, 0)
	for cpu, containerID := range m.intOwner {
		if info := m.byCID[containerID]; info == nil {
			wlog.Warnf("State corruption - CPU %d owned by missing container %s",
				cpu, safeShortID(containerID))
			orphanedOwners++
			orphanedCPUs = append(orphanedCPUs, cpu)
		} else if info.Mode != ModeInteger {
			wlog.Warnf("State corruption - CPU %d owned by non-integer container %s (mode=%s)",
				cpu, safeShortID(containerID), info.Mode)
		}
	}

	// Check for CPU ownership conflicts within integer containers
	cpuOwnershipCount := make(map[int]int)
	for _, info := range m.byCID {
		if info.Mode == ModeInteger {
			for _, cpu := range info.CPUs {
				cpuOwnershipCount[cpu]++
				if cpuOwnershipCount[cpu] > 1 {
					wlog.Errorf("State corruption - CPU %d assigned to multiple integer containers (conflict detected)", cpu)
				}
			}
		}
	}

	// Check for orphaned annotRef entries
	orphanedAnnotations := 0
	for cpu, count := range m.annotRef {
		hasAnnotatedOwner := false
		for _, info := range m.byCID {
			if info.Mode == ModeAnnotated {
				for _, infoCPU := range info.CPUs {
					if infoCPU == cpu {
						hasAnnotatedOwner = true
						break
					}
				}
			}
		}
		if !hasAnnotatedOwner {
			wlog.Warnf("State corruption - CPU %d has annotation count %d but no annotated container",
				cpu, count)
			orphanedAnnotations++
		}
	}

	if orphanedOwners > 0 || orphanedAnnotations > 0 {
		wlog.Errorf("State corruption detected - %d orphaned owners, %d orphaned annotations",
			orphanedOwners, orphanedAnnotations)
	}
}
