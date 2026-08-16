package state

import (
	"github.com/containerd/nri/pkg/api"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/weka/nri-cpuset/pkg/numa"
)

func makeSharedPodAndContainer(podID, ctrID string) (*api.PodSandbox, *api.Container) {
	pod := &api.PodSandbox{
		Id:        podID,
		Uid:       podID + "-uid",
		Name:      podID,
		Namespace: "test",
	}
	container := &api.Container{
		Id:           ctrID,
		PodSandboxId: podID,
		Name:         "shared",
	}
	return pod, container
}

func makeIntegerPodAndContainer(podID, ctrID string, cpuCount int64) (*api.PodSandbox, *api.Container) {
	pod := &api.PodSandbox{
		Id:        podID,
		Uid:       podID + "-uid",
		Name:      podID,
		Namespace: "test",
	}
	container := &api.Container{
		Id:           ctrID,
		PodSandboxId: podID,
		Name:         "integer",
		Linux: &api.LinuxContainer{
			Resources: &api.LinuxResources{
				Cpu: &api.LinuxCPU{
					Quota:  &api.OptionalInt64{Value: cpuCount * 100000},
					Period: &api.OptionalUInt64{Value: 100000},
					Shares: &api.OptionalUInt64{Value: uint64(cpuCount * 1024)},
				},
				Memory: &api.LinuxMemory{
					Limit: &api.OptionalInt64{Value: 1 << 30},
				},
			},
		},
	}
	return pod, container
}

func parseUpdateCPUs(update *api.ContainerUpdate) []int {
	cpus, err := numa.ParseCPUList(update.Linux.Resources.Cpu.Cpus)
	Expect(err).ToNot(HaveOccurred())
	return cpus
}

func findUpdateFor(updates []*api.ContainerUpdate, containerID string) *api.ContainerUpdate {
	for _, u := range updates {
		if u.ContainerId == containerID {
			return u
		}
	}
	return nil
}

var _ = Describe("Container lifecycle state handling", func() {
	var (
		manager *Manager
		alloc   *TestAllocator
	)

	BeforeEach(func() {
		manager = NewManager()
		alloc = newMockAllocator()
		_, err := manager.Synchronize([]*api.PodSandbox{}, []*api.Container{}, alloc)
		Expect(err).ToNot(HaveOccurred())
	})

	Describe("AllocateShared", func() {
		It("records the shared container so it is visible to later pool updates", func() {
			pod, ctr := makeSharedPodAndContainer("pod-s", "ctr-s")
			adjustment, err := manager.AllocateShared(pod, ctr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(adjustment.Linux.Resources.Cpu.Cpus).To(Equal(numa.FormatCPUList(alloc.GetOnlineCPUs())))

			info := manager.GetContainerInfo("ctr-s")
			Expect(info).ToNot(BeNil())
			Expect(info.Mode).To(Equal(ModeShared))
			Expect(info.CPUs).To(Equal(alloc.GetOnlineCPUs()))
		})

		It("excludes reserved and forbidden CPUs from the initial assignment", func() {
			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			_, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			intCPUs := manager.GetContainerInfo("ctr-i").CPUs
			Expect(intCPUs).To(HaveLen(2))

			pod, ctr := makeSharedPodAndContainer("pod-s", "ctr-s")
			forbidden := []int{7}
			adjustment, err := manager.AllocateShared(pod, ctr, alloc, forbidden)
			Expect(err).ToNot(HaveOccurred())

			cpus, err := numa.ParseCPUList(adjustment.Linux.Resources.Cpu.Cpus)
			Expect(err).ToNot(HaveOccurred())
			Expect(cpus).ToNot(ContainElements(intCPUs[0], intCPUs[1]))
			Expect(cpus).ToNot(ContainElement(7))

			info := manager.GetContainerInfo("ctr-s")
			Expect(info.Forbidden).To(Equal(forbidden))
		})
	})

	Describe("synchronous shared pool updates on exclusive allocation", func() {
		It("returns updates squeezing shared containers off newly allocated integer CPUs", func() {
			pod, ctr := makeSharedPodAndContainer("pod-s", "ctr-s")
			_, err := manager.AllocateShared(pod, ctr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			_, updates, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			intCPUs := manager.GetContainerInfo("ctr-i").CPUs

			sharedUpdate := findUpdateFor(updates, "ctr-s")
			Expect(sharedUpdate).ToNot(BeNil(), "AllocateInteger must return a pool update for the running shared container")
			cpus := parseUpdateCPUs(sharedUpdate)
			Expect(cpus).ToNot(BeEmpty())
			Expect(cpus).ToNot(ContainElements(intCPUs[0], intCPUs[1]))
		})

		It("returns updates squeezing shared containers off newly reserved annotated CPUs", func() {
			pod, ctr := makeSharedPodAndContainer("pod-s", "ctr-s")
			_, err := manager.AllocateShared(pod, ctr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			annotPod := &api.PodSandbox{
				Id:        "pod-a",
				Uid:       "pod-a-uid",
				Name:      "pod-a",
				Namespace: "test",
				Annotations: map[string]string{
					WekaAnnotation: "0,2",
				},
			}
			annotCtr := &api.Container{Id: "ctr-a", PodSandboxId: "pod-a", Name: "annot"}
			_, updates, err := manager.AllocateAnnotated(annotPod, annotCtr, alloc)
			Expect(err).ToNot(HaveOccurred())

			sharedUpdate := findUpdateFor(updates, "ctr-s")
			Expect(sharedUpdate).ToNot(BeNil(), "AllocateAnnotated must return a pool update for the running shared container")
			cpus := parseUpdateCPUs(sharedUpdate)
			Expect(cpus).ToNot(ContainElements(0, 2))
		})

		It("keeps honoring per-pod forbidden CPUs on every pool update", func() {
			pod, ctr := makeSharedPodAndContainer("pod-s", "ctr-s")
			forbidden := []int{5}
			_, err := manager.AllocateShared(pod, ctr, alloc, forbidden)
			Expect(err).ToNot(HaveOccurred())

			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			_, updates, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			intCPUs := manager.GetContainerInfo("ctr-i").CPUs

			sharedUpdate := findUpdateFor(updates, "ctr-s")
			Expect(sharedUpdate).ToNot(BeNil())
			cpus := parseUpdateCPUs(sharedUpdate)
			Expect(cpus).ToNot(ContainElement(5), "forbidden CPU must stay excluded after pool updates")
			Expect(cpus).ToNot(ContainElements(intCPUs[0], intCPUs[1]))
		})
	})

	Describe("NUMA memory binding through reallocation", func() {
		It("sets memory nodes on the annotated adjustment when conflicts force reallocation", func() {
			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			_, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			intCPUs := manager.GetContainerInfo("ctr-i").CPUs

			annotPod := &api.PodSandbox{
				Id:        "pod-a",
				Uid:       "pod-a-uid",
				Name:      "pod-a",
				Namespace: "test",
				Annotations: map[string]string{
					// Conflict with the integer container's first CPU
					WekaAnnotation: numa.FormatCPUList([]int{intCPUs[0], 7}),
				},
			}
			annotCtr := &api.Container{Id: "ctr-a", PodSandboxId: "pod-a", Name: "annot"}
			adjustment, _, err := manager.AllocateAnnotated(annotPod, annotCtr, alloc)
			Expect(err).ToNot(HaveOccurred())
			Expect(adjustment.Linux.Resources.Cpu.Mems).ToNot(BeEmpty(),
				"reallocation-path adjustment must carry NUMA memory binding like the direct path")
		})
	})

	Describe("release on stop/remove", func() {
		It("frees integer CPUs on stop, expands the shared pool, and makes the later remove a no-op", func() {
			pod, ctr := makeSharedPodAndContainer("pod-s", "ctr-s")
			_, err := manager.AllocateShared(pod, ctr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			_, _, err = manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			intCPUs := manager.GetContainerInfo("ctr-i").CPUs
			Expect(manager.GetIntegerReservedCPUs()).To(HaveLen(2))

			// StopContainer path: synchronous release with pool updates
			updates, err := manager.ReleaseContainer("ctr-i", alloc)
			Expect(err).ToNot(HaveOccurred())
			Expect(manager.GetIntegerReservedCPUs()).To(BeEmpty())
			Expect(manager.GetContainerInfo("ctr-i")).To(BeNil())

			sharedUpdate := findUpdateFor(updates, "ctr-s")
			Expect(sharedUpdate).ToNot(BeNil(), "stop release must return an expansion update for shared containers")
			Expect(parseUpdateCPUs(sharedUpdate)).To(ContainElements(intCPUs[0], intCPUs[1]))

			// Subsequent RemoveContainer NRI event for the same ID must be a no-op
			removeUpdates, err := manager.RemoveContainer("ctr-i", alloc)
			Expect(err).ToNot(HaveOccurred())
			Expect(removeUpdates).To(BeEmpty())
		})

		It("allows a replacement container to reuse CPUs freed by a stopped predecessor", func() {
			intPod, intCtrA := makeIntegerPodAndContainer("pod-i", "ctr-a", 6)
			_, _, err := manager.AllocateInteger(intPod, intCtrA, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			// Without a release, a second 6-CPU allocation cannot fit in 8 CPUs
			_, err = manager.ReleaseContainer("ctr-a", alloc)
			Expect(err).ToNot(HaveOccurred())

			_, intCtrB := makeIntegerPodAndContainer("pod-i", "ctr-b", 6)
			_, _, err = manager.AllocateInteger(intPod, intCtrB, alloc, nil)
			Expect(err).ToNot(HaveOccurred(), "restarted container must reuse CPUs released on stop")
		})

		It("does not emit pool updates when releasing a shared container", func() {
			pod, ctr := makeSharedPodAndContainer("pod-s", "ctr-s")
			_, err := manager.AllocateShared(pod, ctr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			updates, err := manager.ReleaseContainer("ctr-s", alloc)
			Expect(err).ToNot(HaveOccurred())
			Expect(updates).To(BeEmpty())
			Expect(manager.GetContainerInfo("ctr-s")).To(BeNil())
		})
	})
})
