// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	utilnet "k8s.io/utils/net"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	egressipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

// selectiveStatusNextHop uses the startup snapshot to identify a status's steering.
func (c egressIPCache) selectiveStatusNextHop(network util.NetInfo, status egressipv1.EgressIPStatusItem) string {
	redirects := c.egressNodeRedirectsCache.cache[network.GetNetworkName()][status.Node]
	gateway, management, transit := redirects.v4Gateway, redirects.v4MgtPort, redirects.v4TransitSwitch
	if utilnet.IsIPv6String(status.EgressIP) {
		gateway, management, transit = redirects.v6Gateway, redirects.v6MgtPort, redirects.v6TransitSwitch
	}
	if status.Node == c.egressLocalNode {
		if c.localEgressIPConfig == nil {
			return ""
		}
		if util.IsOVNNetwork(c.localEgressIPConfig, net.ParseIP(status.EgressIP)) {
			return gateway
		}
		if network.IsDefault() {
			return management
		}
		return ""
	}
	if network.TopologyType() == types.Layer2Topology {
		return gateway
	}
	return transit
}

// Remote Layer 3 pods can have a gateway mark without a reroute in this
// zone. Their local egress statuses must remain available for teardown.
func (e *EgressIPController) recoverRemoteGatewayMarks(network util.NetInfo, owner string, traffic egressTrafficMatches,
	pods selectedPods, catchAll startupCatchAllSelection) (map[string]sets.Set[bool], error) {
	if !network.IsUserDefinedNetwork() || network.TopologyType() != types.Layer3Topology || len(pods.egressRemotePods) == 0 ||
		(!traffic.selective() && len(catchAll.incumbents) == 0) {
		return nil, nil
	}
	router := network.GetNetworkScopedGWRouterName(e.nodeName)
	marks, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(e.nbClient, router, func(policy *nbdb.LogicalRouterPolicy) bool {
		name, _ := getEIPLRPObjK8MetaData(policy.ExternalIDs)
		return name == owner && isEgressIPMarkPriority(policy.Priority) && policy.Action == nbdb.LogicalRouterPolicyActionAllow &&
			policy.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == e.controllerName &&
			policy.ExternalIDs[libovsdbops.OwnerTypeKey.String()] == string(libovsdbops.EgressIPOwnerType) &&
			policy.ExternalIDs[libovsdbops.NetworkKey.String()] == network.GetNetworkName()
	})
	if errors.Is(err, libovsdbclient.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read EgressIP %s gateway marks on %s: %w", owner, router, err)
	}
	recovered := map[string]sets.Set[bool]{}
	for _, mark := range marks {
		_, pod := getEIPLRPObjK8MetaData(mark.ExternalIDs)
		key := strings.Replace(pod, "/", "_", 1)
		ip := getPodIPFromEIPSNATMarkMatch(mark.Match)
		if !traffic.selective() && !catchAll.keepsIncumbent(network.GetNetworkName(), key, owner) {
			continue
		}
		if pods.egressRemotePods[key].Has(ip) {
			if recovered[key] == nil {
				recovered[key] = sets.New[bool]()
			}
			recovered[key].Insert(utilnet.IsIPv6String(ip))
		}
	}
	return recovered, nil
}

type egressIPPod struct {
	network string
	podKey  string
}

// Startup keeps the catch-all that already serves the pod. A converted
// selective owner must not take its place, even in another IP family.
type startupCatchAllSelection struct {
	incumbents map[egressIPPod]string
	converting map[egressIPPod]sets.Set[string]
	ambiguous  sets.Set[egressIPPod]
}

func (s startupCatchAllSelection) blocks(network, podKey, owner string) bool {
	pod := egressIPPod{network: network, podKey: podKey}
	incumbent := s.incumbents[pod]
	return incumbent != "" && incumbent != owner && s.converting[pod].Has(owner)
}

func (s startupCatchAllSelection) blocksGatewayMark(network, podKey, owner string, traffic egressTrafficMatches) bool {
	if s.blocks(network, podKey, owner) {
		return true
	}
	if traffic.selective() {
		return false
	}
	// The persisted incumbent still owns the pod after the converting owner's rows are gone.
	pod := egressIPPod{network: network, podKey: podKey}
	incumbent := s.incumbents[pod]
	return incumbent != "" && incumbent != owner && !s.ambiguous.Has(pod)
}

func (s startupCatchAllSelection) keepsIncumbent(network, podKey, owner string) bool {
	pod := egressIPPod{network: network, podKey: podKey}
	// After a committed conversion, the next repair sees a catch-all mark.
	// Recover it when the persisted rows identify a single owner.
	return s.incumbents[pod] == owner && (!s.ambiguous.Has(pod) || len(s.converting[pod]) > 0)
}

type egressIPMigration struct {
	matches map[string]egressTrafficMatches
	// Each surviving local selective SNAT needs a gateway hop for the same pod source.
	pairedSNATs map[egressIPSource]bool
	// Reroute repairs by policy UUID. An empty hop list identifies a pending deletion.
	reroutes  map[string]egressRerouteRepair
	staleNATs sets.Set[string]
	catchAll  startupCatchAllSelection
}

type egressIPSource struct {
	owner, pod, ip string
}

func (e *EgressIPController) selectStartupCatchAlls(cache egressIPCache, include egressIPNetworkFilter, migration egressIPMigration) (startupCatchAllSelection, error) {
	selection := startupCatchAllSelection{
		incumbents: make(map[egressIPPod]string),
		converting: make(map[egressIPPod]sets.Set[string]),
		ambiguous:  sets.New[egressIPPod](),
	}
	record := func(ids map[string]string, network, source string, filtered bool) {
		owner, pod := getEIPLRPObjK8MetaData(ids)
		traffic, wanted := migration.matches[owner]
		podKey := strings.Replace(pod, "/", "_", 1)
		pods := cache.egressIPNameToPods[owner][network]
		if !wanted || traffic.selective() || pod == "" ||
			(!pods.egressLocalPods[podKey].Has(source) && !pods.egressRemotePods[podKey].Has(source)) {
			return
		}
		key := egressIPPod{network: network, podKey: podKey}
		if filtered {
			if selection.converting[key] == nil {
				selection.converting[key] = sets.New[string]()
			}
			selection.converting[key].Insert(owner)
		} else {
			incumbent := selection.incumbents[key]
			if incumbent != "" && incumbent != owner {
				selection.ambiguous.Insert(key)
			}
			if incumbent == "" || owner < incumbent {
				selection.incumbents[key] = owner
			}
		}
	}
	policies, err := libovsdbops.FindLogicalRouterPoliciesWithPredicate(e.nbClient, func(policy *nbdb.LogicalRouterPolicy) bool {
		return policy.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == e.controllerName &&
			policy.ExternalIDs[libovsdbops.OwnerTypeKey.String()] == string(libovsdbops.EgressIPOwnerType) &&
			include(policy.ExternalIDs[libovsdbops.NetworkKey.String()])
	})
	if err != nil {
		return selection, fmt.Errorf("list EgressIP policies for catch-all startup selection: %w", err)
	}
	for _, policy := range policies {
		network := policy.ExternalIDs[libovsdbops.NetworkKey.String()]
		switch {
		case policy.Action == nbdb.LogicalRouterPolicyActionReroute && isEgressIPReroutePriority(policy.Priority):
			if repair, changed := migration.reroutes[policy.UUID]; changed && len(repair.nextHops) == 0 {
				continue
			}
			if ip := egressPodIPFromMatch(policy.Match); ip != nil {
				record(policy.ExternalIDs, network, ip.String(), strings.Contains(policy.Match, " && "))
			}
		case policy.Action == nbdb.LogicalRouterPolicyActionAllow && isEgressIPMarkPriority(policy.Priority):
			owner, pod := getEIPLRPObjK8MetaData(policy.ExternalIDs)
			source := getPodIPFromEIPSNATMarkMatch(policy.Match)
			filtered := policy.Priority == types.EgressIPSelectiveSNATMarkPriority
			if !filtered {
				// A gateway mark alone establishes an incumbent only in the
				// egress zone of a remote Layer 3 pod. Other pods need a reroute.
				ni := e.networkManager.GetNetwork(network)
				pods := cache.egressIPNameToPods[owner][network]
				if ni == nil || ni.TopologyType() != types.Layer3Topology ||
					!pods.egressRemotePods[strings.Replace(pod, "/", "_", 1)].Has(source) {
					continue
				}
			}
			if source != "" && cache.markCache[owner] != "" && cache.markCache[owner] == policy.Options["pkt_mark"] {
				for ip, node := range cache.egressIPToAssignedNodes[owner] {
					if node == e.nodeName && utilnet.IsIPv6String(ip) == utilnet.IsIPv6String(source) {
						record(policy.ExternalIDs, network, source, filtered)
						break
					}
				}
			}
		}
	}
	if include(types.DefaultNetworkName) {
		nats, err := e.egressIPNATsForMigration(migration.staleNATs)
		if err != nil {
			return selection, err
		}
		for _, nat := range nats {
			record(nat.ExternalIDs, types.DefaultNetworkName, nat.LogicalIP, nat.Match != "")
		}
	}
	for pod, owners := range selection.converting {
		if selection.incumbents[pod] == "" {
			// With no catch-all to preserve, recover one converting owner.
			selection.incumbents[pod] = sets.List(owners)[0]
		}
	}
	return selection, nil
}

type egressRerouteRepair struct {
	gatewayHop           string
	nextHops             []string
	updateManagementMark bool
	managementHop        string
}

func (e *EgressIPController) migrateEgressIPReroutePriorities(ops []ovsdb.Operation, include egressIPNetworkFilter, migration egressIPMigration) error {
	routers, err := libovsdbops.FindLogicalRoutersWithPredicate(e.nbClient, func(router *nbdb.LogicalRouter) bool {
		// Check untagged routers too, since legacy policies can still need adoption.
		network := router.ExternalIDs[types.NetworkExternalID]
		return len(router.Policies) > 0 && (network == "" || include(network))
	})
	if err != nil {
		return fmt.Errorf("list routers for EgressIP priority migration: %w", err)
	}
	var nats []*nbdb.NAT
	if include(types.DefaultNetworkName) {
		nats, err = e.egressIPNATsForMigration(migration.staleNATs)
		if err != nil {
			return err
		}
		migration.pairedSNATs = make(map[egressIPSource]bool)
		port := util.GetK8sMgmtIntfName(e.nodeName)
		for _, nat := range nats {
			name, pod := getEIPLRPObjK8MetaData(nat.ExternalIDs)
			if migration.matches[name].selective() && nat.Type == nbdb.NATTypeSNAT && nat.LogicalPort != nil && *nat.LogicalPort == port {
				migration.pairedSNATs[egressIPSource{name, pod, nat.LogicalIP}] = false
			}
		}
	}
	for _, router := range routers {
		ops, err = e.migrateRouterEgressIPPoliciesOps(ops, router.Name, include, migration)
		if err != nil {
			return fmt.Errorf("migrate EgressIP priorities on router %s: %w", router.Name, err)
		}
	}
	if len(nats) > 0 {
		ops, err = e.migrateEgressIPNATMatchesOps(ops, nats, migration)
		if err != nil {
			return err
		}
	}
	// Commit reroutes with the gateway marks and NAT rules that provide their SNAT.
	if _, err := libovsdbops.TransactAndCheck(e.nbClient, ops); err != nil {
		return fmt.Errorf("transact EgressIP priority and match migration: %w", err)
	}
	return nil
}

// Merge duplicate old/new-priority policies before updating the identity so
// existing nexthops are preserved.
func (e *EgressIPController) migrateRouterEgressIPPoliciesOps(ops []ovsdb.Operation, routerName string, include egressIPNetworkFilter, migration egressIPMigration) ([]ovsdb.Operation, error) {
	policies, err := libovsdbops.FindALogicalRouterPoliciesWithPredicate(e.nbClient, routerName, func(policy *nbdb.LogicalRouterPolicy) bool {
		// Gateway marks are reconciled separately using per-pod eligibility.
		return isEgressIPReroutePriority(policy.Priority) && policy.Action == nbdb.LogicalRouterPolicyActionReroute &&
			policy.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == e.controllerName &&
			policy.ExternalIDs[libovsdbops.OwnerTypeKey.String()] == string(libovsdbops.EgressIPOwnerType) &&
			include(policy.ExternalIDs[libovsdbops.NetworkKey.String()])
	})
	if errors.Is(err, libovsdbclient.ErrNotFound) {
		return ops, nil // The router can disappear after the initial list.
	}
	if err != nil {
		return nil, fmt.Errorf("list EgressIP policies: %w", err)
	}
	return e.migrateEgressIPPoliciesOps(ops, routerName, policies, migration)
}

func (e *EgressIPController) migrateEgressIPPoliciesOps(ops []ovsdb.Operation, routerName string, policies []*nbdb.LogicalRouterPolicy, migration egressIPMigration) ([]ovsdb.Operation, error) {
	var err error
	groups := map[string]*nbdb.LogicalRouterPolicy{}
	managementHops := map[string]string{}
	originals := make(map[string]*nbdb.LogicalRouterPolicy, len(policies))
	for _, policy := range policies {
		repair, changed := migration.reroutes[policy.UUID]
		if changed && len(repair.nextHops) == 0 {
			continue // Already scheduled for deletion.
		}
		nextHops := policy.Nexthops
		if changed {
			nextHops = repair.nextHops
		}
		name, pod := getEIPLRPObjK8MetaData(policy.ExternalIDs)
		traffic, exists := migration.matches[name]
		ip := egressPodIPFromMatch(policy.Match)
		blockedConversion := migration.catchAll.blocks(policy.ExternalIDs[libovsdbops.NetworkKey.String()], strings.Replace(pod, "/", "_", 1), name)
		// Leave incomplete gateway paths for replay. Other hops can still serve the pod.
		if traffic.selective() && ip != nil && repair.gatewayHop != "" && slices.Contains(nextHops, repair.gatewayHop) {
			source := egressIPSource{name, pod, ip.String()}
			if _, ok := migration.pairedSNATs[source]; ok {
				migration.pairedSNATs[source] = true
			} else {
				nextHops = slices.DeleteFunc(nextHops, func(hop string) bool { return hop == repair.gatewayHop })
			}
		}
		if !exists || ip == nil || blockedConversion || len(nextHops) == 0 {
			ops, err = libovsdbops.DeleteLogicalRouterPoliciesOps(e.nbClient, ops, routerName, policy)
			if err != nil {
				return nil, fmt.Errorf("delete obsolete policy %s: %w", policy.UUID, err)
			}
			continue
		}
		trafficMatch := traffic.match(ip.To4() == nil)
		priority := egressIPReroutePriority(trafficMatch)
		ids, idErr := libovsdbops.NewDbObjectIDsFromExternalIDs(libovsdbops.LogicalRouterPolicyEgressIP, policy.ExternalIDs)
		if idErr != nil {
			return nil, fmt.Errorf("decode ownership of policy %s: %w", policy.UUID, idErr)
		}
		ids = ids.AddIDs(map[libovsdbops.ExternalIDKey]string{libovsdbops.PriorityKey: fmt.Sprint(priority)})
		key := ids.String() + "/" + ip.String()
		if repair.updateManagementMark && managementHops[key] == "" {
			managementHops[key] = repair.managementHop
		}
		if kept := groups[key]; kept != nil {
			hops := sets.New[string](kept.Nexthops...)
			hops.Insert(nextHops...)
			kept.Nexthops = sets.List(hops)
			ops, err = libovsdbops.DeleteLogicalRouterPoliciesOps(e.nbClient, ops, routerName, policy)
			if err != nil {
				return nil, fmt.Errorf("delete duplicate policy %s: %w", policy.UUID, err)
			}
			continue
		}
		updated := *policy
		updated.Nexthops = nextHops
		updated.Priority = priority
		updated.ExternalIDs = ids.GetExternalIDs()
		updated.Match = egressIPPolicyMatch(ip, trafficMatch, false)
		groups[key] = &updated
		originals[updated.UUID] = policy
	}
	for key, policy := range groups {
		original := originals[policy.UUID]
		if managementHop, updateMark := managementHops[key]; updateMark {
			// Compute the mark after merging duplicate policies, since a
			// management-port hop may have come from either policy.
			if managementHop != "" && slices.Contains(policy.Nexthops, managementHop) {
				policy.Options = make(map[string]string, len(original.Options)+1)
				maps.Copy(policy.Options, original.Options)
				addPktMarkToLRPOptions(policy.Options, types.EgressIPSecondaryInterfaceMark)
			} else if policy.Options["pkt_mark"] == types.EgressIPSecondaryInterfaceMark {
				policy.Options = maps.Clone(original.Options)
				delete(policy.Options, "pkt_mark")
			}
		}
		if !maps.Equal(policy.Options, original.Options) {
			// Explicitly update Options so removing the only mark clears the column.
			ops, err = libovsdbops.CreateOrUpdateLogicalRouterPolicyWithPredicateOps(e.nbClient, ops, routerName, policy, nil,
				&policy.Options, &policy.Priority, &policy.Match, &policy.ExternalIDs, &policy.Nexthops)
		} else {
			if policy.Priority == original.Priority && policy.Match == original.Match &&
				maps.Equal(policy.ExternalIDs, original.ExternalIDs) && slices.Equal(policy.Nexthops, original.Nexthops) {
				continue
			}
			ops, err = libovsdbops.UpdateLogicalRouterPoliciesOps(e.nbClient, ops, policy)
		}
		if err != nil {
			return nil, fmt.Errorf("update migrated policy %s: %w", policy.UUID, err)
		}
	}
	return ops, nil
}

func (e *EgressIPController) egressIPNATsForMigration(stale sets.Set[string]) ([]*nbdb.NAT, error) {
	nats, err := libovsdbops.FindNATsWithPredicate(e.nbClient, func(nat *nbdb.NAT) bool {
		return !stale.Has(nat.UUID) &&
			nat.ExternalIDs[libovsdbops.OwnerControllerKey.String()] == e.controllerName &&
			nat.ExternalIDs[libovsdbops.OwnerTypeKey.String()] == string(libovsdbops.EgressIPOwnerType)
	})
	if err != nil {
		return nil, fmt.Errorf("list EgressIP NATs for migration: %w", err)
	}
	return nats, nil
}

func (e *EgressIPController) migrateEgressIPNATMatchesOps(ops []ovsdb.Operation, nats []*nbdb.NAT, migration egressIPMigration) ([]ovsdb.Operation, error) {
	var retired []*nbdb.NAT
	var err error
	for _, nat := range nats {
		name, pod := getEIPLRPObjK8MetaData(nat.ExternalIDs)
		paired, local := migration.pairedSNATs[egressIPSource{name, pod, nat.LogicalIP}]
		if (local && !paired) || migration.catchAll.blocks(types.DefaultNetworkName, strings.Replace(pod, "/", "_", 1), name) {
			retired = append(retired, nat)
			continue
		}
		traffic, exists := migration.matches[name]
		if !exists {
			continue
		}
		match := traffic.match(net.ParseIP(nat.LogicalIP).To4() == nil)
		updated := *nat
		updated.Match = match
		updated.Priority = 0
		if match != "" {
			updated.Priority = types.EgressIPSelectiveNATPriority
		}
		if updated.Match == nat.Match && updated.Priority == nat.Priority {
			continue
		}
		ops, err = libovsdbops.UpdateNATOps(e.nbClient, ops, &updated)
		if err != nil {
			return nil, fmt.Errorf("update migrated NAT %s: %w", nat.UUID, err)
		}
	}
	ops, _, err = e.deleteStaleEgressIPNATsOps(ops, retired)
	return ops, err
}
