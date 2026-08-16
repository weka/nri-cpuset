package container

import (
	"github.com/containerd/nri/pkg/api"
	"github.com/weka/nri-cpuset/pkg/numa"
	"github.com/weka/nri-cpuset/pkg/wlog"
	"sort"
)

// HasIntegerSemantics determines if a container meets the criteria for integer pod classification.
// According to the PRD, integer pods must have:
// - CPU requests == CPU limits
// - Memory requests == Memory limits
// - CPU limits must be integer values
func HasIntegerSemantics(container *api.Container) bool {
	if container.Linux == nil || container.Linux.Resources == nil {
		return false
	}

	cpu := container.Linux.Resources.Cpu
	memory := container.Linux.Resources.Memory

	if cpu == nil || memory == nil {
		return false
	}

	// Check CPU quota and period are set for limits
	if cpu.Quota == nil || cpu.Period == nil || cpu.Quota.GetValue() <= 0 || cpu.Period.GetValue() <= 0 {
		return false
	}

	// Check memory limit is set
	if memory.Limit == nil || memory.Limit.GetValue() <= 0 {
		return false
	}

	// Check that limits.cpu is an integer
	quota := cpu.Quota.GetValue()
	period := int64(cpu.Period.GetValue())
	if quota%period != 0 {
		return false
	}

	cpuCores := quota / period
	if cpuCores <= 0 {
		return false
	}

	// CRITICAL: Check that requests == limits for both CPU and memory
	// This is required by the PRD for integer pod classification

	// Check CPU: requests == limits
	if cpu.Shares == nil {
		// If no shares (requests) are set but quota/period (limits) are set,
		// then requests != limits, so this is not an integer container
		return false
	}

	// Convert shares to CPU value: shares / 1024 should equal quota/period
	// Kubernetes uses 1024 shares per CPU core
	requestedCPUs := float64(cpu.Shares.GetValue()) / 1024.0
	limitCPUs := float64(quota) / float64(period)

	// Allow larger floating point tolerance for test environments and resource conversions
	// Kubernetes resource conversion can introduce small variations
	if abs(requestedCPUs-limitCPUs) > 0.01 {
		return false
	}

	// Check Memory: requests == limits
	// Note: Memory requests are not directly available in the NRI Container object
	// In practice, Kubernetes QoS class "Guaranteed" requires requests == limits
	// For now, we'll accept any memory configuration since we can't easily verify
	// the memory request from the NRI interface. The CPU check is the main criterion.

	return true
}

// DetermineContainerMode classifies a container as "annotated", "integer", or "shared"
func DetermineContainerMode(pod *api.PodSandbox, container *api.Container) string {
	// Check for annotation first
	if pod.Annotations != nil {
		if _, hasAnnotation := pod.Annotations["weka.io/cores-ids"]; hasAnnotation {
			return "annotated"
		}
	}

	// Check for integer semantics
	if HasIntegerSemantics(container) {
		return "integer"
	}

	return "shared"
}

// GetForbiddenCPUs parses and validates the weka.io/forbid-core-ids annotation
// Returns empty slice if annotation is not present or invalid
// IntegerCPUCount returns the whole-CPU limit of a container with integer
// semantics, or 0 when the container does not classify as integer.
func IntegerCPUCount(container *api.Container) int {
	if !HasIntegerSemantics(container) {
		return 0
	}
	cpu := container.Linux.Resources.Cpu
	return int(cpu.Quota.GetValue() / int64(cpu.Period.GetValue()))
}

func GetForbiddenCPUs(pod *api.PodSandbox) []int {
	if pod.Annotations == nil {
		return nil
	}

	var cpus []int

	// Check for weka.io/forbid-core-ids annotation
	forbidList, exists := pod.Annotations["weka.io/forbid-core-ids"]
	if exists && forbidList != "" {
		// Parse the CPU list - same format as cores-ids annotation
		forbiddenCPUs, err := numa.ParseCPUList(forbidList)
		if err != nil {
			// If parsing fails, continue (ignore invalid annotation)
			wlog.Warnf("Failed to parse forbid-core-ids annotation '%s': %v", forbidList, err)
		} else {
			cpus = append(cpus, forbiddenCPUs...)
		}
	}

	// Check for weka.io/cores-ids annotation (treat as forbidden for integer pods)
	coresList, exists := pod.Annotations["weka.io/cores-ids"]
	if exists && coresList != "" {
		// Parse the CPU list
		coresCPUs, err := numa.ParseCPUList(coresList)
		if err != nil {
			// If parsing fails, continue (ignore invalid annotation)
			wlog.Warnf("Failed to parse cores-ids annotation '%s': %v", coresList, err)
		} else {
			cpus = append(cpus, coresCPUs...)
		}
	}

	// Remove duplicates
	uniqueCPUs := make(map[int]struct{})
	for _, cpu := range cpus {
		uniqueCPUs[cpu] = struct{}{}
	}

	var result []int
	for cpu := range uniqueCPUs {
		result = append(result, cpu)
	}

	// Sort the result for consistent ordering
	sort.Ints(result)

	return result
}

// Helper function for floating point comparison
func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}
