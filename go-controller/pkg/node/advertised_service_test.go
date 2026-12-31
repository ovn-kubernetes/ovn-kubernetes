// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"testing"
	"time"

	cnitypes "github.com/containernetworking/cni/pkg/types"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/knftables"

	ovncnitypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/bridgeconfig"
	nodenft "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/nftables"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// TestAdvertisedServiceRoutingTransitions covers mark removal and restoration
// across overlay, no-overlay, and EVPN routing decisions.
func TestAdvertisedServiceRoutingTransitions(t *testing.T) {
	for _, transport := range []string{"", types.NetworkTransportNoOverlay, types.NetworkTransportEVPN} {
		t.Run("transport="+transport, func(t *testing.T) {
			g := gomega.NewWithT(t)
			g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "reset test configuration")
			t.Cleanup(func() { g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "reset test configuration") })
			netInfo, err := util.NewNetInfo(&ovncnitypes.NetConf{
				NetConf: cnitypes.NetConf{Name: "blue"}, Role: types.NetworkRolePrimary, Topology: types.Layer3Topology, Transport: transport,
			})
			g.Expect(err).NotTo(gomega.HaveOccurred(), "create transport-specific network info")
			nft := nodenft.SetFakeNFTablesHelper()
			tx := nft.NewTransaction()
			tx.Add(&knftables.Chain{Name: GetUDNMarkChain("4099")})
			tx.Add(&knftables.Map{Name: nftablesUDNMarkNodePortsMap, Type: "inet_proto . inet_service : verdict"})
			tx.Add(&knftables.Map{Name: nftablesUDNMarkExternalIPsV4Map, Type: "ipv4_addr . inet_proto . inet_service : verdict"})
			tx.Add(&knftables.Map{Name: nftablesUDNMarkExternalIPsV6Map, Type: "ipv6_addr . inet_proto . inet_service : verdict"})
			g.Expect(nft.Run(context.Background(), tx)).To(gomega.Succeed(), "create nftables maps and mark chains")
			service := &corev1.Service{Spec: corev1.ServiceSpec{
				Type:        corev1.ServiceTypeNodePort,
				Ports:       []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80, NodePort: 30080}},
				ExternalIPs: []string{"192.0.2.1", "2001:db8::1"},
			}}
			bridge := &bridgeconfig.BridgeUDNConfiguration{PktMark: "4099"}
			// Seed legacy marks so the EVPN case also verifies their removal.
			g.Expect(nodenft.AddObjects(context.Background(), getUDNNFTRules(service, bridge))).To(gomega.Succeed(), "seed legacy service marks")
			nc := &UserDefinedNodeNetworkController{}
			nc.name = "node"
			old := util.NewMutableNetInfo(netInfo)
			previousMarks := shouldAddUDNServiceMarkRules(old, "node")
			for _, vrfs := range [][]string{nil, {types.DefaultNetworkName}, {"blue"}, nil, {types.DefaultNetworkName}} {
				current := util.NewMutableNetInfo(netInfo)
				current.SetPodNetworkAdvertisedVRFs(map[string][]string{"node": vrfs})
				expected := transport == "" && len(vrfs) == 0 || transport != types.NetworkTransportEVPN && len(vrfs) > 0 && vrfs[0] == types.DefaultNetworkName
				g.Expect(shouldAddUDNServiceMarkRules(current, "node")).To(gomega.Equal(expected), "mark eligibility for VRFs %v", vrfs)
				if previousMarks != expected {
					g.Expect(nc.shouldReconcileNetworkChange(old, current)).To(gomega.BeTrue(), "service mark changes must trigger gateway reconciliation")
				}
				if transport == types.NetworkTransportEVPN {
					g.Expect(nc.shouldReconcileNetworkChange(old, current)).To(gomega.BeFalse(), "EVPN's routing decision is independent of the mapping")
				}
				g.Expect(reconcileUDNServiceMarkRules(context.Background(), service, current, "node", bridge)).To(gomega.Succeed(), "reconcile marks for VRFs %v", vrfs)
				for _, name := range []string{nftablesUDNMarkNodePortsMap, nftablesUDNMarkExternalIPsV4Map, nftablesUDNMarkExternalIPsV6Map} {
					elements, err := nft.ListElements(context.Background(), "map", name)
					g.Expect(err).NotTo(gomega.HaveOccurred(), "list service mark map")
					count := 0
					if expected {
						count = 1
					}
					g.Expect(elements).To(gomega.HaveLen(count), "map %s, target VRFs %v", name, vrfs)
				}
				old = current
				previousMarks = expected
			}
		})
	}
}

// TestExistingServiceRefreshesAdvertisementMarks exercises the retry add path
// after an advertisement change without changing Service or EndpointSlice fields.
func TestExistingServiceRefreshesAdvertisementMarks(t *testing.T) {
	// Third-party fake clients cannot serve WatchList bookmarks.
	previousWatchList := utilfeature.DefaultFeatureGate.Enabled("WatchListClient")
	if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{"WatchListClient": false}); err != nil {
		t.Fatalf("failed to disable WatchListClient feature gate: %v", err)
	}
	t.Cleanup(func() {
		if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{"WatchListClient": previousWatchList}); err != nil {
			t.Errorf("failed to restore WatchListClient feature gate: %v", err)
		}
	})
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "reset test configuration")
	t.Cleanup(func() { g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "reset test configuration") })
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.IPv4Mode = true
	config.IPv6Mode = false
	util.SetFakeIPTablesHelpers()
	nft := nodenft.SetFakeNFTablesHelper()
	g.Expect(initGatewayNFTables(context.Background())).To(gomega.Succeed(), "initialize gateway nftables")
	g.Expect(configureUDNServicesNFTables(context.Background())).To(gomega.Succeed(), "initialize UDN service nftables")
	clients := util.GetOVNClientset()
	wf, err := factory.NewNodeWatchFactory(clients.GetNodeClientset(), "node")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create node watch factory")
	t.Cleanup(wf.Shutdown)
	g.Expect(wf.Start()).To(gomega.Succeed(), "start node watch factory")
	info, err := util.NewNetInfo(&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: "blue"}, Role: types.NetworkRolePrimary, Topology: types.Layer3Topology})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create blue network info")
	mutable := util.NewMutableNetInfo(info)
	npw := initFakeNodePortWatcher()
	npw.watchFactory = wf
	npw.networkManager = &mockNetworkManagerWithActiveUDN{netInfo: mutable}
	npw.nodeIPManager = newAddressManagerInternal("node", &kube.Kube{KClient: clients.KubeClient}, nil, wf, nil, nil, false)
	g.Expect(npw.ofm.defaultBridge.AddNetworkConfig(mutable, nil, nil, 3, 4099, nil, nil)).To(gomega.Succeed(), "add blue network bridge configuration")
	bridge := npw.ofm.defaultBridge.GetNetworkConfig("blue")
	bridge.OfPortPatch = "2"
	tx := nft.NewTransaction()
	tx.Add(&knftables.Chain{Name: GetUDNMarkChain(bridge.PktMark)})
	g.Expect(nft.Run(context.Background(), tx)).To(gomega.Succeed(), "create nftables maps and mark chains")
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"}, Spec: corev1.ServiceSpec{
		Type: corev1.ServiceTypeNodePort, ClusterIP: "10.96.0.1", ClusterIPs: []string{"10.96.0.1"},
		Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80, NodePort: 30080}},
	}}
	for _, vrfs := range [][]string{nil, {"blue"}, {types.DefaultNetworkName}, {"blue"}, nil} {
		mutable.SetPodNetworkAdvertisedVRFs(map[string][]string{"node": vrfs})
		g.Expect(npw.AddService(context.Background(), service)).To(gomega.Succeed(), "refresh unchanged service for VRFs %v", vrfs)
		elems, err := nft.ListElements(context.Background(), "map", nftablesUDNMarkNodePortsMap)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list NodePort mark map")
		expected := 1
		if len(vrfs) > 0 && vrfs[0] == "blue" {
			expected = 0
		}
		g.Expect(elems).To(gomega.HaveLen(expected), "target VRFs %v", vrfs)
	}
}

// serviceReadHook wraps a watch factory so a test can land a Service update
// right after an endpoint handler has read the Service.
type serviceReadHook struct {
	factory.NodeWatchFactory
	reads  int
	onRead func(read int)
}

func (f *serviceReadHook) GetService(namespace, name string) (*corev1.Service, error) {
	service, err := f.NodeWatchFactory.GetService(namespace, name)
	f.reads++
	f.onRead(f.reads)
	return service, err
}

// updateTimeout bounds the waits for the racing Service update, so a handler
// that never reaches the Service read fails here instead of hanging.
const updateTimeout = 30 * time.Second

// TestEndpointAddProgramsServiceReadUnderLock covers an endpoint event that
// overlaps a NodePort change: it must not re-add the marks and gateway rules
// of the replaced NodePort.
func TestEndpointAddProgramsServiceReadUnderLock(t *testing.T) {
	// Third-party fake clients cannot serve WatchList bookmarks.
	previousWatchList := utilfeature.DefaultFeatureGate.Enabled("WatchListClient")
	if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{"WatchListClient": false}); err != nil {
		t.Fatalf("failed to disable WatchListClient feature gate: %v", err)
	}
	t.Cleanup(func() {
		if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{"WatchListClient": previousWatchList}); err != nil {
			t.Errorf("failed to restore WatchListClient feature gate: %v", err)
		}
	})
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "reset test configuration")
	t.Cleanup(func() { g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "reset test configuration") })
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.IPv4Mode = true
	config.IPv6Mode = false
	util.SetFakeIPTablesHelpers()
	nft := nodenft.SetFakeNFTablesHelper()
	g.Expect(initGatewayNFTables(context.Background())).To(gomega.Succeed(), "initialize gateway nftables")
	g.Expect(configureUDNServicesNFTables(context.Background())).To(gomega.Succeed(), "initialize UDN service nftables")

	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"}, Spec: corev1.ServiceSpec{
		Type: corev1.ServiceTypeNodePort, ClusterIP: "10.96.0.1", ClusterIPs: []string{"10.96.0.1"},
		Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(8080), NodePort: 30080}},
	}}
	epSlice := &discovery.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "svc-blue",
			Namespace:   service.Namespace,
			Labels:      map[string]string{types.LabelUserDefinedServiceName: service.Name},
			Annotations: map[string]string{types.UserDefinedNetworkEndpointSliceAnnotation: "blue"},
		},
		AddressType: discovery.AddressTypeIPv4,
		Endpoints: []discovery.Endpoint{{Addresses: []string{"10.244.0.2"}, NodeName: ptr.To("node"),
			Conditions: discovery.EndpointConditions{Ready: ptr.To(true)}}},
		Ports: []discovery.EndpointPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(8080))}},
	}
	clients := util.GetOVNClientset()
	_, err := clients.KubeClient.CoreV1().Services(service.Namespace).Create(context.Background(), service, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the service")
	_, err = clients.KubeClient.DiscoveryV1().EndpointSlices(epSlice.Namespace).Create(context.Background(), epSlice, metav1.CreateOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create the endpoint slice")
	wf, err := factory.NewNodeWatchFactory(clients.GetNodeClientset(), "node")
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create node watch factory")
	t.Cleanup(wf.Shutdown)
	g.Expect(wf.Start()).To(gomega.Succeed(), "start node watch factory")

	info, err := util.NewNetInfo(&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: "blue"}, Role: types.NetworkRolePrimary, Topology: types.Layer3Topology})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create blue network info")
	netInfo := util.NewMutableNetInfo(info)
	npw := initFakeNodePortWatcher()
	hook := &serviceReadHook{NodeWatchFactory: wf}
	npw.watchFactory = hook
	npw.networkManager = &mockNetworkManagerWithActiveUDN{netInfo: netInfo}
	npw.nodeIPManager = newAddressManagerInternal("node", &kube.Kube{KClient: clients.KubeClient}, nil, wf, nil, nil, false)
	g.Expect(npw.ofm.defaultBridge.AddNetworkConfig(netInfo, nil, nil, 3, 4099, nil, nil)).To(gomega.Succeed(), "add blue network bridge configuration")
	bridge := npw.ofm.defaultBridge.GetNetworkConfig("blue")
	bridge.OfPortPatch = "2"
	tx := nft.NewTransaction()
	tx.Add(&knftables.Chain{Name: GetUDNMarkChain(bridge.PktMark)})
	g.Expect(nft.Run(context.Background(), tx)).To(gomega.Succeed(), "create the network's mark chain")
	nodePorts := func(mapName string) []string {
		t.Helper()
		elems, err := nft.ListElements(context.Background(), "map", mapName)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list map %s", mapName)
		ports := make([]string, 0, len(elems))
		for _, elem := range elems {
			ports = append(ports, elem.Key[len(elem.Key)-1])
		}
		return ports
	}

	hook.onRead = func(int) {}
	g.Expect(npw.AddService(context.Background(), service)).To(gomega.Succeed(), "program the service")
	g.Expect(nodePorts(nftablesUDNMarkNodePortsMap)).To(gomega.ConsistOf("30080"), "the service must be marked on its NodePort")

	// The update runs on its own goroutine, and is only waited for while the
	// handler leaves serviceInfoLock free: that is the window being tested.
	updated := service.DeepCopy()
	updated.Spec.Ports[0].NodePort = 30081
	updateDone := make(chan struct{})
	var updateErr error
	lockedAtRead := false
	hook.onRead = func(read int) {
		if read != 1 {
			return
		}
		_, err := clients.KubeClient.CoreV1().Services(updated.Namespace).Update(context.Background(), updated, metav1.UpdateOptions{})
		g.Expect(err).NotTo(gomega.HaveOccurred(), "replace the NodePort")
		g.Eventually(func() int32 {
			cached, err := wf.GetService(updated.Namespace, updated.Name)
			if err != nil {
				return 0
			}
			return cached.Spec.Ports[0].NodePort
		}).Should(gomega.Equal(int32(30081)), "the informer must observe the replaced NodePort")
		go func() {
			defer close(updateDone)
			updateErr = npw.UpdateService(context.Background(), service, updated)
		}()
		lockedAtRead = !npw.serviceInfoLock.TryLock()
		if !lockedAtRead {
			npw.serviceInfoLock.Unlock()
			g.Eventually(updateDone).WithTimeout(updateTimeout).Should(gomega.BeClosed(), "the service update must finish inside the window")
		}
	}
	g.Expect(npw.AddEndpointSlice(context.Background(), epSlice)).To(gomega.Succeed(), "handle the endpoint slice")
	g.Eventually(updateDone).WithTimeout(updateTimeout).Should(gomega.BeClosed(), "the service update must finish")
	g.Expect(updateErr).NotTo(gomega.HaveOccurred(), "handle the service update")
	g.Expect(nodePorts(nftablesUDNMarkNodePortsMap)).To(gomega.ConsistOf("30081"), "the endpoint event must not restore the mark of the replaced NodePort")
	g.Expect(nodePorts(nftablesNodePortsV4)).To(gomega.ConsistOf("30081"), "the endpoint event must not restore the gateway rules of the replaced NodePort")
	g.Expect(npw.serviceInfo[ktypes.NamespacedName{Namespace: service.Namespace, Name: service.Name}].service.Spec.Ports[0].NodePort).
		To(gomega.Equal(int32(30081)), "the cached service must not be replaced with the older copy")
	g.Expect(lockedAtRead).To(gomega.BeTrue(), "the handler must hold serviceInfoLock when it reads the Service, so no update can be applied in between")
}

// TestEndpointChangeRefreshesAdvertisementMarks covers a no-overlay primary UDN
// whose advertisement arrives after its Service was programmed, leaving only an
// endpoint event to converge the marks.
func TestEndpointChangeRefreshesAdvertisementMarks(t *testing.T) {
	g := gomega.NewWithT(t)
	g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "reset test configuration")
	t.Cleanup(func() { g.Expect(config.PrepareTestConfig()).To(gomega.Succeed(), "reset test configuration") })
	config.OVNKubernetesFeature.EnableMultiNetwork = true
	config.OVNKubernetesFeature.EnableNetworkSegmentation = true
	config.IPv4Mode = true
	config.IPv6Mode = false
	util.SetFakeIPTablesHelpers()
	nft := nodenft.SetFakeNFTablesHelper()
	g.Expect(initGatewayNFTables(context.Background())).To(gomega.Succeed(), "initialize gateway nftables")
	g.Expect(configureUDNServicesNFTables(context.Background())).To(gomega.Succeed(), "initialize UDN service nftables")
	info, err := util.NewNetInfo(&ovncnitypes.NetConf{
		NetConf: cnitypes.NetConf{Name: "blue"}, Role: types.NetworkRolePrimary,
		Topology: types.Layer3Topology, Transport: types.NetworkTransportNoOverlay,
	})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create blue network info")
	netInfo := util.NewMutableNetInfo(info)
	npw := initFakeNodePortWatcher()
	npw.networkManager = &mockNetworkManagerWithActiveUDN{netInfo: netInfo}
	npw.nodeIPManager = &addressManager{nodeName: "node"}
	g.Expect(npw.ofm.defaultBridge.AddNetworkConfig(netInfo, nil, nil, 3, 4099, nil, nil)).To(gomega.Succeed(), "add blue network bridge configuration")
	bridge := npw.ofm.defaultBridge.GetNetworkConfig("blue")
	bridge.OfPortPatch = "2"
	tx := nft.NewTransaction()
	tx.Add(&knftables.Chain{Name: GetUDNMarkChain(bridge.PktMark)})
	g.Expect(nft.Run(context.Background(), tx)).To(gomega.Succeed(), "create the network's mark chain")
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"}, Spec: corev1.ServiceSpec{
		Type: corev1.ServiceTypeNodePort, ClusterIP: "10.96.0.1", ClusterIPs: []string{"10.96.0.1"},
		Ports: []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80, NodePort: 30080}},
	}}
	expectMarks := func(count int, description string) {
		t.Helper()
		elems, err := nft.ListElements(context.Background(), "map", nftablesUDNMarkNodePortsMap)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list NodePort mark map")
		g.Expect(elems).To(gomega.HaveLen(count), description)
	}

	netInfo.SetPodNetworkAdvertisedVRFs(nil)
	cfg := &serviceConfig{service: service}
	g.Expect(addServiceRules(context.Background(), service, netInfo, nil, false, npw)).To(gomega.Succeed(), "program the service before the advertisement arrives")
	expectMarks(0, "marks must not be programmed while the advertised VRFs are unknown")

	netInfo.SetPodNetworkAdvertisedVRFs(map[string][]string{"node": {types.DefaultNetworkName}})
	g.Expect(npw.updateEndpointRules(context.Background(), service, netInfo, cfg, nil, false)).To(gomega.Succeed(), "reconcile the service on an endpoint event")
	expectMarks(1, "the endpoint event must converge the NodePort mark")

	netInfo.SetPodNetworkAdvertisedVRFs(map[string][]string{"node": {"blue"}})
	g.Expect(npw.updateEndpointRules(context.Background(), service, netInfo, cfg, nil, false)).To(gomega.Succeed(), "reconcile after the network moves to its own VRF")
	expectMarks(0, "a network advertised to its own VRF must not keep NodePort marks")
}

// TestServiceMarkCleanupPreservesOtherNetworks covers overlapping ExternalIP and
// LoadBalancer tuples when an unrelated network loses mark eligibility.
func TestServiceMarkCleanupPreservesOtherNetworks(t *testing.T) {
	g := gomega.NewWithT(t)
	nft := nodenft.SetFakeNFTablesHelper()
	g.Expect(configureUDNServicesNFTables(context.Background())).To(gomega.Succeed(), "initialize shared service maps")
	bridges := []*bridgeconfig.BridgeUDNConfiguration{{PktMark: "4099"}, {PktMark: "4100"}}
	tx := nft.NewTransaction()
	for _, bridge := range bridges {
		tx.Add(&knftables.Chain{Name: GetUDNMarkChain(bridge.PktMark)})
	}
	g.Expect(nft.Run(context.Background(), tx)).To(gomega.Succeed(), "create network mark chains")
	info, err := util.NewNetInfo(&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: "blue"}, Role: types.NetworkRolePrimary, Topology: types.Layer3Topology})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create blue network info")
	blue := util.NewMutableNetInfo(info)
	info, err = util.NewNetInfo(&ovncnitypes.NetConf{NetConf: cnitypes.NetConf{Name: "red"}, Role: types.NetworkRolePrimary, Topology: types.Layer3Topology})
	g.Expect(err).NotTo(gomega.HaveOccurred(), "create red network info")
	red := util.NewMutableNetInfo(info)
	red.SetPodNetworkAdvertisedVRFs(map[string][]string{"node": {"red"}})
	service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "blue"}, Spec: corev1.ServiceSpec{
		Type:        corev1.ServiceTypeLoadBalancer,
		Ports:       []corev1.ServicePort{{Protocol: corev1.ProtocolTCP, Port: 80, NodePort: 30080}},
		ExternalIPs: []string{"192.0.2.1", "2001:db8::1"},
	}, Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{
		{IP: "192.0.2.1"}, {IP: "2001:db8::1"}, {IP: "192.0.2.2"}, {IP: "2001:db8::2"},
	}}}}
	other := service.DeepCopy()
	other.Namespace = "red"
	other.Spec.Ports[0].NodePort = 30081
	g.Expect(reconcileUDNServiceMarkRules(context.Background(), service, blue, "node", bridges[0])).To(gomega.Succeed(), "program blue marks")
	for i := 0; i < 2; i++ {
		g.Expect(reconcileUDNServiceMarkRules(context.Background(), other, red, "node", bridges[1])).To(gomega.Succeed(), "refresh ineligible red service, attempt %d", i)
		for _, name := range []string{nftablesUDNMarkExternalIPsV4Map, nftablesUDNMarkExternalIPsV6Map} {
			elems, err := nft.ListElements(context.Background(), "map", name)
			g.Expect(err).NotTo(gomega.HaveOccurred(), "list %s", name)
			g.Expect(elems).To(gomega.HaveLen(2), "preserve blue's ExternalIP and LoadBalancer marks in %s", name)
			for _, elem := range elems {
				g.Expect(elem.Value).To(gomega.Equal([]string{"jump " + GetUDNMarkChain(bridges[0].PktMark)}), "retain blue ownership in %s", name)
			}
		}
	}
	blue.SetPodNetworkAdvertisedVRFs(map[string][]string{"node": {"blue"}})
	for i := 0; i < 2; i++ {
		g.Expect(reconcileUDNServiceMarkRules(context.Background(), service, blue, "node", bridges[0])).To(gomega.Succeed(), "remove own marks idempotently, attempt %d", i)
	}
	for _, name := range []string{nftablesUDNMarkExternalIPsV4Map, nftablesUDNMarkExternalIPsV6Map} {
		elems, err := nft.ListElements(context.Background(), "map", name)
		g.Expect(err).NotTo(gomega.HaveOccurred(), "list cleaned map %s", name)
		g.Expect(elems).To(gomega.BeEmpty(), "remove only the owner's marks in %s", name)
	}
}
