package state

import (
	"time"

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

	Describe("shared pool floor", func() {
		It("rejects integer allocations that would leave the pool below the floor", func() {
			manager.SetMinSharedCPUs(1)

			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 8)
			_, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).To(HaveOccurred(), "reserving all 8 CPUs must breach the floor of 1")
			Expect(err.Error()).To(ContainSubstring("shared pool"))

			intPod2, intCtr2 := makeIntegerPodAndContainer("pod-i2", "ctr-i2", 7)
			_, _, err = manager.AllocateInteger(intPod2, intCtr2, alloc, nil)
			Expect(err).ToNot(HaveOccurred(), "reserving 7 of 8 CPUs leaves exactly the floor")
		})

		It("rejects annotated reservations that would leave the pool below the floor", func() {
			manager.SetMinSharedCPUs(7)

			annotPod := &api.PodSandbox{
				Id: "pod-a", Uid: "pod-a-uid", Name: "pod-a", Namespace: "test",
				Annotations: map[string]string{WekaAnnotation: "0,2"},
			}
			annotCtr := &api.Container{Id: "ctr-a", PodSandboxId: "pod-a", Name: "annot"}
			_, _, err := manager.AllocateAnnotated(annotPod, annotCtr, alloc)
			Expect(err).To(HaveOccurred(), "reserving 2 of 8 CPUs with floor 7 must be rejected")
			Expect(err.Error()).To(ContainSubstring("shared pool"))

			manager.SetMinSharedCPUs(6)
			_, _, err = manager.AllocateAnnotated(annotPod, annotCtr, alloc)
			Expect(err).ToNot(HaveOccurred(), "floor 6 leaves room for a 2-CPU reservation")
		})

		It("does not count re-annotating already-reserved CPUs against the floor", func() {
			manager.SetMinSharedCPUs(6)

			annotPod1 := &api.PodSandbox{
				Id: "pod-a1", Uid: "a1", Name: "pod-a1", Namespace: "test",
				Annotations: map[string]string{WekaAnnotation: "0,2"},
			}
			_, _, err := manager.AllocateAnnotated(annotPod1, &api.Container{Id: "ctr-a1", PodSandboxId: "pod-a1"}, alloc)
			Expect(err).ToNot(HaveOccurred())

			// Same CPUs again: refcounted, zero new reservation, must pass
			annotPod2 := &api.PodSandbox{
				Id: "pod-a2", Uid: "a2", Name: "pod-a2", Namespace: "test",
				Annotations: map[string]string{WekaAnnotation: "0,2"},
			}
			_, _, err = manager.AllocateAnnotated(annotPod2, &api.Container{Id: "ctr-a2", PodSandboxId: "pod-a2"}, alloc)
			Expect(err).ToNot(HaveOccurred(), "sharing already-annotated CPUs reserves nothing new")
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

	Describe("in-place pod resize", func() {
		makeResources := func(cpuCount int64) *api.LinuxResources {
			return &api.LinuxResources{
				Cpu: &api.LinuxCPU{
					Quota:  &api.OptionalInt64{Value: cpuCount * 100000},
					Period: &api.OptionalUInt64{Value: 100000},
					Shares: &api.OptionalUInt64{Value: uint64(cpuCount * 1024)},
				},
				Memory: &api.LinuxMemory{Limit: &api.OptionalInt64{Value: 1 << 30}},
			}
		}

		It("grows an integer container's exclusive set and squeezes the shared pool", func() {
			sharedPod, sharedCtr := makeSharedPodAndContainer("pod-s", "ctr-s")
			_, err := manager.AllocateShared(sharedPod, sharedCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			_, _, err = manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			updates, err := manager.ResizeContainer(intPod, intCtr, makeResources(4), alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(updates).ToNot(BeEmpty())
			Expect(parseUpdateCPUs(updates[0])).To(HaveLen(4), "self update must carry the grown cpuset")
			Expect(manager.GetIntegerReservedCPUs()).To(HaveLen(4))

			sharedUpdate := findUpdateFor(updates[1:], "ctr-s")
			Expect(sharedUpdate).ToNot(BeNil(), "growing must squeeze the shared pool")
			Expect(parseUpdateCPUs(sharedUpdate)).To(HaveLen(4), "8 online - 4 exclusive")
		})

		It("shrinks an integer container and returns CPUs to the pool", func() {
			sharedPod, sharedCtr := makeSharedPodAndContainer("pod-s", "ctr-s")
			_, err := manager.AllocateShared(sharedPod, sharedCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 4)
			_, _, err = manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			updates, err := manager.ResizeContainer(intPod, intCtr, makeResources(2), alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(parseUpdateCPUs(updates[0])).To(HaveLen(2))
			Expect(manager.GetIntegerReservedCPUs()).To(HaveLen(2))

			sharedUpdate := findUpdateFor(updates[1:], "ctr-s")
			Expect(sharedUpdate).ToNot(BeNil(), "shrinking must expand the shared pool")
			Expect(parseUpdateCPUs(sharedUpdate)).To(HaveLen(6), "8 online - 2 exclusive")
		})

		It("transitions integer to shared when limits become fractional", func() {
			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			_, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			fractional := &api.LinuxResources{
				Cpu: &api.LinuxCPU{
					Quota:  &api.OptionalInt64{Value: 250000}, // 2.5 CPUs
					Period: &api.OptionalUInt64{Value: 100000},
					Shares: &api.OptionalUInt64{Value: 2560},
				},
				Memory: &api.LinuxMemory{Limit: &api.OptionalInt64{Value: 1 << 30}},
			}
			updates, err := manager.ResizeContainer(intPod, intCtr, fractional, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(manager.GetIntegerReservedCPUs()).To(BeEmpty(), "exclusive CPUs must be released")
			Expect(parseUpdateCPUs(updates[0])).To(HaveLen(8), "container moves onto the full pool")
			Expect(manager.GetContainerInfo("ctr-i").Mode).To(Equal(ModeShared))
		})

		It("transitions shared to integer when limits become whole and guaranteed", func() {
			sharedPod, sharedCtr := makeSharedPodAndContainer("pod-s", "ctr-s")
			_, err := manager.AllocateShared(sharedPod, sharedCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			updates, err := manager.ResizeContainer(sharedPod, sharedCtr, makeResources(3), alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(parseUpdateCPUs(updates[0])).To(HaveLen(3))
			Expect(manager.GetIntegerReservedCPUs()).To(HaveLen(3))
			Expect(manager.GetContainerInfo("ctr-s").Mode).To(Equal(ModeInteger))
		})

		It("rejects a grow that would breach the shared pool floor", func() {
			manager.SetMinSharedCPUs(2)
			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 4)
			_, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())

			_, err = manager.ResizeContainer(intPod, intCtr, makeResources(7), alloc, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("shared pool"))
			Expect(manager.GetIntegerReservedCPUs()).To(HaveLen(4), "failed resize must not change state")
		})
	})

	Describe("opt-in behavior flags", func() {
		It("aligns annotated CFS quota with the cores-ids count when enabled", func() {
			manager.SetAlignAnnotatedQuota(true)
			annotPod := &api.PodSandbox{
				Id: "pod-a", Uid: "a", Name: "pod-a", Namespace: "test",
				Annotations: map[string]string{WekaAnnotation: "0,2"},
			}
			annotCtr := &api.Container{
				Id: "ctr-a", PodSandboxId: "pod-a",
				Linux: &api.LinuxContainer{Resources: &api.LinuxResources{
					Cpu: &api.LinuxCPU{Period: &api.OptionalUInt64{Value: 100000}},
				}},
			}
			adjustment, _, err := manager.AllocateAnnotated(annotPod, annotCtr, alloc)
			Expect(err).ToNot(HaveOccurred())
			Expect(adjustment.Linux.Resources.Cpu.Quota).ToNot(BeNil())
			Expect(adjustment.Linux.Resources.Cpu.Quota.GetValue()).To(Equal(int64(200000)),
				"2 pinned CPUs x 100000 period")
		})

		It("binds integer memory to the NUMA node when enabled and single-node", func() {
			manager.SetBindIntegerNUMA(true)
			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			adjustment, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(adjustment.Linux.Resources.Cpu.Mems).To(Equal("0"),
				"mock topology is single-node, so memory must be bound to node 0")
		})

		It("leaves integer memory unrestricted by default", func() {
			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 2)
			adjustment, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(adjustment.Linux.Resources.Cpu.Mems).To(BeEmpty())
		})
	})

	Describe("two-phase allocation commit", func() {
		It("releases an unconfirmed reservation after the confirmation window", func() {
			manager.pendingConfirmTimeout = 50 * time.Millisecond

			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 6)
			_, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(manager.GetIntegerReservedCPUs()).To(HaveLen(6))

			// No PostCreateContainer arrives (create failed after our
			// adjustment). Once expired, the next allocation reclaims the CPUs.
			time.Sleep(80 * time.Millisecond)

			intPod2, intCtr2 := makeIntegerPodAndContainer("pod-i2", "ctr-i2", 6)
			_, _, err = manager.AllocateInteger(intPod2, intCtr2, alloc, nil)
			Expect(err).ToNot(HaveOccurred(), "expired ghost reservation must not block a real allocation")
			Expect(manager.GetContainerInfo("ctr-i")).To(BeNil(), "unconfirmed container must be released")
			Expect(manager.GetIntegerReservedCPUs()).To(HaveLen(6))
		})

		It("keeps a confirmed reservation past the confirmation window", func() {
			manager.pendingConfirmTimeout = 50 * time.Millisecond

			intPod, intCtr := makeIntegerPodAndContainer("pod-i", "ctr-i", 6)
			_, _, err := manager.AllocateInteger(intPod, intCtr, alloc, nil)
			Expect(err).ToNot(HaveOccurred())
			manager.ConfirmContainer("ctr-i")

			time.Sleep(80 * time.Millisecond)

			// A second 6-CPU allocation cannot fit in 8 CPUs when the first is kept
			intPod2, intCtr2 := makeIntegerPodAndContainer("pod-i2", "ctr-i2", 6)
			_, _, err = manager.AllocateInteger(intPod2, intCtr2, alloc, nil)
			Expect(err).To(HaveOccurred(), "confirmed reservation must survive the window")
			Expect(manager.GetContainerInfo("ctr-i")).ToNot(BeNil())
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
