// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"strings"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	utilnet "k8s.io/utils/net"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	hotypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/hybrid-overlay/pkg/types"
	houtil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/hybrid-overlay/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbutil "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	ovntypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

// Older controllers used this valid node name as the key for a shared subnet.
const legacyHybridClusterKey = "cluster"

// handleHybridOverlayPort reconciles the node's overlay port with OVN.
// It needs to handle the following cases:
//   - no subnet allocated: unset MAC annotation
//   - no MAC annotation, no lsp: configure lsp, set annotation
//   - annotation, no lsp: configure lsp
//   - annotation, lsp: ensure lsp matches annotation
//   - no annotation, lsp: set annotation from lsp
func (oc *DefaultNetworkController) handleHybridOverlayPort(node *corev1.Node, annotator kube.Annotator) error {
	var err error
	var annotationMAC, portMAC net.HardwareAddr
	var drIP net.IP
	portName := util.GetHybridOverlayPortName(node.Name)

	// retrieve mac annotation
	am, annotationOK := node.Annotations[hotypes.HybridOverlayDRMAC]
	if annotationOK {
		annotationMAC, err = net.ParseMAC(am)
		if err != nil {
			klog.Errorf("MAC annotation %s on node %s is invalid, ignoring.", annotationMAC, node.Name)
			annotationOK = false
		}
	}

	// no subnet allocated? unset mac annotation, be done.
	subnets, err := util.ParseNodeHostSubnetAnnotation(node, ovntypes.DefaultNetworkName)
	if subnets == nil || err != nil {
		// No subnet allocated yet; clean up
		klog.V(5).Infof("No subnet allocation yet for %s", node.Name)
		if annotationOK {
			if err := oc.deleteHybridOverlayPort(node); err != nil {
				return err
			}
			annotator.Delete(hotypes.HybridOverlayDRMAC)
		}
		return nil
	}

	// Retrieve port MAC address; if the port isn't set up, portMAC will be nil
	lsp := &nbdb.LogicalSwitchPort{Name: portName}
	lsp, err = libovsdbops.GetLogicalSwitchPort(oc.nbClient, lsp)
	if err == nil {
		portMAC, _, _ = libovsdbutil.ExtractPortAddresses(lsp)
	}

	// compare port configuration to annotation MAC, reconcile as needed
	lspOK := false

	if drIP = net.ParseIP(node.Annotations[hotypes.HybridOverlayDRIP]); drIP == nil {
		return fmt.Errorf("cannot set up hybrid overlay ports, distributed router ip is nil")
	}
	// nothing allocated, allocate mac from HybridOverlayDRIP
	if portMAC == nil && annotationMAC == nil {
		portMAC = util.IPAddrToHWAddr(drIP)
		annotationMAC = portMAC
		klog.V(5).Infof("Allocating MAC %s to node %s", portMAC.String(), node.Name)
	} else if portMAC == nil && annotationMAC != nil { // annotation, no port
		portMAC = annotationMAC
	} else if portMAC != nil && annotationMAC == nil { // port, no annotation
		lspOK = true
		annotationMAC = portMAC
	} else if portMAC != nil && annotationMAC != nil { // port & annotation: anno wins
		if portMAC.String() != annotationMAC.String() {
			klog.V(2).Infof("Warning: node %s lsp %s has mismatching hybrid port mac, correcting", node.Name, portName)
			portMAC = annotationMAC
		} else {
			lspOK = true
		}
	}

	// we need to setup a reroute policy for hybrid overlay subnet
	// this is so hybrid pod -> service -> hybrid endpoint will reroute to the DR IP
	if err := oc.setupHybridLRPolicySharedGw(subnets, node.Name, portMAC, drIP); err != nil {
		return fmt.Errorf("unable to setup Hybrid Subnet Logical Route Policy for node: %s, error: %w",
			node.Name, err)
	}

	if !lspOK {
		klog.Infof("Creating / updating node %s hybrid overlay port with mac %s", node.Name, portMAC.String())

		// create / update lsps
		lsp := nbdb.LogicalSwitchPort{
			Name:      portName,
			Addresses: []string{portMAC.String()},
		}
		sw := nbdb.LogicalSwitch{Name: oc.GetNetworkScopedSwitchName(node.Name)}

		err := libovsdbops.CreateOrUpdateLogicalSwitchPortsOnSwitch(oc.nbClient, &sw, &lsp)
		if err != nil {
			return fmt.Errorf("failed to add hybrid overlay port %+v for node %s: %w", lsp, node.Name, err)
		}
		for _, subnet := range subnets {
			if err := libovsdbutil.UpdateNodeSwitchExcludeIPs(oc.nbClient, oc.GetNetworkScopedK8sMgmtIntfName(node.Name), oc.GetNetworkScopedSwitchName(node.Name), node.Name, subnet, oc.GetNodeManagementIP(subnet)); err != nil {
				return err
			}
		}
	}

	if !annotationOK {
		klog.Infof("Setting node %s hybrid overlay mac annotation to %s", node.Name, annotationMAC.String())
		if err := annotator.Set(hotypes.HybridOverlayDRMAC, portMAC.String()); err != nil {
			return fmt.Errorf("failed to set node %s hybrid overlay DRMAC annotation: %v", node.Name, err)
		}
	}

	return nil
}

func (oc *DefaultNetworkController) deleteHybridOverlayPort(node *corev1.Node) error {
	portName := util.GetHybridOverlayPortName(node.Name)
	lsp := nbdb.LogicalSwitchPort{Name: portName}
	if _, err := libovsdbops.GetLogicalSwitchPort(oc.nbClient, &lsp); err != nil {
		if !errors.Is(err, libovsdbclient.ErrNotFound) {
			return fmt.Errorf("failed to get logical switch port for hybrid overlay port %s, err: %v", portName, err)
		}
	} else {
		sw := nbdb.LogicalSwitch{Name: oc.GetNetworkScopedSwitchName(node.Name)}
		klog.Infof("Removing node %s hybrid overlay port", node.Name)
		if err := libovsdbops.DeleteLogicalSwitchPorts(oc.nbClient, &sw, &lsp); err != nil {
			return err
		}
	}
	if err := oc.removeHybridLRPolicySharedGW(node); err != nil {
		return err
	}
	return nil
}

func (oc *DefaultNetworkController) setupHybridLRPolicySharedGw(nodeSubnets []*net.IPNet, nodeName string, portMac net.HardwareAddr, drIPs net.IP) error {
	klog.Infof("Setting up logical route policy for hybrid subnet on node: %s", nodeName)
	var L3Prefix string
	for _, nodeSubnet := range nodeSubnets {
		if utilnet.IsIPv6CIDR(nodeSubnet) {
			L3Prefix = "ip6"
		} else {
			L3Prefix = "ip4"
		}
		hybridCIDRs := map[string]*net.IPNet{}
		if len(config.HybridOverlay.ClusterSubnets) > 0 {
			for _, hybridSubnet := range config.HybridOverlay.ClusterSubnets {
				if utilnet.IsIPv6CIDR(hybridSubnet.CIDR) == utilnet.IsIPv6CIDR(nodeSubnet) {
					// An empty key cannot collide with a node name.
					hybridCIDRs[""] = hybridSubnet.CIDR
					break
				}
			}
		} else {
			// In cases of OpenShift SDN live migration, where config.HybridOverlay.ClusterSubnets is not provided, we
			// use the host subnets allocated by OpenShiftSDN as the hybrid-overlay-node-subnet and set up hybrid
			// overlay routes/policies to these subnets.
			nodes, err := oc.watchFactory.GetNodes()
			if err != nil {
				return err
			}
			for _, node := range nodes {
				node := *node
				if util.NoHostSubnet(&node) {
					if subnet, _ := houtil.ParseHybridOverlayHostSubnet(&node); subnet != nil {
						hybridCIDRs[node.Name] = subnet
					}
				}
			}
		}

		for hoNodeName, hybridCIDR := range hybridCIDRs {
			if utilnet.IsIPv6CIDR(hybridCIDR) != utilnet.IsIPv6CIDR(nodeSubnet) {
				// skip if the IP family is not match
				continue
			}
			drIP := drIPs
			matchStr := fmt.Sprintf(`inport == "%s%s" && %s.dst == %s`,
				ovntypes.RouterToSwitchPrefix, nodeName, L3Prefix, hybridCIDR)

			source := ovntypes.HybridSubnetPrefix + nodeName
			name := source
			if hoNodeName != "" {
				name += ":" + hoNodeName
				// The source can see a new destination before its first event.
				// Preserve any previous subnet until the destination reconciles.
				if _, known := oc.hybridOverlaySubnets[hoNodeName]; !known {
					oc.hybridOverlaySubnets[hoNodeName] = hybridCIDR.String()
				}
			}
			// Reuse a working route and policy written before a destination
			// named "cluster" had a suffix. New records always use the suffix.
			legacy := hoNodeName == legacyHybridClusterKey
			// Logic route policy to steer packet from pod to hybrid overlay nodes
			logicalRouterPolicy := nbdb.LogicalRouterPolicy{
				Priority: ovntypes.HybridOverlaySubnetPriority,
				ExternalIDs: map[string]string{
					"name": name,
				},
				Action:   nbdb.LogicalRouterPolicyActionReroute,
				Nexthops: []string{drIP.String()},
				Match:    matchStr,
			}

			if err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicate(oc.nbClient, ovntypes.OVNClusterRouter, &logicalRouterPolicy, func(item *nbdb.LogicalRouterPolicy) bool {
				return item.Priority == logicalRouterPolicy.Priority &&
					(item.ExternalIDs["name"] == name || (legacy && item.ExternalIDs["name"] == source && item.Match == matchStr))
			}, &logicalRouterPolicy.Nexthops, &logicalRouterPolicy.Match, &logicalRouterPolicy.Action); err != nil {
				return fmt.Errorf("failed to add policy route '%s' for host %q on %s , error: %w", matchStr, nodeName, ovntypes.OVNClusterRouter, err)
			}

			smb := &nbdb.StaticMACBinding{
				LogicalPort:        oc.GetNetworkScopedRouterToSwitchPortName(nodeName),
				MAC:                portMac.String(),
				IP:                 drIP.String(),
				OverrideDynamicMAC: true,
			}
			if err := libovsdbops.CreateOrUpdateStaticMacBinding(oc.nbClient, smb); err != nil {
				return fmt.Errorf("failed to create MAC Binding for hybrid overlay: %v", err)
			}

			// Logic route policy to steer packet from external to nodePort service backed by non-ovnkube pods to hybrid overlay nodes
			gwLRPIfAddrs, err := libovsdbutil.GetLRPAddrs(oc.nbClient, ovntypes.GWRouterToJoinSwitchPrefix+oc.GetNetworkScopedGWRouterName(nodeName))
			if err != nil {
				return err
			}
			gwLRPIfAddr, err := util.MatchFirstIPNetFamily(utilnet.IsIPv6CIDR(hybridCIDR), gwLRPIfAddrs)
			if err != nil {
				return err
			}
			grMatchStr := fmt.Sprintf(`%s.src == %s && %s.dst == %s`,
				L3Prefix, gwLRPIfAddr.IP.String(), L3Prefix, hybridCIDR)
			grLogicalRouterPolicy := nbdb.LogicalRouterPolicy{
				Priority: ovntypes.HybridOverlaySubnetPriority,
				ExternalIDs: map[string]string{
					"name": ovntypes.HybridSubnetPrefix + nodeName + ovntypes.HybridOverlayGRSubfix,
				},
				Action:   nbdb.LogicalRouterPolicyActionReroute,
				Nexthops: []string{drIP.String()},
				Match:    grMatchStr,
			}

			if err := libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicate(oc.nbClient, ovntypes.OVNClusterRouter, &grLogicalRouterPolicy, func(item *nbdb.LogicalRouterPolicy) bool {
				return item.Priority == grLogicalRouterPolicy.Priority &&
					item.ExternalIDs["name"] == grLogicalRouterPolicy.ExternalIDs["name"]
			}, &grLogicalRouterPolicy.Nexthops, &grLogicalRouterPolicy.Match, &grLogicalRouterPolicy.Action); err != nil {
				return fmt.Errorf("failed to add policy route '%s' for host %q on %s , error: %w", matchStr, nodeName, ovntypes.OVNClusterRouter, err)
			}
			klog.Infof("Created hybrid overlay logical route policies for node %s", nodeName)

			// Static route to steer packets from external to nodePort service backed by pods on hybrid overlay node.
			// This route is to used for triggering above route policy
			clusterRouterStaticRoutes := nbdb.LogicalRouterStaticRoute{
				IPPrefix: hybridCIDR.String(),
				Nexthop:  drIP.String(),
				ExternalIDs: map[string]string{
					"name": name,
				},
			}
			if err := libovsdbops.CreateOrReplaceLogicalRouterStaticRouteWithPredicate(oc.nbClient,
				ovntypes.OVNClusterRouter, &clusterRouterStaticRoutes,
				func(item *nbdb.LogicalRouterStaticRoute) bool {
					return item.IPPrefix == clusterRouterStaticRoutes.IPPrefix &&
						(item.ExternalIDs["name"] == name || (legacy && item.ExternalIDs["name"] == source)) &&
						libovsdbops.PolicyEqualPredicate(clusterRouterStaticRoutes.Policy, item.Policy)
				}, &clusterRouterStaticRoutes.Nexthop); err != nil {
				return fmt.Errorf("failed to add policy route static '%s %s' for on %s , error: %w",
					clusterRouterStaticRoutes.IPPrefix, clusterRouterStaticRoutes.Nexthop,
					ovntypes.OVNClusterRouter, err)
			}
			klog.Infof("Created hybrid overlay logical route static route at cluster router for node %s", nodeName)

			// Static route to steer packets from external to nodePort service backed by pods on hybrid overlay node to cluster router.
			drLRPIfAddrs, err := libovsdbutil.GetLRPAddrs(oc.nbClient, ovntypes.GWRouterToJoinSwitchPrefix+ovntypes.OVNClusterRouter)
			if err != nil {
				return err
			}
			drLRPIfAddr, err := util.MatchFirstIPNetFamily(utilnet.IsIPv6CIDR(hybridCIDR), drLRPIfAddrs)
			if err != nil {
				return fmt.Errorf("failed to match cluster router join interface IPs: %v, err: %v", drLRPIfAddr, err)
			}
			nodeGWRouterStaticRoutes := nbdb.LogicalRouterStaticRoute{
				IPPrefix: hybridCIDR.String(),
				Nexthop:  drLRPIfAddr.IP.String(),
				ExternalIDs: map[string]string{
					"name": ovntypes.HybridSubnetPrefix + nodeName + ovntypes.HybridOverlayGRSubfix,
				},
			}
			if err := libovsdbops.CreateOrReplaceLogicalRouterStaticRouteWithPredicate(oc.nbClient,
				oc.GetNetworkScopedGWRouterName(nodeName), &nodeGWRouterStaticRoutes,
				func(item *nbdb.LogicalRouterStaticRoute) bool {
					return item.IPPrefix == nodeGWRouterStaticRoutes.IPPrefix &&
						item.ExternalIDs["name"] == nodeGWRouterStaticRoutes.ExternalIDs["name"] &&
						libovsdbops.PolicyEqualPredicate(nodeGWRouterStaticRoutes.Policy, item.Policy)
				}, &nodeGWRouterStaticRoutes.Nexthop); err != nil {
				return fmt.Errorf("failed to add policy route static '%s %s' for on %s , error: %w",
					nodeGWRouterStaticRoutes.IPPrefix, nodeGWRouterStaticRoutes.Nexthop,
					oc.GetNetworkScopedGWRouterName(nodeName), err)
			}
			klog.Infof("Created hybrid overlay logical route static route at gateway router for node %s", nodeName)
		}
	}
	return nil
}

func (oc *DefaultNetworkController) removeHybridLRPolicySharedGW(node *corev1.Node) error {
	var errs []error
	nodeName := node.Name
	name := ovntypes.HybridSubnetPrefix + nodeName

	if err := libovsdbops.DeleteLogicalRouterPoliciesWithPredicate(oc.nbClient, ovntypes.OVNClusterRouter, func(item *nbdb.LogicalRouterPolicy) bool {
		if item.Priority != ovntypes.HybridOverlaySubnetPriority {
			return false
		}
		// A node ending in -gr shares its base name with another node's gateway
		// policy. Both live on the cluster router, so distinguish their matches.
		if item.ExternalIDs["name"] == name || strings.HasPrefix(item.ExternalIDs["name"], name+":") {
			return strings.HasPrefix(item.Match, fmt.Sprintf(`inport == "%s%s" && `, ovntypes.RouterToSwitchPrefix, nodeName))
		}
		return item.ExternalIDs["name"] == name+ovntypes.HybridOverlayGRSubfix &&
			(strings.HasPrefix(item.Match, "ip4.src == ") || strings.HasPrefix(item.Match, "ip6.src == "))
	}); err != nil && !errors.Is(err, libovsdbclient.ErrNotFound) {
		errs = append(errs, fmt.Errorf("failed to delete policy %s from %s, error: %w", name, ovntypes.OVNClusterRouter, err))
	}

	// Gateway and cluster routes can have colliding names for different nodes.
	// Match each name only on the router where that route is created.
	gateway := oc.GetNetworkScopedGWRouterName(nodeName)
	if err := libovsdbops.DeleteLogicalRouterStaticRoutesWithPredicate(oc.nbClient, gateway, func(item *nbdb.LogicalRouterStaticRoute) bool {
		return item.ExternalIDs["name"] == name+ovntypes.HybridOverlayGRSubfix
	}); err != nil && !errors.Is(err, libovsdbclient.ErrNotFound) {
		errs = append(errs, fmt.Errorf("failed to delete static route %s from %s, error: %w", name+ovntypes.HybridOverlayGRSubfix, gateway, err))
	}
	if err := libovsdbops.DeleteLogicalRouterStaticRoutesWithPredicate(oc.nbClient, ovntypes.OVNClusterRouter, func(item *nbdb.LogicalRouterStaticRoute) bool {
		return item.ExternalIDs["name"] == name ||
			strings.HasPrefix(item.ExternalIDs["name"], name+":")
	}); err != nil && !errors.Is(err, libovsdbclient.ErrNotFound) {
		errs = append(errs, fmt.Errorf("failed to delete static route %s from %s, error: %w", name, ovntypes.OVNClusterRouter, err))
	}

	// Hybrid-overlay bindings belong to this node's cluster-router port. Match
	// the port so cleanup also removes bindings whose IP annotations were lost.
	portName := oc.GetNetworkScopedRouterToSwitchPortName(nodeName)
	if err := libovsdbops.DeleteStaticMACBindingWithPredicate(oc.nbClient, func(item *nbdb.StaticMACBinding) bool {
		return item.LogicalPort == portName
	}); err != nil {
		errs = append(errs, fmt.Errorf("failed to delete hybrid overlay static MAC bindings for node %s: %w", nodeName, err))
	}

	return utilerrors.Join(errs...)
}

// takes the node name and allocates the hybrid overlay distributed router ip address
func (oc *DefaultNetworkController) allocateHybridOverlayDRIP(ctx context.Context, node *corev1.Node) error {
	if atomic.LoadUint32(&oc.allInitialPodsProcessed) == 0 {
		return fmt.Errorf("cannot allocate hybrid overlay distributed router ip for nodes until all initial pods are processed")
	}

	var ips []string
	// check if there is a hybrid distributed router IP set as an annotation
	nodeHybridOverlayDRIP := node.Annotations[hotypes.HybridOverlayDRIP]
	if len(nodeHybridOverlayDRIP) > 0 {
		ips = strings.Split(nodeHybridOverlayDRIP, ",")
	}

	allocatedHybridOverlayDRIPs, err := oc.lsManager.AllocateHybridOverlay(node.Name, ips)
	if err != nil {
		return fmt.Errorf("cannot allocate hybrid overlay interface addresses on node %s: %v", node.Name, err)
	}

	var sliceHybridOverlayDRIP []string
	for _, ip := range allocatedHybridOverlayDRIPs {
		sliceHybridOverlayDRIP = append(sliceHybridOverlayDRIP, ip.IP.String())
	}

	err = oc.kube.SetAnnotationsOnNode(ctx, node.Name, map[string]interface{}{hotypes.HybridOverlayDRIP: strings.Join(sliceHybridOverlayDRIP, ",")})
	if err != nil {
		return fmt.Errorf("cannot set hybrid annotation on node %s: %v", node.Name, err)
	}

	return nil
}

func hybridOverlaySubnetClaims(nodes []*corev1.Node) map[string]string {
	subnets := make(map[string]string)
	for _, node := range nodes {
		if !util.NoHostSubnet(node) {
			continue
		}
		subnet, err := houtil.ParseHybridOverlayHostSubnet(node)
		if err != nil {
			// Leave this destination for its handler until the annotation is repaired.
			subnets[node.Name] = ""
		} else if subnet != nil {
			subnets[node.Name] = subnet.String()
		}
	}
	return subnets
}

// syncHybridOverlayRoutes reconciles all per-node subnets when the previous
// claims are unknown. A replacement may already own a subnet without having
// any OVN records yet.
func (oc *DefaultNetworkController) syncHybridOverlayRoutes(ctx context.Context, nodes []*corev1.Node) error {
	subnets := hybridOverlaySubnetClaims(nodes)
	stale := func(destination, subnet string) bool {
		current, found := subnets[destination]
		return !found || (current != "" && current != subnet)
	}
	if err := oc.cleanupHybridOverlayRoutes(ctx, stale, subnets); err != nil {
		return err
	}
	oc.hybridOverlaySubnets = subnets
	return nil
}

func (oc *DefaultNetworkController) getHybridOverlayClusterRecords(ctx context.Context) ([]*nbdb.LogicalRouterStaticRoute, []*nbdb.LogicalRouterPolicy, error) {
	clusterRouter := &nbdb.LogicalRouter{Name: ovntypes.OVNClusterRouter}
	routes, err := libovsdbops.GetRouterStaticRoutesWithContext(ctx, oc.nbClient, clusterRouter, func(item *nbdb.LogicalRouterStaticRoute) bool {
		return item.Policy == nil && strings.HasPrefix(item.ExternalIDs["name"], ovntypes.HybridSubnetPrefix)
	})
	if errors.Is(err, libovsdbclient.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to find hybrid overlay cluster routes: %w", err)
	}
	policies, err := libovsdbops.FindRouterPoliciesWithContext(ctx, oc.nbClient, clusterRouter.Name, func(item *nbdb.LogicalRouterPolicy) bool {
		return item.Priority == ovntypes.HybridOverlaySubnetPriority &&
			strings.HasPrefix(item.ExternalIDs["name"], ovntypes.HybridSubnetPrefix) &&
			(strings.HasPrefix(item.Match, "inport == ") || strings.HasPrefix(item.Match, "ip4.src == ") || strings.HasPrefix(item.Match, "ip6.src == "))
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to find hybrid overlay cluster policies: %w", err)
	}
	return routes, policies, nil
}

// Both inport and gateway policies end in "&& ip4.dst == <subnet>"
// or its IPv6 equivalent.
func hybridOverlayPolicySubnet(policy *nbdb.LogicalRouterPolicy) (string, error) {
	fields := strings.Fields(policy.Match)
	if len(fields) != 7 || (fields[4] != "ip4.dst" && fields[4] != "ip6.dst") || fields[5] != "==" {
		return "", fmt.Errorf("unexpected hybrid overlay policy match for %s: %q", policy.ExternalIDs["name"], policy.Match)
	}
	return fields[6], nil
}

// removeStaleRoutesToHONode keeps the current subnet across retries. A nil
// subnet removes the destination entirely, even if its annotations are gone.
func (oc *DefaultNetworkController) removeStaleRoutesToHONode(nodeName string, current *net.IPNet) error {
	if previous, known := oc.hybridOverlaySubnets[nodeName]; known && previous == "" {
		// A malformed subnet at startup left gateway rows that carry no
		// destination name. Recheck all claims when it is fixed or removed.
		nodes, err := oc.watchFactory.GetNodes()
		if err != nil {
			return fmt.Errorf("failed to refresh hybrid overlay subnet claims: %w", err)
		}
		return oc.syncHybridOverlayRoutes(context.Background(), nodes)
	}
	stale := func(destination, subnet string) bool {
		return destination == nodeName && (current == nil || subnet != current.String())
	}
	if err := oc.cleanupHybridOverlayRoutes(context.Background(), stale, nil); err != nil {
		return fmt.Errorf("failed to remove hybrid overlay routes and policies for node %s: %w", nodeName, err)
	}
	if current == nil {
		delete(oc.hybridOverlaySubnets, nodeName)
	} else {
		oc.hybridOverlaySubnets[nodeName] = current.String()
	}
	return nil
}

// cleanupHybridOverlayRoutes removes destination and gateway records together
// so a failed transaction leaves enough information to retry. A full set of
// claims also lets us check the local gateway for orphaned rows.
func (oc *DefaultNetworkController) cleanupHybridOverlayRoutes(ctx context.Context, stale func(destination, subnet string) bool, allClaims map[string]string) error {
	routes, policies, err := oc.getHybridOverlayClusterRecords(ctx)
	if err != nil {
		return err
	}

	// A gateway route and policy are shared by all destinations with the
	// same source and subnet. An inport policy alone can identify a new
	// owner if setup stopped before it created the cluster route.
	type gatewayKey struct{ source, subnet string }
	remove, keep := sets.New[gatewayKey](), sets.New[gatewayKey]()
	sources := sets.New[string]()
	active := sets.New[string]()
	if allClaims != nil {
		for _, subnet := range allClaims {
			active.Insert(subnet)
		}
		sources.Insert(oc.nodeName)
	} else {
		// A replacement can retain gateway rows before installing any
		// cluster records of its own. Release them with the last claim.
		for destination, subnet := range oc.hybridOverlaySubnets {
			if subnet == "" {
				continue
			}
			key := gatewayKey{oc.nodeName, subnet}
			if stale(destination, subnet) {
				remove.Insert(key)
				sources.Insert(oc.nodeName)
			} else {
				keep.Insert(key)
			}
		}
	}
	staleDestination := func(name, subnet string) bool {
		source, destination, named := strings.Cut(strings.TrimPrefix(name, ovntypes.HybridSubnetPrefix), ":")
		key := gatewayKey{source, subnet}
		if !named {
			// Legacy rows for a node named "cluster" have no suffix.
			destination = legacyHybridClusterKey
		}
		if !stale(destination, subnet) {
			keep.Insert(key)
			return false
		}
		remove.Insert(key)
		sources.Insert(source)
		return true
	}

	var staleRoutes []*nbdb.LogicalRouterStaticRoute
	for _, route := range routes {
		if staleDestination(route.ExternalIDs["name"], route.IPPrefix) {
			staleRoutes = append(staleRoutes, route)
		}
	}
	var stalePolicies, gatewayPolicies []*nbdb.LogicalRouterPolicy
	for _, policy := range policies {
		// A source named node1-gr shares an external ID with node1's
		// gateway policy. Only the source policy matches an inport.
		if !strings.HasPrefix(policy.Match, "inport == ") {
			gatewayPolicies = append(gatewayPolicies, policy)
			continue
		}
		subnet, parseErr := hybridOverlayPolicySubnet(policy)
		if parseErr != nil {
			return parseErr
		}
		if staleDestination(policy.ExternalIDs["name"], subnet) {
			stalePolicies = append(stalePolicies, policy)
		}
	}
	if len(sources) == 0 {
		return nil
	}

	if active.Has("") {
		// A stale cluster route identifies the old destination. Its gateway
		// rows may still serve a replacement whose subnet we could not parse.
		clear(sources)
	} else if allClaims == nil {
		// A replacement can appear in the informer before its first node
		// event. Remember only claims on the gateway rows being removed so
		// a later delete can release them even if setup never runs.
		nodes, err := oc.watchFactory.GetNodes()
		if err != nil {
			return fmt.Errorf("failed to check hybrid overlay subnet claims: %w", err)
		}
		for destination, subnet := range hybridOverlaySubnetClaims(nodes) {
			key := gatewayKey{oc.nodeName, subnet}
			if subnet == "" || stale(destination, subnet) || !remove.Has(key) {
				continue
			}
			keep.Insert(key)
			if oc.hybridOverlaySubnets[destination] == "" {
				oc.hybridOverlaySubnets[destination] = subnet
			}
		}
	}

	staleGateway := func(source, subnet string) bool {
		key := gatewayKey{source, subnet}
		if active.Has(subnet) || keep.Has(key) {
			return false
		}
		return remove.Has(key) || (allClaims != nil && source == oc.nodeName)
	}
	for _, policy := range gatewayPolicies {
		name := strings.TrimPrefix(policy.ExternalIDs["name"], ovntypes.HybridSubnetPrefix)
		source, ok := strings.CutSuffix(name, ovntypes.HybridOverlayGRSubfix)
		if !ok || !sources.Has(source) {
			continue
		}
		subnet, parseErr := hybridOverlayPolicySubnet(policy)
		if parseErr != nil {
			return parseErr
		}
		if staleGateway(source, subnet) {
			stalePolicies = append(stalePolicies, policy)
		}
	}

	var ops []ovsdb.Operation
	if len(stalePolicies) > 0 {
		ops, err = libovsdbops.DeleteLogicalRouterPoliciesOpsWithContext(ctx, oc.nbClient, ops, ovntypes.OVNClusterRouter, stalePolicies...)
		if err != nil {
			return fmt.Errorf("failed to build hybrid overlay policy cleanup: %w", err)
		}
	}
	if len(staleRoutes) > 0 {
		ops, err = libovsdbops.DeleteLogicalRouterStaticRoutesOpsWithContext(ctx, oc.nbClient, ops, ovntypes.OVNClusterRouter, staleRoutes...)
		if err != nil {
			return fmt.Errorf("failed to build hybrid overlay route cleanup: %w", err)
		}
	}
	for source := range sources {
		router := oc.GetNetworkScopedGWRouterName(source)
		name := ovntypes.HybridSubnetPrefix + source + ovntypes.HybridOverlayGRSubfix
		ops, err = libovsdbops.DeleteMatchingRouterStaticRoutesOpsWithContext(ctx, oc.nbClient, ops, router, func(item *nbdb.LogicalRouterStaticRoute) bool {
			return item.Policy == nil && item.ExternalIDs["name"] == name && staleGateway(source, item.IPPrefix)
		})
		if err != nil {
			return fmt.Errorf("failed to build hybrid overlay route cleanup on router %s: %w", router, err)
		}
	}
	if allClaims != nil && len(ops) > 0 {
		// A successful OVN read can still outlast the original node list.
		// Let the caller retry with the new owners.
		nodes, err := oc.watchFactory.GetNodes()
		if err != nil {
			return fmt.Errorf("failed to recheck hybrid overlay subnet claims: %w", err)
		}
		if !maps.Equal(allClaims, hybridOverlaySubnetClaims(nodes)) {
			return fmt.Errorf("hybrid overlay subnet claims changed during cleanup")
		}
	}
	_, err = libovsdbops.TransactAndCheckWithContext(ctx, oc.nbClient, ops)
	return err
}
