// Package events emits Kubernetes Events for allocation failures. A pod that
// the scheduler has already bound but the plugin cannot allocate wedges in a
// CreateContainerError retry loop — the Event makes that visible on the pod
// (`kubectl describe pod`) instead of only in node-local plugin logs.
//
// Emission is strictly best-effort and asynchronous: the create path is under
// a runtime request deadline and must never wait on the API server. Without
// API access (host-process deployment with no kubeconfig), the sink is nil
// and callers fall back to logging alone.
package events

import (
	"context"
	"fmt"
	"time"

	"github.com/containerd/nri/pkg/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/weka/nri-cpuset/pkg/wlog"
)

type Sink struct {
	client   kubernetes.Interface
	nodeName string
	ch       chan corev1.Event
}

// NewInClusterSink returns a sink backed by the in-cluster service account,
// or nil (with a log line) when no in-cluster environment is available.
func NewInClusterSink(ctx context.Context, nodeName string) *Sink {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		wlog.Infof("No in-cluster API access (%v) - allocation failures will be logged only, not emitted as Events", err)
		return nil
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		wlog.Warnf("Cannot create Kubernetes client (%v) - Events disabled", err)
		return nil
	}
	s := &Sink{
		client:   client,
		nodeName: nodeName,
		ch:       make(chan corev1.Event, 64),
	}
	go s.run(ctx)
	return s
}

func (s *Sink) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-s.ch:
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, err := s.client.CoreV1().Events(ev.Namespace).Create(cctx, &ev, metav1.CreateOptions{})
			cancel()
			if err != nil {
				wlog.Warnf("Failed to emit Event %s for %s/%s: %v", ev.Reason, ev.Namespace, ev.InvolvedObject.Name, err)
			}
		}
	}
}

// AllocationFailure queues a Warning Event on the pod. Non-blocking: drops
// (with a log line) when the queue is full.
func (s *Sink) AllocationFailure(pod *api.PodSandbox, reason string, allocErr error) {
	if s == nil {
		return
	}
	now := metav1.Now()
	ev := corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "weka-cpuset-",
			Namespace:    pod.Namespace,
		},
		InvolvedObject: corev1.ObjectReference{
			Kind:      "Pod",
			Namespace: pod.Namespace,
			Name:      pod.Name,
			UID:       types.UID(pod.Uid),
		},
		Reason:  reason,
		Message: fmt.Sprintf("weka-nri-cpuset on node %s: %v", s.nodeName, allocErr),
		Type:    corev1.EventTypeWarning,
		Source: corev1.EventSource{
			Component: "weka-nri-cpuset",
			Host:      s.nodeName,
		},
		FirstTimestamp: now,
		LastTimestamp:  now,
		Count:          1,
	}
	select {
	case s.ch <- ev:
	default:
		wlog.Warnf("Event queue full; dropping Event %s for %s/%s", reason, pod.Namespace, pod.Name)
	}
}
