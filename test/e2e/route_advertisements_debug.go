// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/deploymentconfig"
	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/infraprovider"
)

// TEMPORARY DEBUG INSTRUMENTATION - remove before merge.
//
// Several "[ETP=...] ... nodeport service in different UDN network ..." entries
// of the "Layer3 no-overlay SNAT disabled managed routing" subtree fail in CI
// while every OVN-internal path in the same run keeps working, which points at
// the host-side ingress of a NodePort into a UDN rather than at OVN or at BGP
// convergence. That path is: the packet reaches the host, nftables matches it
// in the udn-mark-nodeports vmap of table "inet ovn-kubernetes", jumps to chain
// udn-mark-0x<pktMark> (pktMark = 4096 + network ID) to set the mark, and an
// fwmark ip rule steers it into the network's VRF table. If the vmap element,
// the mark chain or the ip rule is missing on the node owning the NodePort, the
// packet is never marked and is silently dropped - what the client sees as a
// run of curl exit code 28 that no retry recovers.
//
// The first round of this instrumentation answered that question: the mark
// chain and the fwmark ip rules were present and identical on all three nodes,
// and the vmap on the node owning the NodePort was missing every element of one
// of the two networks while the other node's vmap had them all. What it could
// not answer is why, because the only ovnkube-node lines it kept were the ones
// matching a narrow per-line regexp - which drops the "Error: ..." line of a
// failed nftables transaction and keeps only the offending command echoed after
// it - and it stopped well before the window of interest.
//
// So this round leads with the per-port, per-node verdict, adds the
// advertisement state that decides whether a service gets a mark at all
// (shouldAddUDNServiceMarkRules keeps the mark only while the network is
// advertised in the default VRF at that node), and keeps the full ovnkube-node
// log as an artifact instead of a grep of it.

// debugTarget is one connectivity attempt a spec made, recorded so that the
// dump can name the node that owns the destination and the port the nftables
// vmap is expected to carry.
type debugTarget struct {
	clientName      string
	clientNamespace string
	// dst as passed to curl, e.g. "172.18.0.4:30115/hostname"
	dst string
}

// bgpDebugCommands are run on every node. They are deliberately whole-table
// dumps rather than greps: a missing element is the thing being looked for, and
// a grep for it cannot tell "absent" from "present but not matching".
var bgpDebugCommands = [][]string{
	// The nftables state that marks a NodePort packet for a UDN: the
	// udn-mark-nodeports vmap, the udn-mark-0x<mark> chains, and the
	// udn-service-prerouting / udn-service-mark chains that reach them.
	{"nft", "list", "table", "inet", "ovn-kubernetes"},
	// The fwmark rules that turn the mark into a VRF lookup, and the VRF
	// tables themselves.
	{"ip", "-4", "rule", "show"},
	{"ip", "-6", "rule", "show"},
	{"ip", "-4", "route", "show", "table", "all"},
	{"ip", "-6", "route", "show", "table", "all"},
	{"ip", "-d", "link", "show", "type", "vrf"},
	{"ip", "-o", "addr", "show"},
}

// debugNFTMarkElementRe matches one element of the udn-mark-nodeports vmap as
// `nft list` prints it, e.g. "tcp . 30575 : jump udn-mark-0x109c". The chain
// name is matched by its character class rather than as "the rest of the
// field": nft prints the elements as a comma separated list and closes it with
// " }" on the same line as the last one, which a greedier pattern swallows.
var debugNFTMarkElementRe = regexp.MustCompile(`(tcp|udp|sctp)\s*\.\s*(\d+)\s*:\s*jump\s+([A-Za-z0-9_.-]+)`)

// debugLogFilter selects the ovnkube-node lines worth reading inline. It is
// wider than the datapath vocabulary on purpose: the nftables failures that
// would explain a missing vmap element are reported by nft as an "Error: ..."
// line followed by the offending command, and only the second of the two names
// any object. debugLogContext keeps the neighbouring lines so a match is read
// with the error that produced it.
var debugLogFilter = regexp.MustCompile(
	`udn-mark|udn-service|MarkChain|meta mark|pktMark|[Nn]ode[Pp]ort|` +
		`network-id|networkID|network ID|VRF|vrf|` +
		`ReconcileNetwork|AddNetwork|DeleteNetwork|addNetwork|delNetwork|` +
		`AddService|DeleteService|UpdateService|ServiceRules|SyncServices|serviceForGateway|` +
		`getActiveNetwork|active network|[Aa]dvertised|RouteAdvertisements|` +
		`nftables|Could not process rule|resource busy|No such file or directory|` +
		`dropping retry entry|retry object setup|failed to reconcile`)

// debugLogContext is how many lines on each side of a match are kept.
const debugLogContext = 3

// The upstream kind lanes do not set ARTIFACT_DIR, so writeDebugArtifact is a
// no-op there and everything that matters has to be inlined in the test log.
// debugLogWindow bounds how far back the ovnkube-node log is read: the network
// and the services of a subtree are created a few minutes before the spec that
// fails, and a longer window only adds the previous subtrees. debugRawLogTail
// then bounds what is inlined unfiltered, so that a chatty node cannot push the
// filtered excerpt out of a truncated CI log.
const (
	debugLogWindow  = 20 * time.Minute
	debugRawLogTail = 1500
)

// dumpBGPIsolationDebug collects, on failure only, the host state that decides
// whether a NodePort packet ever enters a UDN. It is best effort: every error
// is logged and swallowed so that it can never replace or mask the failure the
// spec already reported.
func dumpBGPIsolationDebug(ctx context.Context, f *framework.Framework, nodes []corev1.Node, targets []debugTarget) {
	if f == nil || f.ClientSet == nil {
		return
	}
	specName := ginkgo.CurrentSpecReport().FullText()

	var b strings.Builder
	fmt.Fprintf(&b, "\n================ BGP isolation datapath dump ================\n")
	fmt.Fprintf(&b, "spec: %s\n", specName)
	fmt.Fprintf(&b, "collected: %s\n", time.Now().UTC().Format(time.RFC3339))

	// Resolve, once, the ovnkube-node pod on each node. Every host command
	// below runs in its ovnkube-controller container rather than on the node
	// itself: the container shares the host network namespace and ships the
	// nft, conntrack and ip builds ovn-kubernetes itself uses, while the node
	// may have no nft at all (RHCOS) or one too old for the running kernel
	// (kind's nftables 1.0.6 segfaults listing this table on a 6.17+ host).
	podByNode := debugOVNKubeNodePods(ctx, f, nodes)
	fmt.Fprintf(&b, "\n---- ovnkube-node pods used to run host commands ----\n")
	for i := range nodes {
		fmt.Fprintf(&b, "%s: %s\n", nodes[i].Name, debugOrNone(podByNode[nodes[i].Name]))
	}

	// Name the destination node and port of every attempt, so the reader
	// knows which node's nftables state has to carry the vmap element.
	nodeByIP := map[string]string{}
	for i := range nodes {
		for _, addr := range nodes[i].Status.Addresses {
			if addr.Type == corev1.NodeInternalIP {
				nodeByIP[addr.Address] = nodes[i].Name
			}
		}
	}
	fmt.Fprintf(&b, "\n---- attempts ----\n")
	for _, t := range targets {
		host, port := splitDebugTarget(t.dst)
		fmt.Fprintf(&b, "client=%s/%s dst=%s destNode=%q destPort=%s\n",
			t.clientNamespace, t.clientName, t.dst, nodeByIP[host], port)
	}

	// The headline: for every port probed, whether each node's vmap carries
	// it and which network's mark chain it jumps to. A node missing the
	// entry drops the packet with no log line anywhere, so this one table
	// decides between "host never marked it" and everything else, and the
	// whole-table dumps further down only have to confirm it.
	fmt.Fprintf(&b, "\n---- udn-mark-nodeports verdict (destination node is the one that must carry the entry) ----\n")
	dumpDebugMarkVerdict(ctx, &b, f, nodes, podByNode, targets, nodeByIP)

	// Which network owns which mark, read from the NADs the CUDNs created
	// rather than from the node annotation: "k8s.ovn.org/network-ids" is not
	// written on these clusters, which is why the first round of this dump
	// reported "<none>" for every node.
	fmt.Fprintf(&b, "\n---- networks under test (pktMark = 4096 + network id, chain udn-mark-0x<mark>) ----\n")
	dumpDebugNetworks(ctx, &b, f)

	// Whether each network is advertised, and in which VRF. A primary UDN
	// keeps its NodePort mark entries only while it is advertised in the
	// default VRF at that node (shouldAddUDNServiceMarkRules); if that flag
	// is ever false when the node reconciles the service, the entries are
	// deleted, and only another reconcile puts them back. With managed
	// routing ovn-kubernetes owns these objects, so their status is the
	// input, not something the test set.
	fmt.Fprintf(&b, "\n---- advertisement state ----\n")
	dumpDebugAdvertisements(&b)

	// The services under test and their endpoints: rules out "the NodePort
	// moved" or "the endpoint is not on the node ETP=Local requires".
	fmt.Fprintf(&b, "\n---- nodeport services and endpoints in %s ----\n", f.BaseName)
	dumpDebugServices(ctx, &b, f)

	// Host state, per node.
	for i := range nodes {
		name := nodes[i].Name
		fmt.Fprintf(&b, "\n================ node %s ================\n", name)
		for _, cmd := range bgpDebugCommands {
			fmt.Fprintf(&b, "\n---- %s: %s ----\n", name, strings.Join(cmd, " "))
			out, err := debugExecOnHost(f, podByNode[name], name, cmd)
			if err != nil {
				fmt.Fprintf(&b, "<failed: %v>\n%s\n", err, out)
				continue
			}
			fmt.Fprintf(&b, "%s\n", out)
		}
		// Conntrack for the ports actually probed: SYN_RECV on the
		// target with nothing on the client is the asymmetric-path
		// signature, no entry at all is the never-marked signature.
		for _, port := range debugPorts(targets) {
			cmd := []string{"conntrack", "-L", "-p", "tcp", "--dport", port}
			fmt.Fprintf(&b, "\n---- %s: %s ----\n", name, strings.Join(cmd, " "))
			out, err := debugExecOnHost(f, podByNode[name], name, cmd)
			if err != nil {
				// conntrack is not installed everywhere; not fatal.
				fmt.Fprintf(&b, "<failed: %v>\n%s\n", err, out)
				continue
			}
			fmt.Fprintf(&b, "%s\n", out)
		}
	}

	// ovnkube-node's own view of when it added and removed that state. Two
	// views of the same window are inlined per node. The filtered one keeps
	// the lines that name the objects above, with context, because the
	// interesting failure modes are multi-line: a rejected nftables
	// transaction prints its error, the offending command and a caret line,
	// and only the middle one names the object. The raw tail is kept as well
	// because a filter can only show what it was written to look for, and the
	// question that usually has to be answered is whether an "add element ...
	// udn-mark-nodeports" was ever attempted on this node at all.
	fmt.Fprintf(&b, "\n================ ovnkube-node logs, last %s ================\n", debugLogWindow)
	for i := range nodes {
		name := nodes[i].Name
		logs, err := debugOVNKubeNodeLogs(ctx, f, name)
		if err != nil {
			fmt.Fprintf(&b, "\n---- %s: <logs unavailable: %v> ----\n", name, err)
			continue
		}
		writeDebugArtifact(specName, "ovnkube-node-"+name, logs)
		fmt.Fprintf(&b, "\n---- %s: filtered ----\n%s\n", name, debugFilterWithContext(logs))
		fmt.Fprintf(&b, "\n---- %s: raw (last %d lines) ----\n%s\n", name, debugRawLogTail, debugTailLines(logs, debugRawLogTail))
	}

	fmt.Fprintf(&b, "\n================ end of dump ================\n")

	dump := b.String()
	framework.Logf("%s", dump)
	writeDebugArtifact(specName, "datapath", dump)
}

// debugOVNKubeNodePods maps each node to the name of its ovnkube-node pod. A
// node with no pod maps to the empty string and falls back to node exec.
func debugOVNKubeNodePods(ctx context.Context, f *framework.Framework, nodes []corev1.Node) map[string]string {
	podByNode := map[string]string{}
	namespace := deploymentconfig.Get().OVNKubernetesNamespace()
	for i := range nodes {
		pods, err := f.ClientSet.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: "app=ovnkube-node",
			FieldSelector: "spec.nodeName=" + nodes[i].Name,
		})
		if err != nil || len(pods.Items) == 0 {
			continue
		}
		podByNode[nodes[i].Name] = pods.Items[0].Name
	}
	return podByNode
}

// debugExecOnHost runs cmd in the node's host network namespace, through the
// ovnkube-node pod when there is one and directly on the node otherwise. The
// pod is preferred because it is the only place guaranteed to have the
// userspace tools: see the comment at its only caller.
func debugExecOnHost(f *framework.Framework, podName, nodeName string, cmd []string) (string, error) {
	if podName != "" {
		stdout, stderr, err := ExecCommandInContainerWithFullOutput(
			f, deploymentconfig.Get().OVNKubernetesNamespace(), podName, getNodeContainerName(), cmd...)
		if err == nil {
			return stdout, nil
		}
		// Fall through to the node so that a pod that cannot run this
		// command does not cost us the output entirely, but say so.
		out, nodeErr := infraprovider.Get().ExecK8NodeCommand(nodeName, cmd)
		if nodeErr != nil {
			return out, fmt.Errorf("pod exec failed (%v, stderr %q) and node exec failed (%w)", err, stderr, nodeErr)
		}
		return out, nil
	}
	return infraprovider.Get().ExecK8NodeCommand(nodeName, cmd)
}

// dumpDebugMarkVerdict prints, for each probed port, what every node's
// udn-mark-nodeports vmap does with it.
func dumpDebugMarkVerdict(ctx context.Context, b *strings.Builder, f *framework.Framework, nodes []corev1.Node,
	podByNode map[string]string, targets []debugTarget, nodeByIP map[string]string) {
	ports := debugPorts(targets)
	if len(ports) == 0 {
		fmt.Fprintf(b, "<no ip:port target was probed>\n")
		return
	}
	// node -> port -> mark chain
	marks := map[string]map[string]string{}
	for i := range nodes {
		name := nodes[i].Name
		out, err := debugExecOnHost(f, podByNode[name], name,
			[]string{"nft", "list", "map", "inet", "ovn-kubernetes", "udn-mark-nodeports"})
		if err != nil {
			fmt.Fprintf(b, "%s: <vmap unreadable: %v>\n", name, err)
			continue
		}
		marks[name] = debugParseMarkMap(out)
	}
	for _, port := range ports {
		destNodes := map[string]bool{}
		for _, t := range targets {
			host, p := splitDebugTarget(t.dst)
			if p == port {
				destNodes[nodeByIP[host]] = true
			}
		}
		for i := range nodes {
			name := nodes[i].Name
			entry, ok := marks[name][port]
			if !ok {
				entry = "MISSING"
			}
			role := ""
			if destNodes[name] {
				role = "  <-- destination node of this probe"
			}
			fmt.Fprintf(b, "port %s on %-20s %s%s\n", port, name, entry, role)
		}
	}
	// The same ports on every node, side by side, so that "this node has a
	// whole network's worth of entries missing" is visible at a glance.
	fmt.Fprintf(b, "\nfull vmap contents per node:\n")
	for i := range nodes {
		name := nodes[i].Name
		var keys []string
		for port, chain := range marks[name] {
			keys = append(keys, port+"="+chain)
		}
		sort.Strings(keys)
		fmt.Fprintf(b, "%-20s %s\n", name, debugOrNone(strings.Join(keys, " ")))
	}
	_ = ctx
}

// debugParseMarkMap turns `nft list map ... udn-mark-nodeports` output into a
// port to mark chain mapping. Only TCP is probed by these specs, so the
// protocol is folded away.
func debugParseMarkMap(out string) map[string]string {
	elements := map[string]string{}
	for _, m := range debugNFTMarkElementRe.FindAllStringSubmatch(out, -1) {
		elements[m[2]] = m[1] + "->" + m[3]
	}
	return elements
}

// dumpDebugNetworks lists the NADs the CUDNs under test created with the
// network id each one was assigned, rendered as the mark chain that id implies.
func dumpDebugNetworks(ctx context.Context, b *strings.Builder, f *framework.Framework) {
	namespaces, err := f.ClientSet.CoreV1().Namespaces().List(ctx, metav1.ListOptions{
		LabelSelector: "e2e-framework=" + f.BaseName,
	})
	if err != nil {
		fmt.Fprintf(b, "<namespace list failed: %v>\n", err)
		return
	}
	for i := range namespaces.Items {
		ns := namespaces.Items[i].Name
		out, err := e2ekubectl.RunKubectl(ns, "get", "network-attachment-definitions", "-o",
			`jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name} network-id={.metadata.annotations.k8s\.ovn\.org/network-id}{"\n"}{end}`)
		if err != nil {
			fmt.Fprintf(b, "%s: <nad list failed: %v>\n", ns, err)
			continue
		}
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if line == "" {
				continue
			}
			fmt.Fprintf(b, "%s %s\n", line, debugMarkForNetworkIDLine(line))
		}
	}
	out, err := e2ekubectl.RunKubectl("", "get", "clusteruserdefinednetworks", "-o", "yaml")
	if err != nil {
		fmt.Fprintf(b, "<clusteruserdefinednetworks get failed: %v>\n", err)
		return
	}
	fmt.Fprintf(b, "\nclusteruserdefinednetworks:\n%s\n", out)
}

// debugMarkForNetworkIDLine renders the mark chain implied by a
// "network-id=<n>" suffix, so the reader does not redo the arithmetic.
func debugMarkForNetworkIDLine(line string) string {
	_, idStr, ok := strings.Cut(line, "network-id=")
	if !ok {
		return ""
	}
	var id int
	if _, err := fmt.Sscanf(strings.TrimSpace(idStr), "%d", &id); err != nil {
		return ""
	}
	return fmt.Sprintf("-> chain udn-mark-0x%x", 4096+id)
}

// dumpDebugAdvertisements dumps the objects that decide whether a network is
// advertised, and in which VRF. Under managed routing ovn-kubernetes creates
// both, so their state is an input to the failure rather than test setup.
func dumpDebugAdvertisements(b *strings.Builder) {
	for _, kind := range []string{"routeadvertisements", "frrconfigurations.frrk8s.metallb.io"} {
		out, err := e2ekubectl.RunKubectl("", "get", kind, "-A", "-o", "yaml")
		if err != nil {
			fmt.Fprintf(b, "<%s get failed: %v>\n", kind, err)
			continue
		}
		fmt.Fprintf(b, "\n%s:\n%s\n", kind, out)
	}
}

// debugOVNKubeNodeLogs returns the last debugLogWindow of the ovnkube-controller
// log of the ovnkube-node pod on nodeName. The window is bounded server side so
// that a node that has been up for an hour does not return its whole log.
func debugOVNKubeNodeLogs(ctx context.Context, f *framework.Framework, nodeName string) (string, error) {
	namespace := deploymentconfig.Get().OVNKubernetesNamespace()
	pods, err := f.ClientSet.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app=ovnkube-node",
		FieldSelector: "spec.nodeName=" + nodeName,
	})
	if err != nil {
		return "", err
	}
	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no ovnkube-node pod on %s", nodeName)
	}
	sinceSeconds := int64(debugLogWindow / time.Second)
	raw, err := f.ClientSet.CoreV1().Pods(namespace).GetLogs(pods.Items[0].Name, &corev1.PodLogOptions{
		Container:    getNodeContainerName(),
		SinceSeconds: &sinceSeconds,
	}).DoRaw(ctx)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// debugTailLines returns the last n lines of logs, prefixed with a marker when
// anything was dropped so that the start of the window is not mistaken for the
// start of the log.
func debugTailLines(logs string, n int) string {
	lines := strings.Split(strings.TrimRight(logs, "\n"), "\n")
	if len(lines) <= n {
		return strings.Join(lines, "\n")
	}
	return fmt.Sprintf("<%d earlier lines omitted>\n%s", len(lines)-n, strings.Join(lines[len(lines)-n:], "\n"))
}

// debugFilterWithContext keeps the lines matching debugLogFilter together with
// debugLogContext lines on each side, so that a match is read with the error
// that produced it. Runs that are not adjacent are separated by "--".
func debugFilterWithContext(logs string) string {
	lines := strings.Split(logs, "\n")
	keep := make([]bool, len(lines))
	for i, line := range lines {
		if !debugLogFilter.MatchString(line) {
			continue
		}
		for j := max(0, i-debugLogContext); j <= min(len(lines)-1, i+debugLogContext); j++ {
			keep[j] = true
		}
	}
	var out strings.Builder
	lastKept := -2
	for i, line := range lines {
		if !keep[i] {
			continue
		}
		if i != lastKept+1 && lastKept >= 0 {
			out.WriteString("--\n")
		}
		out.WriteString(line)
		out.WriteString("\n")
		lastKept = i
	}
	return out.String()
}

// splitDebugTarget pulls the host and port out of a curl target like
// "172.18.0.4:30115/hostname" or "[fd00::4]:30115/hostname".
func splitDebugTarget(dst string) (host, port string) {
	hostPort := dst
	if i := strings.IndexByte(hostPort, '/'); i >= 0 {
		hostPort = hostPort[:i]
	}
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return hostPort, ""
	}
	return host, port
}

func debugPorts(targets []debugTarget) []string {
	seen := map[string]bool{}
	var ports []string
	for _, t := range targets {
		if _, port := splitDebugTarget(t.dst); port != "" && !seen[port] {
			seen[port] = true
			ports = append(ports, port)
		}
	}
	sort.Strings(ports)
	return ports
}

func debugOrNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "<none>"
	}
	return s
}

func dumpDebugServices(ctx context.Context, b *strings.Builder, f *framework.Framework) {
	namespaces, err := f.ClientSet.CoreV1().Namespaces().List(ctx, metav1.ListOptions{
		LabelSelector: "e2e-framework=" + f.BaseName,
	})
	if err != nil {
		fmt.Fprintf(b, "<namespace list failed: %v>\n", err)
		return
	}
	for i := range namespaces.Items {
		ns := namespaces.Items[i].Name
		services, err := f.ClientSet.CoreV1().Services(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			fmt.Fprintf(b, "%s: <service list failed: %v>\n", ns, err)
			continue
		}
		for j := range services.Items {
			svc := &services.Items[j]
			var ports []string
			for _, p := range svc.Spec.Ports {
				ports = append(ports, fmt.Sprintf("%s/%d->nodePort %d", p.Protocol, p.Port, p.NodePort))
			}
			fmt.Fprintf(b, "%s/%s type=%s etp=%s itp=%v clusterIPs=%v ports=[%s] created=%s\n",
				ns, svc.Name, svc.Spec.Type, svc.Spec.ExternalTrafficPolicy,
				svc.Spec.InternalTrafficPolicy, svc.Spec.ClusterIPs, strings.Join(ports, " "),
				svc.CreationTimestamp.UTC().Format(time.RFC3339))
		}
		epSlices, err := f.ClientSet.DiscoveryV1().EndpointSlices(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			fmt.Fprintf(b, "%s: <endpointslice list failed: %v>\n", ns, err)
			continue
		}
		for j := range epSlices.Items {
			s := &epSlices.Items[j]
			for _, ep := range s.Endpoints {
				node := ""
				if ep.NodeName != nil {
					node = *ep.NodeName
				}
				ready := ep.Conditions.Ready != nil && *ep.Conditions.Ready
				fmt.Fprintf(b, "%s/%s endpoint addrs=%v node=%s ready=%t\n",
					ns, s.Name, ep.Addresses, node, ready)
			}
		}
	}
}

// writeDebugArtifact also drops the dump next to the other CI artifacts when
// the harness provides a directory, so it survives log truncation. kind names
// what the file holds ("datapath", "ovnkube-node-<node>"); only the spec name
// is shortened, because it is the part that does not fit and the part every
// file of one failure shares.
func writeDebugArtifact(specName, kind, dump string) {
	dir := os.Getenv("ARTIFACT_DIR")
	if dir == "" {
		return
	}
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, specName)
	if len(safe) > 120 {
		safe = safe[:120]
	}
	path := filepath.Join(dir, fmt.Sprintf("bgp-isolation-debug-%s-%s-%d.txt", safe, kind, time.Now().UnixNano()))
	if err := os.WriteFile(path, []byte(dump), 0o644); err != nil {
		framework.Logf("failed to write debug artifact %s: %v", path, err)
		return
	}
	framework.Logf("wrote BGP isolation datapath dump to %s", path)
}
