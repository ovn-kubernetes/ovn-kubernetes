// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/test/e2e/framework"
	e2enode "k8s.io/kubernetes/test/e2e/framework/node"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
	utilnet "k8s.io/utils/net"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/feature"
	monitorapi "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/api"
	monitorregistry "github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/monitor/registry"
)

var _ = monitorregistry.Register(monitorapi.MonitorDefinition{
	Name:   "Service connectivity",
	Labels: feature.Service,
	New:    func() monitorapi.Monitor { return &ServiceConnectivityMonitor{} },
})

const (
	serviceEstablishedConnectionTestName = "Established TCP connection through a ClusterIP Service remains usable"
	serviceNewConnectionTestName         = "New TCP connections through a ClusterIP Service succeed"
)

// ServiceConnectivityMonitor checks the original TCP connection and new
// connections through the same ClusterIP from a pod on another node.
// Use a fresh instance for each run.
type ServiceConnectivityMonitor struct {
	client    kubernetes.Interface
	namespace string
	target    string
	samples   []serviceSample
	stopped   time.Time
}

type serviceSample struct {
	at                 time.Time
	sequence           int
	established, fresh bool
}

// Keep the probes in the pod so an API outage only delays log collection.
const serviceProbe = `
service_ip=$1
service_port=$2
timeout_seconds=2

check_new_connection() {
    nc -z -w "$timeout_seconds" "$service_ip" "$service_port" >/dev/null 2>&1
}

check_established_connection() {
    local expected=$1 reply
    printf '%s\n' "$expected" >&"$socket" 2>/dev/null || return 1
    read -r -t "$timeout_seconds" -u "$socket" reply || return 1
    [[ "$reply" == "$expected" ]]
}

until check_new_connection; do
    sleep 1
done

# Open the socket once so reconnecting cannot hide a reset.
exec {socket}<>"/dev/tcp/$service_ip/$service_port" || exit 1
# Keep checking new connections after a write to the original socket fails.
trap '' PIPE

# Conntrack can keep the original connection working even when the Service
# has no backends for new connections. Probe both paths independently.
for ((sequence=1; ; sequence++)); do
    # A previous success must not mask a failure in this sample.
    established=false
    fresh=false
    check_established_connection "$sequence" && established=true
    check_new_connection && fresh=true
    echo "sequence=$sequence established_echo_ok=$established new_connection_ok=$fresh"
    sleep 1
done
`

func (m *ServiceConnectivityMonitor) Setup(ctx context.Context, config *rest.Config) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	m.client, err = kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("creating Kubernetes client for Service monitor: %w", err)
	}
	nodes, err := e2enode.GetReadySchedulableNodes(ctx, m.client)
	if err != nil {
		return fmt.Errorf("finding ready schedulable nodes for Service monitor: %w", err)
	}
	if len(nodes.Items) < 2 {
		return fmt.Errorf("cross-node Service monitoring requires at least two ready schedulable nodes, found %d", len(nodes.Items))
	}
	// Keep client and server placement consistent regardless of node list order.
	names := make([]string, 0, len(nodes.Items))
	for _, node := range nodes.Items {
		names = append(names, node.Name)
	}
	slices.Sort(names)

	// Use the framework's default namespace factory unless the test runner overrides it.
	createNS := framework.TestContext.CreateTestingNS
	if createNS == nil {
		createNS = framework.CreateTestingNS
	}
	ns, err := createNS(ctx, "service-monitor", m.client, nil)
	// Service account setup can fail after the namespace has been created.
	if ns != nil {
		m.namespace = ns.Name
		defer func() {
			if err != nil {
				err = errors.Join(err, m.Cleanup(ctx))
			}
		}()
	}
	if err != nil {
		return fmt.Errorf("setting up Service monitor namespace: %w", err)
	}

	selector := map[string]string{"app": "echo"}
	svc, err := m.client.CoreV1().Services(ns.Name).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "echo"},
		Spec: corev1.ServiceSpec{
			Selector: selector,
			Ports:    []corev1.ServicePort{{Port: 8080}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("creating ClusterIP Service %s/echo: %w", ns.Name, err)
	}
	listen := "TCP4-LISTEN:8080,reuseaddr,fork"
	if utilnet.IsIPv6String(svc.Spec.ClusterIP) {
		listen = "TCP6-LISTEN:8080,reuseaddr,fork"
	}
	server := newAgnhostPod(ns.Name, "echo", "socat", listen, "EXEC:cat")
	server.Labels = selector
	server.Spec.NodeName = names[len(names)-1]
	probe := newAgnhostPod(ns.Name, "probe", "bash", "-c", serviceProbe, "probe", svc.Spec.ClusterIP, "8080")
	probe.Spec.NodeName = names[0]
	m.target = fmt.Sprintf("Service %s/%s (ClusterIP %s, client node %s, server node %s)",
		ns.Name, svc.Name, svc.Spec.ClusterIP, probe.Spec.NodeName, server.Spec.NodeName)
	for _, pod := range []*corev1.Pod{server, probe} {
		if _, err := m.client.CoreV1().Pods(ns.Name).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("creating pod %s/%s on node %s: %w", ns.Name, pod.Name, pod.Spec.NodeName, err)
		}
	}
	for _, pod := range []*corev1.Pod{server, probe} {
		if err := e2epod.WaitTimeoutForPodRunningInNamespace(ctx, m.client, pod.Name, ns.Name, 2*time.Minute); err != nil {
			return fmt.Errorf("waiting for pod %s/%s to run on node %s: %w", ns.Name, pod.Name, pod.Spec.NodeName, err)
		}
	}
	if err := m.waitForSample(ctx, "baseline"); err != nil {
		return err
	}
	for _, s := range m.samples {
		if !s.established || !s.fresh {
			return fmt.Errorf("baseline failed for %s at sample %d: established_echo_ok=%t new_connection_ok=%t",
				m.target, s.sequence, s.established, s.fresh)
		}
	}
	return nil
}

// Cleanup also allows a runner to abort after Setup but before Run.
func (m *ServiceConnectivityMonitor) Cleanup(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	err := m.client.CoreV1().Namespaces().Delete(ctx, m.namespace, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting Service monitor namespace %s: %w", m.namespace, err)
	}
	return nil
}

func (m *ServiceConnectivityMonitor) Run(ctx context.Context) (err error) {
	defer func() { err = errors.Join(err, m.Cleanup(ctx)) }()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			m.stopped = time.Now()
			// Include a sample from the end of monitoring, even for a run
			// shorter than the collection interval.
			return m.waitForSample(context.WithoutCancel(ctx), "final")
		case <-ticker.C:
			if err := m.collect(ctx); err != nil && ctx.Err() == nil {
				klog.Warningf("Retrying Service monitor log collection: %v", err)
			}
		}
	}
}

func (m *ServiceConnectivityMonitor) waitForSample(ctx context.Context, phase string) error {
	start := time.Now()
	previous := len(m.samples)
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, time.Second, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		if err := m.collect(ctx); err != nil {
			// The probe is a standalone pod. It cannot recover after deletion.
			if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
				return false, err
			}
			if ctx.Err() == nil {
				lastErr = err
			}
			return false, nil
		}
		return len(m.samples) > previous && !m.samples[len(m.samples)-1].at.Before(start), nil
	})
	if err != nil {
		return fmt.Errorf("waiting for %s TCP probe sample for %s since %s: %w",
			phase, m.target, start.Format(time.RFC3339Nano), errors.Join(err, lastErr))
	}
	return nil
}

func (m *ServiceConnectivityMonitor) collect(ctx context.Context) error {
	opts := &corev1.PodLogOptions{Timestamps: true}
	if len(m.samples) > 0 {
		opts.SinceTime = &metav1.Time{Time: m.samples[len(m.samples)-1].at}
	}
	logs, err := m.client.CoreV1().Pods(m.namespace).GetLogs("probe", opts).DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("reading TCP probe logs from pod %s/probe: %w", m.namespace, err)
	}
	for line := range strings.Lines(string(logs)) {
		var s serviceSample
		var stamp string
		const format = "%s sequence=%d established_echo_ok=%t new_connection_ok=%t"
		if _, err := fmt.Sscanf(line, format, &stamp, &s.sequence, &s.established, &s.fresh); err != nil {
			return fmt.Errorf("parsing TCP probe log line %q from pod %s/probe: %w", line, m.namespace, err)
		}
		s.at, err = time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return fmt.Errorf("parsing timestamp for sample %d from pod %s/probe: %w", s.sequence, m.namespace, err)
		}
		// SinceTime is rounded to seconds, so log reads can overlap.
		if len(m.samples) == 0 || s.sequence > m.samples[len(m.samples)-1].sequence {
			m.samples = append(m.samples, s)
		}
	}
	return nil
}

func (m *ServiceConnectivityMonitor) Validate(context.Context) ([]monitorapi.Result, error) {
	if len(m.samples) == 0 {
		return nil, errors.New("cannot validate Service connectivity without TCP probe samples")
	}
	return []monitorapi.Result{
		m.validateSamples(serviceEstablishedConnectionTestName, m.validateEstablishedConnection),
		m.validateSamples(serviceNewConnectionTestName, m.validateNewConnection),
	}, nil
}

func (m *ServiceConnectivityMonitor) validateEstablishedConnection(result *monitorapi.Result, s serviceSample) {
	if s.established {
		m.recordInterval(result, s.at, monitorapi.Met, "EchoReceived", "")
	} else {
		m.recordInterval(result, s.at, monitorapi.Unmet, "EchoFailed", "established TCP connection failed the echo check")
	}
}

func (m *ServiceConnectivityMonitor) validateNewConnection(result *monitorapi.Result, s serviceSample) {
	if s.fresh {
		m.recordInterval(result, s.at, monitorapi.Met, "Connected", "")
	} else {
		m.recordInterval(result, s.at, monitorapi.Unmet, "DialFailed", "failed to establish a new TCP connection")
	}
}

func (m *ServiceConnectivityMonitor) validateSamples(name string, check func(*monitorapi.Result, serviceSample)) monitorapi.Result {
	result := monitorapi.Result{Name: name}
	for i, s := range m.samples {
		if i > 0 {
			prev := m.samples[i-1]
			// Two 2s deadlines plus the 1s sleep normally bound a cycle.
			if s.sequence != prev.sequence+1 || s.at.Sub(prev.at) > 10*time.Second {
				gap := fmt.Sprintf("gap of %s between TCP probe samples %d and %d", s.at.Sub(prev.at), prev.sequence, s.sequence)
				m.recordInterval(&result, prev.at, monitorapi.Unknown, "MissingSamples", gap)
			}
		}
		check(&result, s)
	}
	// If the client disappeared, the last healthy sample cannot speak for
	// the rest of the observation window.
	if last := m.samples[len(m.samples)-1].at; last.Before(m.stopped) {
		gap := fmt.Sprintf("no TCP probe samples for the final %s of monitoring", m.stopped.Sub(last))
		m.recordInterval(&result, last, monitorapi.Unknown, "MissingFinalSample", gap)
		result.Intervals[len(result.Intervals)-1].To = m.stopped
	}
	return result
}

func (m *ServiceConnectivityMonitor) recordInterval(result *monitorapi.Result, at time.Time, state monitorapi.State, reason, message string) {
	if n := len(result.Intervals); n > 0 {
		last := &result.Intervals[n-1]
		last.To = at
		if last.State == state && last.Reason == reason {
			return
		}
	}
	if message != "" {
		message = fmt.Sprintf("%s: %s", m.target, message)
	}
	result.Intervals = append(result.Intervals, monitorapi.Interval{From: at, To: at, State: state, Reason: reason, Message: message})
}
