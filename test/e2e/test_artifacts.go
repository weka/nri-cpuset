package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	ginkgo "github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// TestArtifacts manages test execution artifacts and failure data collection
type TestArtifacts struct {
	ExecutionID   string
	BaseDir       string
	CurrentTest   string
	kubeClient    kubernetes.Interface
	testNamespace string
}

var globalArtifacts *TestArtifacts

// InitializeTestArtifacts creates the artifacts collection system
func InitializeTestArtifacts(client kubernetes.Interface, namespace string) *TestArtifacts {
	executionID := generateExecutionID()
	baseDir := filepath.Join(".test-reports", executionID)

	artifacts := &TestArtifacts{
		ExecutionID:   executionID,
		BaseDir:       baseDir,
		kubeClient:    client,
		testNamespace: namespace,
	}

	// Create base directory structure
	fmt.Printf("Creating artifacts base directory: %s\n", baseDir)
	artifacts.ensureDirectoryStructure()
	artifacts.writeExecutionSummary()
	fmt.Printf("Test artifacts system initialized successfully\n")

	globalArtifacts = artifacts
	return artifacts
}

// generateExecutionID creates a unique identifier for this test execution
func generateExecutionID() string {
	timestamp := time.Now().Format("20060102-150405")
	shortUUID := uuid.New().String()[:8]
	return fmt.Sprintf("%s-%s", timestamp, shortUUID)
}

// ensureDirectoryStructure creates the directory layout for artifacts
func (ta *TestArtifacts) ensureDirectoryStructure() {
	dirs := []string{
		ta.BaseDir,
		filepath.Join(ta.BaseDir, "failures"),
		filepath.Join(ta.BaseDir, "logs"),
		filepath.Join(ta.BaseDir, "pod-describes"),
		filepath.Join(ta.BaseDir, "plugin-logs"),
		filepath.Join(ta.BaseDir, "cluster-state"),
		filepath.Join(ta.BaseDir, "test-debug"),
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Printf("ERROR: Failed to create artifacts directory %s: %v\n", dir, err)
		}
	}
}

// writeExecutionSummary creates the main execution summary file
func (ta *TestArtifacts) writeExecutionSummary() {
	summary := fmt.Sprintf(`# Test Execution Summary

**Execution ID:** %s
**Started:** %s
**Test Namespace Pattern:** wekaplugin-e2e-w*
**Plugin:** weka-nri-cpuset

## Directory Structure

- **failures/**: Individual test failure reports with pod states and logs
- **logs/**: Raw log files from various sources (plugin, test output, etc.)
- **pod-describes/**: Detailed pod descriptions for failed tests
- **plugin-logs/**: Plugin daemon logs organized by node and time
- **cluster-state/**: Cluster-wide state snapshots during failures
- **test-debug/**: Custom debug output from tests

## Analysis Workflow

1. Check **execution-summary.md** (this file) for overview
2. Look at **test-failures-index.md** for list of failed tests
3. For each failure, examine **failures/[test-name]-[timestamp]/summary.md**
4. Review corresponding pod states in **pod-describes/**
5. Analyze plugin behavior in **plugin-logs/**

## Key Files for LLM Analysis

- **test-failures-index.md**: Quick overview of all failures
- **cluster-health-snapshot.md**: Overall cluster state
- Individual failure summaries in **failures/** subdirectories

Generated: %s
`, ta.ExecutionID, time.Now().Format(time.RFC3339), time.Now().Format(time.RFC3339))

	filePath := filepath.Join(ta.BaseDir, "execution-summary.md")
	if err := os.WriteFile(filePath, []byte(summary), 0o644); err != nil {
		fmt.Printf("ERROR: Failed to write execution summary to %s: %v\n", filePath, err)
	}
}

// CollectTestFailure gathers comprehensive failure data for a specific test
func (ta *TestArtifacts) CollectTestFailure(specReport ginkgo.SpecReport) {
	if !specReport.Failed() {
		return
	}

	testName := sanitizeTestName(specReport.FullText())
	timestamp := time.Now().Format("150405")
	failureDir := filepath.Join(ta.BaseDir, "failures", fmt.Sprintf("%s-%s", testName, timestamp))
	if err := os.MkdirAll(failureDir, 0o755); err != nil {
		fmt.Printf("ERROR: Failed to create failure directory %s: %v\n", failureDir, err)
		return
	}

	// Collect all failure data
	ta.writeFailureSummary(failureDir, specReport)
	ta.collectPodStates(failureDir)
	ta.collectPluginLogs(failureDir)
	ta.collectClusterSnapshot(failureDir)
	ta.collectStuckPodsAndDumps(failureDir)
	ta.updateFailureIndex(testName, timestamp, specReport)
}

// collectStuckPodsAndDumps detects pods wedged in Terminating or
// ContainerCreating — the signature of a frozen containerd NRI dispatch (an
// NRI plugin bug can deadlock ALL container lifecycle operations on a node).
// When stuck pods are found, it SIGQUITs the plugin pod on each affected node
// to capture a full goroutine dump in its logs. Note this restarts the plugin,
// which also tears down the NRI connection and un-wedges the node — that is
// the intended recovery, and the dump is preserved via the previous
// container's logs.
func (ta *TestArtifacts) collectStuckPodsAndDumps(failureDir string) {
	if ta.kubeClient == nil {
		return
	}
	ctx := context.Background()
	const stuckThreshold = 60 * time.Second

	pods, err := ta.kubeClient.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}

	var report strings.Builder
	report.WriteString("# Stuck Pod Analysis (frozen NRI dispatch detector)\n\n")
	stuckNodes := map[string]bool{}
	now := time.Now()

	for _, pod := range pods.Items {
		var reason string
		if pod.DeletionTimestamp != nil && now.Sub(pod.DeletionTimestamp.Time) > stuckThreshold {
			reason = fmt.Sprintf("Terminating for %s", now.Sub(pod.DeletionTimestamp.Time).Round(time.Second))
		} else if pod.Status.Phase == corev1.PodPending && now.Sub(pod.CreationTimestamp.Time) > stuckThreshold {
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.State.Waiting != nil && cs.State.Waiting.Reason == "ContainerCreating" {
					reason = fmt.Sprintf("ContainerCreating for %s", now.Sub(pod.CreationTimestamp.Time).Round(time.Second))
					break
				}
			}
		}
		if reason == "" {
			continue
		}
		report.WriteString(fmt.Sprintf("- **%s/%s** on node %s: %s\n", pod.Namespace, pod.Name, pod.Spec.NodeName, reason))
		if pod.Spec.NodeName != "" {
			stuckNodes[pod.Spec.NodeName] = true
		}
	}

	if len(stuckNodes) == 0 {
		report.WriteString("No pods stuck in Terminating/ContainerCreating beyond threshold.\n")
		_ = os.WriteFile(filepath.Join(failureDir, "stuck-pods.md"), []byte(report.String()), 0o644)
		return
	}

	report.WriteString("\n## Plugin goroutine dumps from affected nodes\n\n")
	report.WriteString("SIGQUIT sent to the plugin on each affected node: the Go runtime dumps all goroutine stacks and exits, which also tears down the NRI connection and un-wedges frozen containerd dispatch. Dumps below come from the terminated container's logs.\n\n")

	pluginPods, err := ta.kubeClient.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{
		LabelSelector: "app=weka-nri-cpuset",
	})
	if err == nil {
		for _, pod := range pluginPods.Items {
			if !stuckNodes[pod.Spec.NodeName] {
				continue
			}
			report.WriteString(fmt.Sprintf("### Node %s (plugin pod %s)\n\n", pod.Spec.NodeName, pod.Name))
			// The plugin runs with hostPID, so PID 1 is the HOST's init (on
			// k3s that is the k3s process itself!) — target the plugin
			// process by name, never PID 1.
			if err := execInPluginPod(pod.Name, []string{"sh", "-c", "kill -QUIT $(pgrep -o weka-cpuset)"}); err != nil {
				report.WriteString(fmt.Sprintf("Failed to send SIGQUIT: %v\n\n", err))
				continue
			}
			time.Sleep(3 * time.Second)
			dump, err := ta.kubeClient.CoreV1().Pods("kube-system").
				GetLogs(pod.Name, &corev1.PodLogOptions{Previous: true, TailLines: int64Ptr(4000)}).DoRaw(ctx)
			if err != nil {
				// Container may not have restarted yet; fall back to current stream
				dump, err = ta.kubeClient.CoreV1().Pods("kube-system").
					GetLogs(pod.Name, &corev1.PodLogOptions{TailLines: int64Ptr(4000)}).DoRaw(ctx)
			}
			if err != nil {
				report.WriteString(fmt.Sprintf("Failed to fetch goroutine dump logs: %v\n\n", err))
				continue
			}
			report.WriteString("```\n")
			report.Write(dump)
			report.WriteString("\n```\n\n")
		}
	}

	_ = os.WriteFile(filepath.Join(failureDir, "stuck-pods.md"), []byte(report.String()), 0o644)
	fmt.Printf("STUCK POD DETECTOR: found stuck pods on nodes %v — goroutine dumps in %s/stuck-pods.md\n",
		keys(stuckNodes), failureDir)
}

// execInPluginPod runs a command inside a plugin pod in kube-system.
func execInPluginPod(podName string, command []string) error {
	kubeconfigPath := os.Getenv("KUBECONFIG")
	if kubeconfigPath == "" {
		kubeconfigPath = os.ExpandEnv("$HOME/.kube/config")
	}
	cmdArgs := append([]string{"--kubeconfig", kubeconfigPath, "exec", "-n", "kube-system", podName, "--"}, command...)
	return exec.Command("kubectl", cmdArgs...).Run()
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// writeFailureSummary creates a comprehensive failure report
func (ta *TestArtifacts) writeFailureSummary(failureDir string, specReport ginkgo.SpecReport) {
	summary := fmt.Sprintf(`# Test Failure Report

**Test:** %s
**Execution ID:** %s
**Failed:** %s
**Duration:** %s

## Failure Details

**Location:** %s
**Message:**
%s

## Stack Trace
%s

## Artifacts Collected

- pod-states.md: All pod states across test namespaces
- plugin-logs.txt: Plugin daemon logs during test execution
- cluster-snapshot.md: Cluster-wide state at failure time
- test-debug-output.txt: Custom debug output from test

## Analysis Tips

1. Check pod-states.md for CreateContainerError or scheduling issues
2. Review plugin-logs.txt for reallocation or conflict resolution problems
3. Look for CPU/NUMA binding issues in plugin behavior
4. Check cluster-snapshot.md for resource exhaustion

`,
		specReport.FullText(),
		ta.ExecutionID,
		specReport.EndTime.Format(time.RFC3339),
		specReport.RunTime,
		specReport.Failure.Location.String(),
		specReport.Failure.Message,
		specReport.Failure.Location.FullStackTrace,
	)

	filePath := filepath.Join(failureDir, "summary.md")
	if err := os.WriteFile(filePath, []byte(summary), 0o644); err != nil {
		fmt.Printf("ERROR: Failed to write failure summary to %s: %v\n", filePath, err)
	}
}

// collectPodStates gathers pod information from all test namespaces
func (ta *TestArtifacts) collectPodStates(failureDir string) {
	ctx := context.Background()
	var output strings.Builder

	output.WriteString("# Pod States at Test Failure\n\n")

	// Safety check for nil kube client
	if ta.kubeClient == nil {
		output.WriteString("Error: kubeClient is nil - cannot collect pod states\n")
		filePath := filepath.Join(failureDir, "pod-states.md")
		if err := os.WriteFile(filePath, []byte(output.String()), 0o644); err != nil {
			fmt.Printf("ERROR: Failed to write pod states: %v\n", err)
		}
		return
	}

	// Get all test namespaces
	namespaces, err := ta.kubeClient.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		output.WriteString(fmt.Sprintf("Error listing namespaces: %v\n", err))
		filePath := filepath.Join(failureDir, "pod-states.md")
		if err := os.WriteFile(filePath, []byte(output.String()), 0o644); err != nil {
			fmt.Printf("ERROR: Failed to write pod states: %v\n", err)
		}
		return
	}

	for _, ns := range namespaces.Items {
		if !strings.HasPrefix(ns.Name, "wekaplugin-e2e") {
			continue
		}

		output.WriteString(fmt.Sprintf("## Namespace: %s\n\n", ns.Name))

		// Get pods in this namespace
		pods, err := ta.kubeClient.CoreV1().Pods(ns.Name).List(ctx, metav1.ListOptions{})
		if err != nil {
			output.WriteString(fmt.Sprintf("Error listing pods: %v\n\n", err))
			continue
		}

		if len(pods.Items) == 0 {
			output.WriteString("No pods found\n\n")
			continue
		}

		for _, pod := range pods.Items {
			output.WriteString(fmt.Sprintf("### Pod: %s\n", pod.Name))
			output.WriteString(fmt.Sprintf("- **Status:** %s\n", pod.Status.Phase))
			output.WriteString(fmt.Sprintf("- **Node:** %s\n", pod.Spec.NodeName))
			output.WriteString(fmt.Sprintf("- **Created:** %s\n", pod.CreationTimestamp.Format(time.RFC3339)))

			// Add container statuses
			for _, containerStatus := range pod.Status.ContainerStatuses {
				output.WriteString(fmt.Sprintf("- **Container %s:** Ready=%t, Restarts=%d\n",
					containerStatus.Name, containerStatus.Ready, containerStatus.RestartCount))

				if containerStatus.State.Waiting != nil {
					output.WriteString(fmt.Sprintf("  - Waiting: %s - %s\n",
						containerStatus.State.Waiting.Reason, containerStatus.State.Waiting.Message))
				}
				if containerStatus.State.Terminated != nil {
					output.WriteString(fmt.Sprintf("  - Terminated: %s - %s\n",
						containerStatus.State.Terminated.Reason, containerStatus.State.Terminated.Message))
				}
			}

			// Add pod events
			events, err := ta.kubeClient.CoreV1().Events(ns.Name).List(ctx, metav1.ListOptions{
				FieldSelector: fmt.Sprintf("involvedObject.name=%s", pod.Name),
			})
			if err == nil && len(events.Items) > 0 {
				output.WriteString("- **Recent Events:**\n")
				for i, event := range events.Items {
					if i >= 5 { // Limit to 5 most recent events
						break
					}
					output.WriteString(fmt.Sprintf("  - [%s] %s: %s\n",
						event.LastTimestamp.Format("15:04:05"), event.Type, event.Message))
				}
			}
			output.WriteString("\n")
		}
		output.WriteString("\n")
	}

	filePath := filepath.Join(failureDir, "pod-states.md")
	if err := os.WriteFile(filePath, []byte(output.String()), 0o644); err != nil {
		fmt.Printf("ERROR: Failed to write pod states to %s: %v\n", filePath, err)
	}
}

// collectPluginLogs gathers plugin daemon logs
func (ta *TestArtifacts) collectPluginLogs(failureDir string) {
	ctx := context.Background()

	// Safety check for nil kube client
	if ta.kubeClient == nil {
		filePath := filepath.Join(failureDir, "plugin-logs.txt")
		if err := os.WriteFile(filePath, []byte("Error: kubeClient is nil - cannot collect plugin logs\n"), 0o644); err != nil {
			fmt.Printf("ERROR: Failed to write plugin logs error: %v\n", err)
		}
		return
	}

	// Get plugin pods
	pods, err := ta.kubeClient.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{
		LabelSelector: "app=weka-nri-cpuset",
	})
	if err != nil {
		filePath := filepath.Join(failureDir, "plugin-logs.txt")
		if writeErr := os.WriteFile(filePath, []byte(fmt.Sprintf("Error getting plugin pods: %v\n", err)), 0o644); writeErr != nil {
			fmt.Printf("ERROR: Failed to write plugin logs error: %v\n", writeErr)
		}
		return
	}

	var allLogs strings.Builder
	allLogs.WriteString("# Plugin Logs at Test Failure\n\n")

	for _, pod := range pods.Items {
		allLogs.WriteString(fmt.Sprintf("## Pod: %s (Node: %s)\n\n", pod.Name, pod.Spec.NodeName))

		// Get logs from the last 10 minutes
		logOptions := &corev1.PodLogOptions{
			SinceSeconds: int64Ptr(600), // 10 minutes
			Timestamps:   true,
		}

		logs, err := ta.kubeClient.CoreV1().Pods("kube-system").GetLogs(pod.Name, logOptions).DoRaw(ctx)
		if err != nil {
			allLogs.WriteString(fmt.Sprintf("Error getting logs: %v\n\n", err))
			continue
		}

		allLogs.WriteString("```\n")
		allLogs.WriteString(string(logs))
		allLogs.WriteString("\n```\n\n")
	}

	filePath := filepath.Join(failureDir, "plugin-logs.txt")
	if err := os.WriteFile(filePath, []byte(allLogs.String()), 0o644); err != nil {
		fmt.Printf("ERROR: Failed to write plugin logs to %s: %v\n", filePath, err)
	}
}

// collectClusterSnapshot gathers cluster-wide state information
func (ta *TestArtifacts) collectClusterSnapshot(failureDir string) {
	ctx := context.Background()
	var output strings.Builder

	output.WriteString("# Cluster State Snapshot\n\n")
	output.WriteString(fmt.Sprintf("**Captured:** %s\n\n", time.Now().Format(time.RFC3339)))

	// Plugin DaemonSet status
	ds, err := ta.kubeClient.AppsV1().DaemonSets("kube-system").Get(ctx, "weka-nri-cpuset", metav1.GetOptions{})
	if err == nil {
		output.WriteString("## Plugin DaemonSet Status\n\n")
		output.WriteString(fmt.Sprintf("- **Desired:** %d\n", ds.Status.DesiredNumberScheduled))
		output.WriteString(fmt.Sprintf("- **Current:** %d\n", ds.Status.CurrentNumberScheduled))
		output.WriteString(fmt.Sprintf("- **Ready:** %d\n", ds.Status.NumberReady))
		output.WriteString(fmt.Sprintf("- **Available:** %d\n", ds.Status.NumberAvailable))
		output.WriteString("\n")
	}

	// Node resource status
	nodes, err := ta.kubeClient.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err == nil {
		output.WriteString("## Node Resources\n\n")
		for _, node := range nodes.Items {
			output.WriteString(fmt.Sprintf("### %s\n", node.Name))

			if cpu, ok := node.Status.Capacity["cpu"]; ok {
				output.WriteString(fmt.Sprintf("- **CPU Capacity:** %s\n", cpu.String()))
			}
			if mem, ok := node.Status.Capacity["memory"]; ok {
				output.WriteString(fmt.Sprintf("- **Memory Capacity:** %s\n", mem.String()))
			}

			// Node conditions
			for _, condition := range node.Status.Conditions {
				if condition.Type == "Ready" {
					output.WriteString(fmt.Sprintf("- **Ready:** %s\n", condition.Status))
					break
				}
			}
			output.WriteString("\n")
		}
	}

	filePath := filepath.Join(failureDir, "cluster-snapshot.md")
	if err := os.WriteFile(filePath, []byte(output.String()), 0o644); err != nil {
		fmt.Printf("ERROR: Failed to write cluster snapshot to %s: %v\n", filePath, err)
	}
}

// updateFailureIndex maintains an index of all test failures
func (ta *TestArtifacts) updateFailureIndex(testName, timestamp string, specReport ginkgo.SpecReport) {
	indexPath := filepath.Join(ta.BaseDir, "test-failures-index.md")

	entry := fmt.Sprintf("- **%s** (Failed: %s) - [View Details](failures/%s-%s/summary.md)\n  - Duration: %s\n  - Error: %s\n\n",
		testName,
		specReport.EndTime.Format("15:04:05"),
		testName,
		timestamp,
		specReport.RunTime,
		truncateString(specReport.Failure.Message, 100))

	// Read existing content
	existing := ""
	if content, err := os.ReadFile(indexPath); err == nil {
		existing = string(content)
	} else {
		existing = fmt.Sprintf("# Test Failures Index - Execution %s\n\n", ta.ExecutionID)
	}

	// Append new entry
	updated := existing + entry
	if err := os.WriteFile(indexPath, []byte(updated), 0o644); err != nil {
		fmt.Printf("ERROR: Failed to update failure index %s: %v\n", indexPath, err)
	}
}

// AddTestDebugInfo allows tests to add custom debug information
func (ta *TestArtifacts) AddTestDebugInfo(testName, info string) {
	if ta == nil {
		return
	}

	debugDir := filepath.Join(ta.BaseDir, "test-debug")
	filePath := filepath.Join(debugDir, fmt.Sprintf("%s-debug.txt", sanitizeTestName(testName)))

	timestamp := time.Now().Format("15:04:05")
	entry := fmt.Sprintf("[%s] %s\n", timestamp, info)

	// Append to debug file
	file, err := os.OpenFile(filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			fmt.Printf("ERROR: Failed to close file: %v\n", err)
		}
	}()

	if _, err := file.WriteString(entry); err != nil {
		fmt.Printf("ERROR: Failed to write string to file: %v\n", err)
	}
}

// Helper functions
func sanitizeTestName(name string) string {
	// Replace spaces and special characters for filename safety
	sanitized := strings.ReplaceAll(name, " ", "-")
	sanitized = strings.ReplaceAll(sanitized, "/", "-")
	sanitized = strings.ReplaceAll(sanitized, "\\", "-")
	sanitized = strings.ReplaceAll(sanitized, ":", "-")
	return sanitized
}

func truncateString(s string, length int) string {
	if len(s) <= length {
		return s
	}
	return s[:length] + "..."
}

func int64Ptr(i int64) *int64 {
	return &i
}

// Global helper functions for use in tests
func AddDebugInfo(info string) {
	if globalArtifacts != nil {
		testName := ginkgo.CurrentSpecReport().FullText()
		globalArtifacts.AddTestDebugInfo(testName, info)
	}
}

func CollectFailureArtifacts() {
	if globalArtifacts != nil {
		globalArtifacts.CollectTestFailure(ginkgo.CurrentSpecReport())
	}
}
