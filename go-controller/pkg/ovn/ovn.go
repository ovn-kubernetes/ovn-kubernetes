// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	nodecontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controllers/node"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kubevirt"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/addresssetmanager"
	anpcontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/admin_network_policy"
	egresssvc_zone "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/egressservice"
	networkconnectcontroller "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/controller/networkconnect"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

const egressFirewallDNSDefaultDuration = 30 * time.Minute

const (
	// TCP is the constant string for the string "TCP"
	TCP = "TCP"

	// UDP is the constant string for the string "UDP"
	UDP = "UDP"

	// SCTP is the constant string for the string "SCTP"
	SCTP = "SCTP"
)

// getPodNamespacedName returns <namespace>_<podname> for the provided pod
func getPodNamespacedName(pod *corev1.Pod) string {
	return util.GetLogicalPortName(pod.Namespace, pod.Name)
}

// syncPeriodic adds a goroutine that periodically does some work
// right now there is only one ticker registered
// for syncNodesPeriodic which deletes chassis records from the sbdb
// every 5 minutes
func (oc *DefaultNetworkController) syncPeriodic() {
	go func() {
		nodeSyncTicker := time.NewTicker(5 * time.Minute)
		defer nodeSyncTicker.Stop()
		for {
			select {
			case <-nodeSyncTicker.C:
				oc.syncNodesPeriodic()
			case <-oc.stopChan:
				return
			}
		}
	}()
}

func (oc *DefaultNetworkController) getPortInfo(pod *corev1.Pod) *lpInfo {
	var portInfo *lpInfo
	key := util.GetLogicalPortName(pod.Namespace, pod.Name)
	if util.PodWantsHostNetwork(pod) {
		// create dummy logicalPortInfo for host-networked pods
		mac, _ := net.ParseMAC("00:00:00:00:00:00")
		portInfo = &lpInfo{
			logicalSwitch: "host-networked",
			name:          key,
			uuid:          "host-networked",
			ips:           []*net.IPNet{},
			mac:           mac,
		}
	} else {
		portInfo, _ = oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
	}
	return portInfo
}

// SyncPods reserves pod addresses before removing stale ports.
func (oc *DefaultNetworkController) SyncPods(ctx context.Context, pods []*corev1.Pod) (sets.Set[apitypes.UID], error) {
	return nil, oc.syncPods(ctx, podsToInterfaces(pods))
}

// GetPodState returns the retained applied state used to reconcile pod.
func (oc *DefaultNetworkController) GetPodState(pod *corev1.Pod) interface{} {
	// Avoid returning a typed-nil *lpInfo as applied state.
	if portInfo := oc.getPortInfo(pod); portInfo != nil {
		return portInfo
	}
	return nil
}

// PodExpectedOnNetwork includes pods without a local port because policy
// and VM cleanup can still depend on them.
func (oc *DefaultNetworkController) PodExpectedOnNetwork(pod *corev1.Pod) (bool, error) {
	return util.PodScheduled(pod) && !util.PodCompleted(pod), nil
}

// ReconcilePod makes the pod's network state match its current desired state.
func (oc *DefaultNetworkController) ReconcilePod(ctx context.Context, oldPod, newPod *corev1.Pod, lastState interface{}) (state interface{}, err error) {
	if newPod == nil {
		var portInfo *lpInfo
		if lastState != nil {
			var ok bool
			portInfo, ok = lastState.(*lpInfo)
			if !ok {
				return nil, fmt.Errorf("pod delete reconcile for network %s expected *lpInfo cache state but got %T", oc.GetNetworkName(), lastState)
			}
		}
		if err := oc.removePod(ctx, oldPod, portInfo); err != nil {
			return nil, fmt.Errorf("failed to tear down pod %s/%s on network %s: %w",
				oldPod.Namespace, oldPod.Name, oc.GetNetworkName(), err)
		}
		return nil, nil
	}
	// Retry full setup until the shared controller records a successful reconcile.
	addPort := oldPod == nil || oc.shouldEnsurePodLogicalPort(newPod, ovntypes.DefaultNetworkName)
	policyReconciled, err := oc.ensurePod(ctx, newPod, addPort)
	if err != nil {
		err = fmt.Errorf("failed to ensure pod %s/%s on network %s: %w",
			newPod.Namespace, newPod.Name, oc.GetNetworkName(), err)
	} else if !policyReconciled {
		if err = oc.reconcileNetworkPolicyPortGroups(ctx, newPod); err != nil {
			err = fmt.Errorf("failed to reconcile policy membership for pod %s/%s on network %s: %w",
				newPod.Namespace, newPod.Name, oc.GetNetworkName(), err)
		}
	}
	if err != nil {
		if addPort {
			oc.logicalPortCache.markPodForReconcile(newPod, ovntypes.DefaultNetworkName)
		}
		return nil, err
	}
	// Retire the cached port after remote setup succeeds. If the pod
	// becomes local again, its port must be recreated.
	if !oc.isPodScheduledOnLocalNode(newPod) || !oc.podExpectedInLogicalCache(newPod) {
		oc.logicalPortCache.remove(newPod, ovntypes.DefaultNetworkName, ovntypes.DefaultNetworkName)
		return nil, nil
	}
	// EgressIP may have seen the pod before its local port and IPs were ready.
	if addPort && oc.eIPC != nil {
		if err := oc.eIPC.addEgressIPPodRetry(newPod, "pod logical port reconcile"); err != nil {
			klog.Warningf("Failed to enqueue EgressIP retry for pod %s/%s after logical port reconcile: %v",
				newPod.Namespace, newPod.Name, err)
		}
	}
	return oc.GetPodState(newPod), nil
}

// ensurePod sets up the pod and reports whether setup reconciled its policy membership.
func (oc *DefaultNetworkController) ensurePod(ctx context.Context, pod *corev1.Pod, addPort bool) (bool, error) {
	// Try unscheduled pods later
	if !util.PodScheduled(pod) {
		return false, nil
	}

	if oc.isPodScheduledOnLocalNode(pod) {
		klog.V(5).Infof("Ensuring zone local for Pod %s/%s in node %s", pod.Namespace, pod.Name, pod.Spec.NodeName)
		return oc.ensureLocalZonePod(ctx, pod, addPort)
	}

	klog.V(5).Infof("Ensuring zone remote for Pod %s/%s in node %s", pod.Namespace, pod.Name, pod.Spec.NodeName)
	return false, oc.ensureRemoteZonePod(ctx, pod)
}

// ensureLocalZonePod reports whether local setup reconciled the pod's policy membership.
func (oc *DefaultNetworkController) ensureLocalZonePod(ctx context.Context, pod *corev1.Pod, addPort bool) (policyReconciled bool, err error) {
	if config.Metrics.EnableScaleMetrics {
		start := time.Now()
		defer func() {
			duration := time.Since(start)
			eventName := "add"
			if !addPort {
				eventName = "update"
			}
			metrics.RecordPodEvent(eventName, duration)
		}()
	}

	liveMigratable := kubevirt.IsPodLiveMigratable(pod)
	var podAnnotation *util.PodAnnotation

	if !util.PodWantsHostNetwork(pod) && addPort {
		podAnnotation, policyReconciled, err = oc.addLogicalPortWithAnnotation(ctx, pod)
		if err != nil {
			return false, fmt.Errorf("addLogicalPort failed for %s/%s: %w", pod.Namespace, pod.Name, err)
		}
	}

	// Port creation applies open ports atomically. Updates compare with the
	// last handled annotation so unchanged invalid input does not block other
	// pod work. Failed transactions leave that value unchanged and retry.
	if util.IsNetworkSegmentationSupportEnabled() && !addPort && oc.podExpectedInLogicalCache(pod) {
		portInfo, err := oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName)
		if err != nil {
			return false, err
		}
		if portInfo.udnOpenPorts != pod.Annotations[util.UDNOpenPortsAnnotationName] {
			networkRole, err := oc.GetNetworkRole(pod)
			if err != nil {
				return false, err
			}
			if networkRole == ovntypes.NetworkRoleInfrastructure {
				if err := oc.setUDNPodOpenPorts(pod, portInfo.name); err != nil {
					return false, fmt.Errorf("failed to update UDN pod %s/%s open ports: %w", pod.Namespace, pod.Name, err)
				}
			}
		}
	}

	if liveMigratable {
		v4Subnets, v6Subnets := util.GetClusterSubnetsWithHostPrefix()
		return policyReconciled, kubevirt.EnsureDefaultNetworkForLocalMigratablePod(ctx, oc.watchFactory, oc.nbClient, oc.lsManager, pod, podAnnotation, append(v4Subnets, v6Subnets...))
	}

	return policyReconciled, nil
}

// ensureRemoteZonePod tries to set up remote zone pod bits required to interconnect it.
//   - For live-migratable VMs, ensures remote-zone pod-to-node routes
//
// It returns nil on success and error on failure; failure indicates the pod set up should be retried later.
func (oc *DefaultNetworkController) ensureRemoteZonePod(ctx context.Context, pod *corev1.Pod) error {
	if kubevirt.IsPodLiveMigratable(pod) {
		return kubevirt.EnsureRemoteZonePodAddressesToNodeRoute(ctx, oc.watchFactory, oc.nbClient, pod, oc.nodeName)
	}
	return nil
}

// removePod tries to tear down a pod. It returns nil on success and error on failure;
// failure indicates the pod tear down should be retried later.
func (oc *DefaultNetworkController) removePod(ctx context.Context, pod *corev1.Pod, portInfo *lpInfo) error {
	// Port setup can commit before a later step fails. That cache entry is
	// newer than the last successful reconcile, and may be the only record
	// of the port when the delete tombstone has no network annotation.
	if cached, err := oc.logicalPortCache.get(pod, ovntypes.DefaultNetworkName); err == nil && cached.podUID == pod.UID {
		portInfo = cached
	}

	if err := kubevirt.CleanUpLiveMigratablePod(ctx, oc.nbClient, oc.watchFactory, pod); err != nil {
		return err
	}

	// A failed target can leave a route to an IP that the source no
	// longer uses. Remove that route before either zone releases the IP.
	local := oc.isPodScheduledOnLocalNode(pod)
	routeZone := kubevirt.OvnRemoteZone
	if local {
		routeZone = kubevirt.OvnLocalZone
	}
	if err := kubevirt.CleanUpFailedLiveMigrationTargetPod(ctx, oc.nbClient, oc.watchFactory, pod, routeZone); err != nil {
		return fmt.Errorf("failed to clean up migration target %s/%s: %w", pod.Namespace, pod.Name, err)
	}

	if local {
		if err := oc.removeLocalZonePod(ctx, pod, portInfo); err != nil {
			return fmt.Errorf("failed to remove local-node pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
	} else if err := oc.removeRemoteZonePod(ctx, pod); err != nil {
		return fmt.Errorf("failed to remove remote-node pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	// Keep policy protection until port teardown succeeds.
	if err := oc.deletePodNetworkPolicyMembership(ctx, pod); err != nil {
		return fmt.Errorf("failed to delete network policy membership for pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}

	// Keep partial setup state available for retries until teardown succeeds.
	oc.logicalPortCache.remove(pod, ovntypes.DefaultNetworkName, ovntypes.DefaultNetworkName)
	return nil
}

// removeLocalZonePod tries to tear down a local zone pod. It returns nil on success and error on failure;
// failure indicates the pod tear down should be retried later.
func (oc *DefaultNetworkController) removeLocalZonePod(ctx context.Context, pod *corev1.Pod, portInfo *lpInfo) error {
	if config.Metrics.EnableScaleMetrics {
		start := time.Now()
		defer func() {
			duration := time.Since(start)
			metrics.RecordPodEvent("delete", duration)
		}()
	}
	if util.PodWantsHostNetwork(pod) {
		return nil
	}

	if err := oc.deleteLogicalPort(ctx, pod, portInfo); err != nil {
		return fmt.Errorf("deleteLogicalPort failed for pod %s: %w",
			getPodNamespacedName(pod), err)
	}

	return nil
}

// removeRemoteZonePod releases local addresses that no launcher still uses.
func (oc *DefaultNetworkController) removeRemoteZonePod(ctx context.Context, pod *corev1.Pod) error {
	if !kubevirt.IsPodLiveMigratable(pod) {
		return nil
	}
	// All launchers share the same IP owner. Serialize local reservations
	// with the check for inherited addresses and their release.
	return kubevirt.WithLiveMigrationVMLock(ctx, pod, func() error {
		ips, err := util.GetPodCIDRsWithFullMask(pod, oc.GetNetInfo(), nil)
		if err != nil && !errors.Is(err, util.ErrNoPodIPFound) {
			return fmt.Errorf("failed to get pod ips for the pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		switchName, local := kubevirt.ZoneContainsPodSubnet(oc.lsManager, ips)
		if !local {
			return nil
		}
		unused, err := kubevirt.UnsharedVMIPs(oc.watchFactory.PodCoreInformer().Lister(), pod, ips)
		if err != nil || len(unused) == 0 {
			return err
		}
		return oc.releasePodIPs(pod, ovntypes.DefaultNetworkName, &lpInfo{logicalSwitch: switchName, ips: unused})
	})
}

// WatchEgressNodes starts the watching of egress assignable nodes and calls
// back the appropriate handler logic.
func (oc *DefaultNetworkController) WatchEgressNodes() error {
	_, err := oc.retryEgressNodes.WatchResource()
	return err
}

// WatchEgressIP starts the watching of egressip resource and calls back the
// appropriate handler logic. It also initiates the other dedicated resource
// handlers for egress IP setup: namespaces, pods.
func (oc *DefaultNetworkController) WatchEgressIP() error {
	_, err := oc.retryEgressIPs.WatchResource()
	return err
}

func (oc *DefaultNetworkController) WatchEgressIPNamespaces() error {
	_, err := oc.retryEgressIPNamespaces.WatchResource()
	return err
}

func (oc *DefaultNetworkController) WatchEgressIPPods() error {
	_, err := oc.retryEgressIPPods.WatchResource()
	return err
}

// syncNodeGateway ensures a node's gateway router is configured
func (oc *DefaultNetworkController) syncNodeGateway(node *corev1.Node) error {
	// Read advertisement state once so that the gateway SNATs and isolation
	// configured in this pass agree with each other.
	isAdvertised := util.IsPodNetworkAdvertisedAtNode(oc, node.Name)
	gwConfig, err := oc.nodeGatewayConfig(node, isAdvertised)
	if err != nil {
		return fmt.Errorf("error getting gateway config for node %s: %v", node.Name, err)
	}

	if err := oc.newGatewayManager(node.Name).SyncGateway(node,
		gwConfig,
	); err != nil {
		return fmt.Errorf("error creating gateway for node %s: %v", node.Name, err)
	}

	if isAdvertised &&
		config.OVNKubernetesFeature.AdvertisedUDNIsolationMode == config.AdvertisedUDNIsolationModeStrict {
		return oc.addAdvertisedNetworkIsolation(node.Name)
	}
	return oc.deleteAdvertisedNetworkIsolation(node.Name)
}

// gatewayChanged compares the per-network gateway annotation between node
// revisions. Chassis changes are handled separately by callers that need them.
func gatewayChanged(oldNode, newNode *corev1.Node, oldState, newState *nodecontroller.NodeAnnotationState, netName string) bool {
	if oldState != nil && newState != nil {
		return nodecontroller.GatewayAnnotationChangedForNetworkWithState(oldState, newState, netName)
	}
	return oldNode.Annotations[util.OvnNodeL3GatewayConfig] != newNode.Annotations[util.OvnNodeL3GatewayConfig]
}

// hostCIDRsChanged compares old annotations to new and returns true if the something has changed.
func hostCIDRsChanged(oldNode, newNode *corev1.Node) bool {
	return util.NodeHostCIDRsAnnotationChanged(oldNode, newNode)
}

func primaryAddrChanged(oldNode, newNode *corev1.Node) bool {
	oldIP, _ := util.GetNodePrimaryIP(oldNode)
	newIP, _ := util.GetNodePrimaryIP(newNode)
	return oldIP != newIP
}

func nodeChassisChanged(oldNode, node *corev1.Node) bool {
	return util.NodeChassisIDAnnotationChanged(oldNode, node)
}

// nodeGatewayMTUSupportChanged returns true if annotation "k8s.ovn.org/gateway-mtu-support" on the node was updated.
func nodeGatewayMTUSupportChanged(oldNode, node *corev1.Node) bool {
	return oldNode.Annotations[util.OvnNodeGatewayMtuSupport] != node.Annotations[util.OvnNodeGatewayMtuSupport]
}

// shouldUpdateNode() determines if the ovn-kubernetes plugin should update the state of the node.
// ovn-kube should not perform an update if it does not assign a hostsubnet, or if you want to change
// whether or not ovn-kubernetes assigns a hostsubnet
func shouldUpdateNode(node, oldNode *corev1.Node) bool {
	newNoHostSubnet := util.NoHostSubnet(node)
	oldNoHostSubnet := util.NoHostSubnet(oldNode)

	if oldNoHostSubnet && newNoHostSubnet {
		return false
	}

	return true
}

func (oc *DefaultNetworkController) StartServiceController(_ context.Context, wg *sync.WaitGroup, runRepair bool) error {
	useLBGroups := oc.clusterLoadBalancerGroupUUID != ""
	// use 5 workers like most of the kubernetes controllers in the
	// kubernetes controller-manager
	err := oc.svcController.Run(5, oc.stopChan, wg, runRepair, useLBGroups, oc.svcTemplateSupport)
	if err != nil {

		return fmt.Errorf("error running OVN-Kubernetes Services controller: %v", err)
	}
	return nil
}

// InitEgressServiceZoneController wires the zone controller to shared informers
// and the default network routing and address-set operations.
func (oc *DefaultNetworkController) InitEgressServiceZoneController() (*egresssvc_zone.Controller, error) {
	// If the EgressIP controller is enabled it will take care of creating the
	// "no reroute" policies - we can pass "noop" functions to the egress service controller.
	initClusterEgressPolicies := func(_ libovsdbclient.Client, _ addressset.AddressSetFactory, _ util.NetInfo, _ []*net.IPNet, _, _ string) error {
		return nil
	}
	ensureNodeNoReroutePolicies := func(_ libovsdbclient.Client, _ addressset.AddressSetFactory, _, _, _ string, _ addressset.AddressSet, _, _ bool) error {
		return nil
	}
	// used only when IC=true
	createDefaultNodeRouteToExternal := func(_ libovsdbclient.Client, _, _ string, _ []config.CIDRNetworkEntry, _ []*net.IPNet) error {
		return nil
	}

	if !config.OVNKubernetesFeature.EnableEgressIP {
		initClusterEgressPolicies = func(nbClient libovsdbclient.Client, addressSetFactory addressset.AddressSetFactory,
			ni util.NetInfo, clusterSubnets []*net.IPNet, controllerName, routerName string) error {
			clusterNodeIPsAddrSetDbIDs, err := oc.addressSetManager.EnsureClusterNodeIPsAddressSet(addresssetmanager.ClusterNodeIPsEgressServiceBackRef)
			if err != nil {
				return fmt.Errorf("failed to ensure cluster node IP address set for EgressService: %w", err)
			}
			return InitClusterEgressPolicies(nbClient, addressSetFactory, ni, clusterSubnets, controllerName, routerName, clusterNodeIPsAddrSetDbIDs)
		}
		ensureNodeNoReroutePolicies = func(nbClient libovsdbclient.Client, addressSetFactory addressset.AddressSetFactory,
			network, router, controller string, clusterNodesAddressSets addressset.AddressSet, v4, v6 bool) error {
			return ensureDefaultNoRerouteNodePolicies(nbClient, addressSetFactory, network, router, controller, clusterNodesAddressSets, v4, v6)
		}
		createDefaultNodeRouteToExternal = libovsdbutil.CreateDefaultRouteToExternal
	}

	return egresssvc_zone.NewController(oc.GetNetInfo(), ovntypes.DefaultNetworkControllerName, oc.client, oc.nbClient, oc.addressSetFactory,
		oc.addressSetManager, initClusterEgressPolicies, ensureNodeNoReroutePolicies,
		createDefaultNodeRouteToExternal,
		oc.stopChan, oc.watchFactory.EgressServiceInformer(), oc.watchFactory.ServiceCoreInformer(),
		oc.watchFactory.EndpointSliceCoreInformer(),
		oc.watchFactory.NodeCoreInformer(), oc.watchFactory.PodCoreInformer(), oc.nodeName)
}

func (oc *DefaultNetworkController) newANPController() error {
	var err error
	oc.anpController, err = anpcontroller.NewController(
		ovntypes.DefaultNetworkControllerName,
		oc.nbClient,
		oc.kube.ANPClient,
		oc.watchFactory.ANPInformer(),
		oc.watchFactory.BANPInformer(),
		oc.watchFactory.NamespaceCoreInformer(),
		oc.watchFactory.PodCoreInformer(),
		oc.watchFactory.NodeCoreInformer(),
		oc.addressSetFactory,
		oc.nodeName,
		oc.recorder,
		oc.observManager,
	)
	return err
}

func (oc *DefaultNetworkController) newNetworkConnectController() error {
	oc.networkConnectController = networkconnectcontroller.NewController(
		oc.nodeName,
		oc.nbClient,
		oc.watchFactory,
		oc.networkManager,
	)
	return nil
}
