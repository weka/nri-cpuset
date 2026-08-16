package e2e

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Regression tests for container lifecycle handling: CPU release on stop (not
// just remove), forbidden-CPU persistence across shared pool updates, init
// container release, and plugin-outage repair. These cover fixes that
// previously had only unit-level coverage.
var _ = Describe("Container Lifecycle E2E", Label("e2e", "parallel"), func() {
	Context("When containers stop, restart, and recover", func() {
		AfterEach(func() {
			cleanupAllPodsConditional()
		})

		It("should release exclusive CPUs when a container stops so its restart can reallocate", func() {
			By("Sizing an integer pod to more than half the node's CPUs")
			node, err := kubeClient.CoreV1().Nodes().Get(ctx, currentTestNode, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			nodeAlloc := node.Status.Allocatable.Cpu().Value()
			if nodeAlloc < 6 {
				Skip(fmt.Sprintf("Node %s has too few CPUs (%d) for the restart test", currentTestNode, nodeAlloc))
			}
			// More than half the node: if the stopped container's CPUs leaked,
			// the restarted container could not possibly be allocated
			cpus := nodeAlloc/2 + 1

			resources := &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    *resource.NewQuantity(cpus, resource.DecimalSI),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			}

			pod := createTestPod("restart-integer", nil, resources)
			// Exit after a few seconds so kubelet starts a NEW container (new
			// ID, same pod) — the exited one is retained for GC, so only the
			// StopContainer release path can free its CPUs
			pod.Spec.RestartPolicy = corev1.RestartPolicyAlways
			pod.Spec.Containers[0].Command = []string{"sh", "-c", "sleep 8; exit 1"}

			createdPod, err := kubeClient.CoreV1().Pods(testNamespace).Create(ctx, pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Waiting for the container to crash and its replacement to run")
			Eventually(func() bool {
				updated, err := kubeClient.CoreV1().Pods(testNamespace).Get(ctx, createdPod.Name, metav1.GetOptions{})
				if err != nil || len(updated.Status.ContainerStatuses) == 0 {
					return false
				}
				cs := updated.Status.ContainerStatuses[0]
				return cs.RestartCount >= 1 && cs.State.Running != nil
			}, 3*time.Minute, interval).Should(BeTrue(),
				"Restarted container must reach Running — a CPU leak from the stopped container would make its allocation impossible")

			By("Verifying the restarted container holds a full exclusive allocation")
			Eventually(func() bool {
				assigned, err := podCPUList(createdPod.Name)
				return err == nil && len(assigned) == int(cpus)
			}, timeout, interval).Should(BeTrue(),
				fmt.Sprintf("Restarted container should hold exactly %d exclusive CPUs", cpus))
		})

		It("should keep honoring forbid-core-ids across shared pool updates", func() {
			By("Creating a shared pod with forbidden CPUs 0-1")
			sharedPod := createTestPod("forbid-persist-shared", map[string]string{
				"weka.io/forbid-core-ids": "0-1",
			}, nil)
			createdShared, err := kubeClient.CoreV1().Pods(testNamespace).Create(ctx, sharedPod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			waitForPodRunning(createdShared.Name)

			forbiddenFree := func() bool {
				cpus, err := podCPUList(createdShared.Name)
				return err == nil && len(cpus) > 0 && disjointCPUs(cpus, []int{0, 1})
			}

			By("Verifying the initial assignment excludes the forbidden CPUs")
			Eventually(forbiddenFree, timeout, interval).Should(BeTrue())

			By("Creating and removing an integer pod to force shared pool updates")
			resources := &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			}
			integerPod := createTestPod("forbid-persist-integer", nil, resources)
			createdInteger, err := kubeClient.CoreV1().Pods(testNamespace).Create(ctx, integerPod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			waitForPodRunning(createdInteger.Name)

			By("Verifying forbidden CPUs stay excluded after the pool shrank")
			Consistently(forbiddenFree, "20s", "5s").Should(BeTrue(),
				"Shared pod must not regain forbidden CPUs when the pool is recomputed on allocation")

			err = kubeClient.CoreV1().Pods(testNamespace).Delete(ctx, createdInteger.Name, metav1.DeleteOptions{})
			Expect(err).ToNot(HaveOccurred())

			By("Verifying forbidden CPUs stay excluded after the pool expanded")
			Consistently(forbiddenFree, "30s", "5s").Should(BeTrue(),
				"Shared pod must not regain forbidden CPUs when the pool expands on removal")
		})

		It("should release an integer init container's CPUs once it completes", func() {
			By("Sizing the init container to a third of the node")
			node, err := kubeClient.CoreV1().Nodes().Get(ctx, currentTestNode, metav1.GetOptions{})
			Expect(err).ToNot(HaveOccurred())
			nodeAlloc := node.Status.Allocatable.Cpu().Value()
			if nodeAlloc < 9 {
				Skip(fmt.Sprintf("Node %s has too few CPUs (%d) for the init container test", currentTestNode, nodeAlloc))
			}
			initCPUs := nodeAlloc / 3

			By("Creating a pod with an integer init container and a shared main container")
			pod := createTestPod("init-integer", nil, nil)
			pod.Spec.InitContainers = []corev1.Container{{
				Name:    "init",
				Image:   "busybox:1.35",
				Command: []string{"sh", "-c", "sleep 3"},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    *resource.NewQuantity(initCPUs, resource.DecimalSI),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    *resource.NewQuantity(initCPUs, resource.DecimalSI),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			}}
			createdPod, err := kubeClient.CoreV1().Pods(testNamespace).Create(ctx, pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			waitForPodRunning(createdPod.Name)

			By("Verifying the init container's CPUs returned to the shared pool")
			// Scheduler-independent probe: the pod's own MAIN container is
			// shared, so once the init container exits and its exclusive
			// CPUs are released, the main container's cpuset must cover the
			// full node again. A leak would leave it at nodeAlloc - initCPUs.
			// (A second pod would not work here: kubelet accounts the pod's
			// effective request as max(init, mains) for its lifetime, so a
			// large follow-up pod is unschedulable regardless of the plugin.)
			nodeCapacity := node.Status.Capacity.Cpu().Value()
			Eventually(func() bool {
				assigned, err := podCPUList(createdPod.Name)
				return err == nil && len(assigned) == int(nodeCapacity)
			}, timeout, interval).Should(BeTrue(),
				fmt.Sprintf("Main shared container should regain all %d CPUs after the init container released its %d exclusive CPUs", nodeCapacity, initCPUs))
		})

		It("should re-pin integer containers on in-place pod resize", func() {
			By("Creating a 2-CPU integer pod")
			makeResources := func(cpus string) *corev1.ResourceRequirements {
				return &corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse(cpus),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse(cpus),
						corev1.ResourceMemory: resource.MustParse("256Mi"),
					},
				}
			}
			pod := createTestPod("resize-integer", nil, makeResources("2"))
			createdPod, err := kubeClient.CoreV1().Pods(testNamespace).Create(ctx, pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			waitForPodRunning(createdPod.Name)

			Eventually(func() int {
				cpus, err := podCPUList(createdPod.Name)
				if err != nil {
					return -1
				}
				return len(cpus)
			}, timeout, interval).Should(Equal(2), "Initial exclusive allocation should be 2 CPUs")

			By("Resizing the pod in place to 4 CPUs")
			patch := []byte(`{"spec":{"containers":[{"name":"test-container","resources":{"requests":{"cpu":"4","memory":"256Mi"},"limits":{"cpu":"4","memory":"256Mi"}}}]}}`)
			_, err = kubeClient.CoreV1().Pods(testNamespace).Patch(ctx, createdPod.Name,
				types.StrategicMergePatchType, patch, metav1.PatchOptions{}, "resize")
			if err != nil {
				Skip(fmt.Sprintf("Cluster does not support the resize subresource: %v", err))
			}

			By("Verifying the cpuset grows to 4 exclusive CPUs")
			Eventually(func() int {
				cpus, err := podCPUList(createdPod.Name)
				if err != nil {
					return -1
				}
				return len(cpus)
			}, timeout, interval).Should(Equal(4), "Resize must grow the exclusive cpuset, not just the CFS quota")

			By("Resizing back down to 2 CPUs")
			patch = []byte(`{"spec":{"containers":[{"name":"test-container","resources":{"requests":{"cpu":"2","memory":"256Mi"},"limits":{"cpu":"2","memory":"256Mi"}}}]}}`)
			_, err = kubeClient.CoreV1().Pods(testNamespace).Patch(ctx, createdPod.Name,
				types.StrategicMergePatchType, patch, metav1.PatchOptions{}, "resize")
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() int {
				cpus, err := podCPUList(createdPod.Name)
				if err != nil {
					return -1
				}
				return len(cpus)
			}, timeout, interval).Should(Equal(2), "Shrink must release the excess exclusive CPUs")
		})

		It("should repair containers created while the plugin was down", func() {
			By("Finding the plugin pod on the test node")
			pluginPods, err := kubeClient.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{
				LabelSelector: "app=weka-nri-cpuset",
			})
			Expect(err).ToNot(HaveOccurred())
			var pluginPodName string
			for _, p := range pluginPods.Items {
				if p.Spec.NodeName == currentTestNode {
					pluginPodName = p.Name
					break
				}
			}
			if pluginPodName == "" {
				Skip(fmt.Sprintf("No plugin pod found on node %s (raw-manifest deployment expected)", currentTestNode))
			}

			By("Killing the plugin process and immediately creating an integer pod")
			// hostPID: PID 1 in the plugin container is the HOST's init —
			// signal the plugin by name, never PID 1
			err = execInPluginPod(pluginPodName, []string{"sh", "-c", "kill -QUIT $(pgrep -o weka-cpuset)"})
			Expect(err).ToNot(HaveOccurred())

			resources := &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			}
			pod := createTestPod("outage-integer", nil, resources)
			createdPod, err := kubeClient.CoreV1().Pods(testNamespace).Create(ctx, pod, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			waitForPodRunning(createdPod.Name)

			By("Verifying the pod ends up with a proper exclusive allocation (repaired if it started unpinned)")
			// Whether the pod hit the outage window (starts unpinned, then
			// Synchronize repairs it) or the plugin recovered first (pinned
			// at creation), the end state must be exactly 2 exclusive CPUs.
			Eventually(func() bool {
				assigned, err := podCPUList(createdPod.Name)
				return err == nil && len(assigned) == 2
			}, 3*time.Minute, interval).Should(BeTrue(),
				"Integer pod created around a plugin outage must end up pinned to exactly its requested CPUs")

			By("Waiting for the plugin pod to be Ready again before releasing the node")
			Eventually(func() bool {
				p, err := kubeClient.CoreV1().Pods("kube-system").Get(ctx, pluginPodName, metav1.GetOptions{})
				if err != nil {
					return false
				}
				for _, cond := range p.Status.Conditions {
					if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue {
						return true
					}
				}
				return false
			}, 2*time.Minute, interval).Should(BeTrue(), "Plugin pod should recover after the induced restart")
		})
	})
})

var _ = Describe("Node Reboot Recovery", Label("e2e", "parallel"), func() {
	// Placeholder documented intentionally: rebooting the node under a worker
	// requires docker access to the k3d node container and coordination with
	// the per-node namespace isolation; tracked as future work alongside
	// helm-chart-based install coverage.
	It("is covered manually via docker restart of k3d nodes for now", func() {
		if !strings.Contains(currentTestNode, "k3d") {
			Skip("node reboot scenario is exercised manually on k3d")
		}
		Skip("node reboot scenario is exercised manually on k3d (docker restart <node>)")
	})
})
