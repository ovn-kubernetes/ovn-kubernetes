// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"fmt"
	"maps"
	"net"
	"strconv"

	utilnet "k8s.io/utils/net"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func defaultEgressPolicyIDs(router, match string, priority int) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterPolicyDefaultEgress, types.DefaultEgressControllerName,
		map[libovsdbops.ExternalIDKey]string{
			libovsdbops.RouterNameKey: router,
			libovsdbops.PriorityKey:   strconv.Itoa(priority),
			libovsdbops.MatchKey:      match,
		})
}

func defaultEgressRouteIDs(router, prefix string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.LogicalRouterStaticRouteDefaultEgress, types.DefaultEgressControllerName,
		map[libovsdbops.ExternalIDKey]string{
			libovsdbops.RouterNameKey: router,
			libovsdbops.CIDRKey:       libovsdbops.BuildCIDRKey(prefix),
		})
}

func defaultEgressOwnerIDs(objType *libovsdbops.ObjectIDsType, router string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(objType, types.DefaultEgressControllerName,
		map[libovsdbops.ExternalIDKey]string{libovsdbops.RouterNameKey: router})
}

func defaultEgressPolicy(router, match string, priority int, action string) *nbdb.LogicalRouterPolicy {
	return &nbdb.LogicalRouterPolicy{
		Match: match, Priority: priority, Action: action,
		ExternalIDs: defaultEgressPolicyIDs(router, match, priority).GetExternalIDs(),
	}
}

func upsertDefaultEgressPolicyOps(nbClient libovsdbclient.Client, ops []ovsdb.Operation, router string, policy *nbdb.LogicalRouterPolicy) ([]ovsdb.Operation, error) {
	ops, err := libovsdbops.CreateOrUpdateLogicalRouterPolicyOps(nbClient, ops, router, policy,
		&policy.Action, &policy.Nexthops, &policy.ExternalIDs)
	if err != nil {
		return nil, fmt.Errorf("upserting default egress policy on router %q (priority %d, match %q): %w",
			router, policy.Priority, policy.Match, err)
	}
	return ops, nil
}

// ReconcileDefaultEgress installs destination defaults for all Layer 3 transports.
// Replace the old source routes in the same transaction as the defaults and
// overlay policies so traffic arriving over transit can still reach the GR.
func ReconcileDefaultEgress(nbClient libovsdbclient.Client, router, nodeName string, netInfo util.NetInfo,
	localSubnets []*net.IPNet, gatewayIPs []net.IP) error {
	var ops []ovsdb.Operation
	var err error
	var networkIDs map[string]string
	if netInfo.IsUserDefinedNetwork() {
		networkIDs = map[string]string{
			types.NetworkExternalID:  netInfo.GetNetworkName(),
			types.TopologyExternalID: netInfo.TopologyType(),
		}
	}
	var policies []*nbdb.LogicalRouterPolicy
	wantedDefaults := map[string]bool{}
	for _, localSubnet := range localSubnets {
		ipv6 := utilnet.IsIPv6CIDR(localSubnet)
		defaultPrefix := "0.0.0.0/0"
		if ipv6 {
			defaultPrefix = "::/0"
		}
		wantedDefaults[defaultPrefix] = true
		gatewayIP, matchErr := util.MatchFirstIPFamily(ipv6, gatewayIPs)
		if matchErr != nil {
			return fmt.Errorf("finding default egress gateway for %s: %w", localSubnet, matchErr)
		}
		nextHop := gatewayIP
		if config.Gateway.Mode == config.GatewayModeLocal {
			nextHop = netInfo.GetNodeManagementIP(localSubnet).IP
		}
		route := &nbdb.LogicalRouterStaticRoute{IPPrefix: defaultPrefix, Nexthop: nextHop.String(),
			ExternalIDs: defaultEgressRouteIDs(router, defaultPrefix).GetExternalIDs()}
		maps.Copy(route.ExternalIDs, networkIDs)
		ops, err = libovsdbops.CreateOrReplaceLogicalRouterStaticRouteWithPredicateOps(nbClient, ops, router, route,
			func(item *nbdb.LogicalRouterStaticRoute) bool {
				return item.IPPrefix == defaultPrefix && libovsdbops.PolicyEqualPredicate(nil, item.Policy)
			}, &route.Nexthop, &route.ExternalIDs)
		if err != nil {
			return err
		}
		if util.UsesOverlayEgressPolicies(netInfo) {
			matches := defaultEgressMatches(netInfo, nodeName, ipv6)
			fallback := defaultEgressPolicy(router, matches.clusterSource,
				types.DefaultEgressClusterPriority, nbdb.LogicalRouterPolicyActionReroute)
			fallback.Nexthops = []string{gatewayIP.String()}
			policies = append(policies,
				defaultEgressPolicy(router, matches.internalDestination,
					types.DefaultEgressDestinationPriority, nbdb.LogicalRouterPolicyActionAllow),
				defaultEgressPolicy(router, matches.localIngress,
					types.DefaultEgressLocalPriority, nbdb.LogicalRouterPolicyActionAllow),
				fallback)
		}
	}
	wanted := map[string]bool{}
	for _, policy := range policies {
		wanted[policy.ExternalIDs[types.PrimaryIDKey]] = true
		ops, err = upsertDefaultEgressPolicyOps(nbClient, ops, router, policy)
		if err != nil {
			return err
		}
	}
	ops, err = libovsdbops.DeleteLogicalRouterPolicyWithPredicateOps(nbClient, ops, router, libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](
		defaultEgressOwnerIDs(libovsdbops.LogicalRouterPolicyDefaultEgress, router), func(item *nbdb.LogicalRouterPolicy) bool {
			return !wanted[item.ExternalIDs[types.PrimaryIDKey]]
		}))
	if err != nil {
		return err
	}
	ownedRoute := libovsdbops.GetPredicate[*nbdb.LogicalRouterStaticRoute](
		defaultEgressOwnerIDs(libovsdbops.LogicalRouterStaticRouteDefaultEgress, router), nil)
	ops, err = libovsdbops.DeleteLogicalRouterStaticRoutesWithPredicateOps(nbClient, ops, router, func(item *nbdb.LogicalRouterStaticRoute) bool {
		if (item.IPPrefix == "0.0.0.0/0" || item.IPPrefix == "::/0") &&
			libovsdbops.PolicyEqualPredicate(nil, item.Policy) && !wantedDefaults[item.IPPrefix] {
			if ownedRoute(item) {
				return true
			}
			// On a dual-stack cluster, older shared gateways installed both
			// defaults even for single-stack UDNs. Those routes carried only
			// the network and topology IDs and pointed at this node's GR.
			if networkIDs != nil && maps.Equal(item.ExternalIDs, networkIDs) && item.RouteTable == "" && item.OutputPort == nil {
				gatewayIP, matchErr := util.MatchFirstIPFamily(item.IPPrefix == "::/0", gatewayIPs)
				return matchErr == nil && item.Nexthop == gatewayIP.String()
			}
		}
		if config.Gateway.Mode == config.GatewayModeLocal {
			if _, ok := item.ExternalIDs[types.UDNEnabledServiceExternalID]; ok {
				return true
			}
		}
		if config.Gateway.Mode == config.GatewayModeShared {
			for _, subnet := range localSubnets {
				if item.IPPrefix == subnet.String() && item.Nexthop == netInfo.GetNodeManagementIP(subnet).IP.String() {
					return true
				}
			}
		}
		if item.Policy == nil || *item.Policy != nbdb.LogicalRouterStaticRoutePolicySrcIP {
			return false
		}
		for _, subnet := range localSubnets {
			if item.IPPrefix == subnet.String() {
				return true
			}
		}
		_, prefix, parseErr := net.ParseCIDR(item.IPPrefix)
		if parseErr != nil {
			return false
		}
		length, _ := prefix.Mask.Size()
		for _, subnet := range netInfo.Subnets() {
			clusterLength, _ := subnet.CIDR.Mask.Size()
			if prefix.IP.Equal(subnet.CIDR.IP) && length >= clusterLength && length < subnet.HostSubnetLength {
				return true
			}
		}
		return false
	})
	if err != nil {
		return err
	}
	_, err = libovsdbops.TransactAndCheck(nbClient, ops)
	return err
}

// CleanupLocalDefaultEgress removes the gateway's default routes and policies together.
// The caller must establish that this is the local node's gateway.
func CleanupLocalDefaultEgress(nbClient libovsdbclient.Client, router string) error {
	if router != "" {
		ops, err := libovsdbops.DeleteLogicalRouterPolicyWithPredicateOps(nbClient, nil, router, libovsdbops.GetPredicate[*nbdb.LogicalRouterPolicy](
			defaultEgressOwnerIDs(libovsdbops.LogicalRouterPolicyDefaultEgress, router), nil))
		if err != nil {
			return err
		}
		ops, err = libovsdbops.DeleteLogicalRouterStaticRoutesWithPredicateOps(nbClient, ops, router, libovsdbops.GetPredicate[*nbdb.LogicalRouterStaticRoute](
			defaultEgressOwnerIDs(libovsdbops.LogicalRouterStaticRouteDefaultEgress, router), nil))
		if err != nil {
			return err
		}
		if _, err = libovsdbops.TransactAndCheck(nbClient, ops); err != nil {
			return err
		}
	}

	return nil
}

type defaultEgressMatchExpressions struct {
	internalDestination, localIngress, clusterSource string
}

func defaultEgressMatches(netInfo util.NetInfo, nodeName string, ipv6 bool) defaultEgressMatchExpressions {
	family, transit := "ip4", config.ClusterManager.V4TransitSubnet
	if ipv6 {
		family, transit = "ip6", config.ClusterManager.V6TransitSubnet
	}
	cluster := util.MatchAllIPNetFamily(ipv6, util.GetAllClusterSubnetsFromEntries(netInfo.Subnets()))
	join := util.MatchAllIPNetFamily(ipv6, netInfo.JoinSubnets())
	destinations := append(cluster, join...)
	// Preserve multicast's selected output group. Use the incoming port to
	// recognize local workloads, including migrated VMs with retained IPs.
	return defaultEgressMatchExpressions{
		internalDestination: fmt.Sprintf("%s.mcast || %s.dst == {%s, %s}", family, family, util.JoinIPNets(destinations, ", "), transit),
		localIngress:        fmt.Sprintf("%s && inport == %q", family, netInfo.GetNetworkScopedRouterToSwitchPortName(nodeName)),
		clusterSource:       fmt.Sprintf("%s.src == {%s}", family, util.JoinIPNets(cluster, ", ")),
	}
}
