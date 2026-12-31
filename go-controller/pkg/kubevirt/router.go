// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package kubevirt

import (
	"context"
	"errors"
	"fmt"

	kubevirtv1 "kubevirt.io/api/core/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	listersv1 "k8s.io/client-go/listers/core/v1"
	utilnet "k8s.io/utils/net"
	"k8s.io/utils/ptr"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/generator/udn"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	logicalswitchmanager "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/logical_switch_manager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// DeleteRoutingForMigratedPodWithZone deletes migrated-pod routes and policies for the specified OVN zone.
func DeleteRoutingForMigratedPodWithZone(ctx context.Context, nbClient libovsdbclient.Client, pod *corev1.Pod, zone string) error {
	vmDescription, err := NewVMDescriptionFromPod(pod)
	if err != nil {
		return err
	}
	if vmDescription == nil {
		return nil
	}
	predicate := func(itemExternalIDs map[string]string) bool {
		containsZone := true
		if zone != "" {
			containsZone = itemExternalIDs[OvnZoneExternalIDKey] == zone
		}
		return containsZone && externalIDsContainsVM(itemExternalIDs, ptr.To(vmDescription.Key()))
	}
	return deleteVMRouting(ctx, nbClient, predicate)
}

// A failed route deletion must not prevent cleanup of independent policies.
func deleteVMRouting(ctx context.Context, nbClient libovsdbclient.Client, matches func(map[string]string) bool) error {
	routeErr := libovsdbops.DeleteLogicalRouterStaticRoutesWithPredicateAndContext(ctx, nbClient, types.OVNClusterRouter,
		func(route *nbdb.LogicalRouterStaticRoute) bool { return matches(route.ExternalIDs) })
	if routeErr != nil {
		routeErr = fmt.Errorf("failed to delete migration routes: %w", routeErr)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(routeErr, err)
	}

	policyErr := libovsdbops.DeleteLogicalRouterPoliciesWithContext(ctx, nbClient, types.OVNClusterRouter,
		func(policy *nbdb.LogicalRouterPolicy) bool { return matches(policy.ExternalIDs) })
	if policyErr != nil {
		policyErr = fmt.Errorf("failed to delete migration policies: %w", policyErr)
	}
	return errors.Join(routeErr, policyErr)
}

// DeleteRoutingForMigratedPod deletes migrated-pod routes and policies across all OVN zones.
func DeleteRoutingForMigratedPod(ctx context.Context, nbClient libovsdbclient.Client, pod *corev1.Pod) error {
	return DeleteRoutingForMigratedPodWithZone(ctx, nbClient, pod, "")
}

// EnsureDefaultNetworkForLocalMigratablePod reconciles default-network routing
// for a local live-migratable pod and refreshes its IPv4 gateway neighbor entry
// when the migration target is ready.
func EnsureDefaultNetworkForLocalMigratablePod(ctx context.Context, watchFactory *factory.WatchFactory, nbClient libovsdbclient.Client,
	lsManager *logicalswitchmanager.LogicalSwitchManager, pod *corev1.Pod, podAnnotation *util.PodAnnotation, clusterSubnets []config.CIDRNetworkEntry) error {
	return WithLiveMigrationVMLock(ctx, pod, func() error {
		if err := ensureLocalZonePodAddressesToNodeRoute(ctx, watchFactory, nbClient, lsManager, pod, podAnnotation, types.DefaultNetworkName, clusterSubnets); err != nil {
			return fmt.Errorf("failed ensuring local-zone migration routes for pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if config.IPv4Mode {
			return reconcileIPv4GatewayForMigratablePod(watchFactory, pod)
		}
		return nil
	})
}

// ensureLocalZonePodAddressesToNodeRoute adds static routes to the ovn_cluster_router logical router
// so VM traffic works as expected after live migration when the pod is running in the local zone.
//
// Following is the list of NB logical resources created:
//
//   - static route with cluster wide CIDR as src-ip prefix and nexthop GR; it has less
//     priority than route to use overlay in case of pod to pod communication
//   - static route with VM ip as dst-ip prefix and output port the LRP pointing to the VM's node switch
func ensureLocalZonePodAddressesToNodeRoute(ctx context.Context, watchFactory *factory.WatchFactory, nbClient libovsdbclient.Client,
	lsManager *logicalswitchmanager.LogicalSwitchManager, pod *corev1.Pod, podAnnotation *util.PodAnnotation, nadKey string, clusterSubnets []config.CIDRNetworkEntry) error {
	current, err := virtualMachinePodReadyForRouting(watchFactory.PodCoreInformer().Lister(), pod)
	if err != nil {
		return err
	}
	if current == nil {
		return nil
	}
	pod = current
	if podAnnotation == nil {
		podAnnotation, err = util.UnmarshalPodAnnotation(pod.Annotations, nadKey)
		if err != nil {
			return fmt.Errorf("failed reading local pod annotation: %v", err)
		}
	}

	nodeOwningSubnet, _ := ZoneContainsPodSubnet(lsManager, podAnnotation.IPs)
	vmRunningAtNodeOwningSubnet := nodeOwningSubnet == pod.Spec.NodeName
	if vmRunningAtNodeOwningSubnet {
		// Point to point routing is no longer needed if vm
		// is running at the node that owns the subnet
		if err := DeleteRoutingForMigratedPod(ctx, nbClient, pod); err != nil {
			return fmt.Errorf("failed configuring pod routing when deleting stale static routes or policies for pod %s/%s: %w", pod.Namespace, pod.Name, err)
		}
		return nil
	}

	// NOTE: EIP & ESVC use same route and if this is already present thanks to
	// those features, this will be a no-op.
	node, err := watchFactory.GetNode(pod.Spec.NodeName)
	if err != nil {
		return fmt.Errorf("failed getting to list node %q for pod %s/%s: %w", pod.Spec.NodeName, pod.Namespace, pod.Name, err)
	}
	gatewayIPs, err := udn.GetGWRouterIPs(node, &util.DefaultNetInfo{})
	if err != nil {
		return fmt.Errorf("failed to get default network gateway router join IPs for node %q: %w", node.Name, err)
	}
	if err := libovsdbutil.CreateDefaultRouteToExternalWithContext(ctx, nbClient, types.OVNClusterRouter,
		types.GWRouterPrefix+pod.Spec.NodeName, clusterSubnets, gatewayIPs); err != nil {
		return err
	}

	for _, podIP := range podAnnotation.IPs {
		podAddress := podIP.IP.String()
		vmDescription, err := NewVMDescriptionFromPod(pod)
		if err != nil {
			return err
		}
		if vmDescription == nil {
			return nil
		}

		// Add a route for reroute ingress traffic to the VM port since
		// the subnet is alien to ovn_cluster_router
		defaultNetInfo := &util.DefaultNetInfo{}
		outputPort := defaultNetInfo.GetNetworkScopedRouterToSwitchPortName(pod.Spec.NodeName)
		ingressRoute := nbdb.LogicalRouterStaticRoute{
			IPPrefix:   podAddress,
			Nexthop:    podAddress,
			Policy:     &nbdb.LogicalRouterStaticRoutePolicyDstIP,
			OutputPort: &outputPort,
			ExternalIDs: map[string]string{
				OvnZoneExternalIDKey:         OvnLocalZone,
				VirtualMachineExternalIDsKey: vmDescription.Key().Name,
				NamespaceExternalIDsKey:      pod.Namespace,
				types.NodeExternalID:         pod.Spec.NodeName,
			},
		}
		if err := libovsdbops.CreateOrReplaceLogicalRouterStaticRouteWithContext(ctx, nbClient, types.OVNClusterRouter, &ingressRoute, func(item *nbdb.LogicalRouterStaticRoute) bool {
			matches := item.IPPrefix == ingressRoute.IPPrefix && item.Policy != nil && *item.Policy == *ingressRoute.Policy
			return matches
		}); err != nil {
			return fmt.Errorf("failed adding static route: %w", err)
		}
	}
	return nil
}

func reconcileIPv4GatewayForMigratablePod(watchFactory *factory.WatchFactory, pod *corev1.Pod) error {
	status, err := DiscoverLiveMigrationStatus(watchFactory.PodCoreInformer().Lister(), pod)
	if err != nil {
		return fmt.Errorf("failed discovering live migration status for pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	if status == nil || !status.IsTarget(pod) {
		return nil
	}
	r := NewClusterDefaultNetworkGatewayAnnouncer(types.K8sMgmtIntfName)
	if err := r.AnnounceIPv4AfterLiveMigration(status); err != nil {
		return fmt.Errorf("failed reconciling IPv4 gateway after live migration for pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return nil
}

// EnsureRemoteZonePodAddressesToNodeRoute adds static routes when a live
// migrated pod belongs to a remote zone, sending traffic over the transit switch
// port of the node where the pod is running:
//   - A dst-ip with live migrated pod ip as prefix and nexthop the pod's
//     current node transit switch port.
func EnsureRemoteZonePodAddressesToNodeRoute(ctx context.Context, watchFactory *factory.WatchFactory, nbClient libovsdbclient.Client, pod *corev1.Pod, localNodeName string) error {
	return WithLiveMigrationVMLock(ctx, pod, func() error {
		return ensureRemoteZonePodAddressesToNodeRouteLocked(ctx, watchFactory, nbClient, pod, localNodeName)
	})
}

func ensureRemoteZonePodAddressesToNodeRouteLocked(ctx context.Context, watchFactory *factory.WatchFactory, nbClient libovsdbclient.Client, pod *corev1.Pod, localNodeName string) error {
	current, err := virtualMachinePodReadyForRouting(watchFactory.PodCoreInformer().Lister(), pod)
	if err != nil {
		return err
	}
	if current == nil {
		return nil
	}
	pod = current
	podAnnotation, err := util.UnmarshalPodAnnotation(pod.Annotations, types.DefaultNetworkName)
	if err != nil {
		return fmt.Errorf("failed reading remote pod annotation: %v", err)
	}
	// The source may resume routing while a replacement is preparing locally.
	// Preserve DHCP used by live launchers even if migration status changed.
	if err := deleteUnusedDefaultNetworkDHCPOptions(ctx, watchFactory, nbClient, pod, localNodeName); err != nil {
		return err
	}

	vmRunningAtNodeOwningSubnet, err := nodeContainsPodSubnet(watchFactory, pod.Spec.NodeName, podAnnotation, types.DefaultNetworkName)
	if err != nil {
		return err
	}
	if vmRunningAtNodeOwningSubnet {
		// Point to point routing is no longer needed if vm
		// is running at the node with VM's subnet
		if err := DeleteRoutingForMigratedPod(ctx, nbClient, pod); err != nil {
			return err
		}
		return nil
	} else {
		// Since we are at remote zone we should not have local zone point to
		// to point routing
		if err := DeleteRoutingForMigratedPodWithZone(ctx, nbClient, pod, OvnLocalZone); err != nil {
			return err
		}
	}

	node, err := watchFactory.GetNode(pod.Spec.NodeName)
	if err != nil {
		return err
	}
	transitSwitchPortAddrs, err := util.ParseNodeTransitSwitchPortAddrs(node)
	if err != nil {
		return err
	}
	vmDescription, err := NewVMDescriptionFromPod(pod)
	if err != nil {
		return err
	}
	if vmDescription == nil {
		return nil
	}
	for _, podIP := range podAnnotation.IPs {
		ipFamily := utilnet.IPFamilyOfCIDR(podIP)
		transitSwitchPortAddr, err := util.MatchFirstIPNetFamily(ipFamily == utilnet.IPv6, transitSwitchPortAddrs)
		if err != nil {
			return err
		}
		route := nbdb.LogicalRouterStaticRoute{
			IPPrefix: podIP.IP.String(),
			Nexthop:  transitSwitchPortAddr.IP.String(),
			Policy:   &nbdb.LogicalRouterStaticRoutePolicyDstIP,
			ExternalIDs: map[string]string{
				OvnZoneExternalIDKey:         OvnRemoteZone,
				VirtualMachineExternalIDsKey: vmDescription.Key().Name,
				NamespaceExternalIDsKey:      pod.Namespace,
				types.NodeExternalID:         pod.Spec.NodeName,
			},
		}
		if err := libovsdbops.CreateOrReplaceLogicalRouterStaticRouteWithContext(ctx, nbClient, types.OVNClusterRouter, &route, func(item *nbdb.LogicalRouterStaticRoute) bool {
			matches := item.IPPrefix == route.IPPrefix && item.Policy != nil && *item.Policy == *route.Policy
			return matches
		}); err != nil {
			return fmt.Errorf("failed adding static route to remote pod: %w", err)
		}
	}
	return nil
}

func virtualMachinePodReadyForRouting(podLister listersv1.PodLister, pod *corev1.Pod) (*corev1.Pod, error) {
	if util.PodWantsHostNetwork(pod) || !IsPodLiveMigratable(pod) {
		return nil, nil
	}
	current, err := podLister.Pods(pod.Namespace).Get(pod.Name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if current.UID != pod.UID || util.PodCompleted(current) {
		return nil, nil
	}
	vm, err := NewVMDescriptionFromPod(current)
	if err != nil || vm == nil {
		return nil, err
	}
	vmPods, err := vm.OwnedPods(podLister)
	if err != nil {
		return nil, err
	}
	// The target may fail or be replaced between Get and List. Decide both
	// its readiness and migration role from the same immutable list snapshot.
	current = nil
	for _, vmPod := range vmPods {
		if vmPod.UID == pod.UID {
			current = vmPod
			break
		}
	}
	if current == nil || util.PodCompleted(current) {
		return nil, nil
	}
	pod = current
	migration, err := discoverLiveMigrationStatus(vmPods)
	if err != nil {
		return nil, err
	}
	if migration != nil && migration.SourcePod != nil && migration.SourcePod.UID == pod.UID {
		// Source and target can have the same creation timestamp. Once the
		// target is ready, a source replay must not take the routes back.
		if migration.State == LiveMigrationFailed || !isPodReadyForRouting(migration.TargetPod) {
			return pod, nil
		}
		return nil, nil
	}
	for _, vmPod := range vmPods {
		if vmPod.CreationTimestamp.After(pod.CreationTimestamp.Time) {
			return nil, nil
		}
	}
	if isPodReadyForRouting(pod) {
		return pod, nil
	}
	return nil, nil
}

func isPodReadyForRouting(pod *corev1.Pod) bool {
	// When a virtual machine starts up, this
	// label signals from KubeVirt that the VM is
	// ready to receive traffic.
	targetNode := pod.Labels[kubevirtv1.NodeNameLabel]

	// This annotation only appears on live migration scenarios and it signals
	// that target VM pod is ready to receive traffic so we can route
	// traffic to it.
	targetReadyTimestamp := pod.Annotations[kubevirtv1.MigrationTargetReadyTimestamp]

	// VM is ready to receive traffic
	return util.PodScheduled(pod) && (targetNode == pod.Spec.NodeName || targetReadyTimestamp != "")
}
