// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressip

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/vishvananda/netlink"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/iprulemanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/routemanager"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

var errSelectiveCleanup = errors.New("selective EgressIP cleanup is pending")

// Publish applied SNAT state even if pruning startup claims fails.
func (c *Controller) syncOwnedResources(ctx context.Context, owner string, applied *state) error {
	pruneErr := c.pruneOwnedResources(owner, applied)
	snatErr := c.syncSelectiveSNAT(ctx, owner, applied)
	return utilerrors.Join(pruneErr, snatErr)
}

// Claim changes and manager operations share a lock so a last-owner deletion
// cannot race with another owner acquiring the same resource.
func (c *Controller) addOwnedIPRule(owner string, rule iprulemanager.IPRule) error {
	c.ruleOwnersMutex.Lock()
	defer c.ruleOwnersMutex.Unlock()
	// A peer's old rule can still steer traffic after a selector change.
	// Hold the claim lock across the check and installation.
	if rule.Priority == ruleTrafficPriority {
		destination := ruleDestination(rule)
		for applied, peer := range c.selectiveRules[sourceOfRule(rule)] {
			if peer == owner || !destination.Overlaps(ruleDestination(applied)) {
				continue
			}
			if c.ruleWaiters[applied] == nil {
				c.ruleWaiters[applied] = sets.New[string]()
			}
			c.ruleWaiters[applied].Insert(owner)
			return fmt.Errorf("EgressIP %s is waiting for %s to withdraw overlapping IP rule %s", owner, peer, applied.String())
		}
	}
	if err := c.ruleManager.Add(rule); err != nil {
		return fmt.Errorf("add IP rule for EgressIP %s: %w", owner, err)
	}
	if c.ruleOwners[owner] == nil {
		c.ruleOwners[owner] = sets.New[iprulemanager.IPRule]()
	}
	c.ruleOwners[owner].Insert(rule)
	c.indexSelectiveRule(owner, rule)
	return nil
}

type ruleSource struct {
	family int
	prefix netip.Prefix
}

func sourceOfRule(rule iprulemanager.IPRule) ruleSource {
	return ruleSource{family: rule.Family, prefix: rule.Src}
}

// Caller holds ruleOwnersMutex or is restoring claims before workers start.
func (c *Controller) indexSelectiveRule(owner string, rule iprulemanager.IPRule) {
	if rule.Priority != ruleTrafficPriority {
		return
	}
	source := sourceOfRule(rule)
	if c.selectiveRules[source] == nil {
		c.selectiveRules[source] = map[iprulemanager.IPRule]string{}
	}
	c.selectiveRules[source][rule] = owner
}

func ruleDestination(rule iprulemanager.IPRule) egressip.Destination {
	dst := rule.Dst
	if !dst.IsValid() {
		// Linux represents a wildcard destination as an unset prefix.
		dst = netip.PrefixFrom(rule.Src.Addr(), 0).Masked()
	}
	return egressip.Destination{
		CIDR: dst, Protocol: egressip.Protocol(rule.IPProto),
		SourcePort:      egressip.PortRange{Start: rule.Sport.Start, End: rule.Sport.End},
		DestinationPort: egressip.PortRange{Start: rule.Dport.Start, End: rule.Dport.End},
	}
}

func (c *Controller) removeRuleWaiter(owner string) {
	c.ruleOwnersMutex.Lock()
	defer c.ruleOwnersMutex.Unlock()
	for rule, waiters := range c.ruleWaiters {
		waiters.Delete(owner)
		if len(waiters) == 0 {
			delete(c.ruleWaiters, rule)
		}
	}
}

func (c *Controller) deleteOwnedIPRule(owner string, rule iprulemanager.IPRule) error {
	c.ruleOwnersMutex.Lock()
	defer c.ruleOwnersMutex.Unlock()
	shared := false
	for peer, rules := range c.ruleOwners {
		if peer != owner && rules.Has(rule) {
			shared = true
			break
		}
	}
	if !shared {
		remove := c.ruleManager.Delete
		if rule.Priority == ruleTrafficPriority {
			// The owner coordinates selective steering with its SNAT state.
			remove = c.deleteSelectiveIPRule
		}
		if err := remove(rule); err != nil {
			return fmt.Errorf("delete IP rule for EgressIP %s: %w", owner, err)
		}
		for waiter := range c.ruleWaiters[rule] {
			c.eIPQueue.Add(waiter)
		}
		delete(c.ruleWaiters, rule)
		if rule.Priority == ruleTrafficPriority {
			source := sourceOfRule(rule)
			delete(c.selectiveRules[source], rule)
			if len(c.selectiveRules[source]) == 0 {
				delete(c.selectiveRules, source)
			}
		}
	}
	c.ruleOwners[owner].Delete(rule)
	if len(c.ruleOwners[owner]) == 0 {
		delete(c.ruleOwners, owner)
	}
	return nil
}

func (c *Controller) deleteSelectiveIPRule(rule iprulemanager.IPRule) error {
	if err := c.ruleManager.DeleteWithoutRetry(rule); err != nil {
		return fmt.Errorf("%w: %w", errSelectiveCleanup, err)
	}
	return nil
}

// Apply one uplink's routes against a fresh inventory under the claim lock.
func (c *Controller) addOwnedRoutes(owner string, applied *eIPConfig, routes []netlink.Route, selective bool) error {
	c.routeOwnersMutex.Lock()
	defer c.routeOwnersMutex.Unlock()
	current, err := c.currentUplinkRoutes(routes[0])
	if err != nil {
		return err
	}
	currentByDestination := indexHostRoutes(current)
	if selective {
		wanted := indexHostRoutes(routes)
		for _, route := range current {
			if !containsRoute(wanted[routeDestinationFor(route)], route) {
				return fmt.Errorf("uplink route changed before applying EgressIP %s routes", owner)
			}
		}
	}
	var installed hostRouteIndex
	if selective {
		installed, err = readHostRouteIndex(routes[0])
		if err != nil {
			return err
		}
	}

	// A plan covers one uplink and family. Index those claims once while
	// holding the lock instead of scanning unrelated owners for each route.
	claims := make(hostRouteIndex)
	peers := map[string]hostRouteIndex{owner: make(hostRouteIndex)}
	for peer, owned := range c.routeOwners {
		for _, route := range owned {
			if !sameUplinkRouteTable(routes[0], route) {
				continue
			}
			key := routeDestinationFor(route)
			claims[key] = append(claims[key], route)
			if peers[peer] == nil {
				peers[peer] = make(hostRouteIndex)
			}
			peers[peer][key] = append(peers[peer][key], route)
		}
	}
	appliedRoutes := indexHostRoutes(applied.routes)
	for _, route := range routes {
		key := routeDestinationFor(route)
		if !containsRoute(currentByDestination[key], route) {
			return fmt.Errorf("uplink route changed before applying EgressIP route %s", route.String())
		}
		var obsolete []netlink.Route
		for _, claimed := range claims[key] {
			if !containsRouteKey(currentByDestination[key], claimed) && !containsRouteKey(obsolete, claimed) {
				obsolete = append(obsolete, claimed)
			}
		}
		confirm := selective || len(obsolete) > 0
		if confirm && installed == nil {
			installed, err = readHostRouteIndex(route)
			if err != nil {
				return err
			}
		}
		if confirm && !installed.matches(route) {
			var restored netlink.Route
			restored, err = c.routeManager.Restore(route)
			if err == nil {
				installed[key] = append(installed[key], restored)
			}
		} else {
			err = c.routeManager.Add(route)
		}
		if err != nil {
			return fmt.Errorf("add route for EgressIP %s: %w", owner, err)
		}
		// An idle peer needs its claim even if the discovering owner retires.
		for peer, index := range peers {
			if containsRoute(index[key], route) {
				continue
			}
			c.recordOwnedRoute(peer, route)
			index[key] = append(slices.DeleteFunc(index[key], func(claimed netlink.Route) bool {
				return routemanager.SameKey(claimed, route)
			}), route)
		}
		if err := c.deleteSharedRoutesLocked(obsolete); err != nil {
			return err
		}
		delete(claims, key)
		if !containsRoute(appliedRoutes[key], route) {
			applied.routes = append(applied.routes, route)
			appliedRoutes[key] = append(appliedRoutes[key], route)
		}
	}
	return nil
}

func containsRouteKey(routes []netlink.Route, candidate netlink.Route) bool {
	return slices.ContainsFunc(routes, func(route netlink.Route) bool {
		return routemanager.SameKey(route, candidate)
	})
}

type routeDestination struct {
	table int
	dst   string
	tos   int
}

func routeDestinationFor(route netlink.Route) routeDestination {
	return routeDestination{table: route.Table, dst: route.Dst.String(), tos: route.Tos}
}

// Group policy-table routes by destination. Match forwarding attributes and
// metric with the route manager's comparison before considering a route ready.
type hostRouteIndex map[routeDestination][]netlink.Route

func indexHostRoutes(routes []netlink.Route) hostRouteIndex {
	index := make(hostRouteIndex, len(routes))
	for _, route := range routes {
		key := routeDestinationFor(route)
		index[key] = append(index[key], route)
	}
	return index
}

func (index hostRouteIndex) matches(wanted netlink.Route) bool {
	return slices.ContainsFunc(index[routeDestinationFor(wanted)], func(installed netlink.Route) bool {
		return routemanager.Matches(wanted, installed)
	})
}

func readHostRouteIndex(route netlink.Route) (hostRouteIndex, error) {
	filter, mask := filterRouteByLinkTable(route.LinkIndex, route.Table)
	routes, err := util.GetNetLinkOps().RouteListFiltered(util.GetIPFamily(isIPv6UplinkRoute(route)), filter, mask)
	if err != nil {
		return nil, fmt.Errorf("list installed EgressIP routes for table %d: %w", route.Table, err)
	}
	return indexHostRoutes(routes), nil
}

func sameRouteDestination(a, b netlink.Route) bool {
	a.Priority = b.Priority
	return routemanager.SameKey(a, b)
}

func isIPv6UplinkRoute(route netlink.Route) bool {
	return route.Family == netlink.FAMILY_V6 || route.Dst != nil && route.Dst.IP.To4() == nil
}

func sameUplinkRouteTable(a, b netlink.Route) bool {
	return a.LinkIndex == b.LinkIndex && a.Table == b.Table && isIPv6UplinkRoute(a) == isIPv6UplinkRoute(b)
}

// Read under the claim lock so a stale worker cannot overwrite a peer's newer route.
func (c *Controller) currentUplinkRoutes(route netlink.Route) ([]netlink.Route, error) {
	link, err := util.GetNetLinkOps().LinkByIndex(route.LinkIndex)
	if err != nil {
		return nil, fmt.Errorf("get uplink for EgressIP route %s: %w", route.String(), err)
	}
	isV6 := isIPv6UplinkRoute(route)
	var managedAddresses sets.Set[string]
	if isV6 {
		managedAddresses, err = c.getAnnotation()
		if err != nil {
			return nil, err
		}
	}
	return generateRoutesForLink(link, isV6, managedAddresses)
}

// Caller holds routeOwnersMutex, or is repairing the node before workers start.
func (c *Controller) recordOwnedRoute(owner string, route netlink.Route) {
	for i, existing := range c.routeOwners[owner] {
		if routemanager.SameKey(existing, route) {
			c.routeOwners[owner][i] = route
			return
		}
	}
	c.routeOwners[owner] = append(c.routeOwners[owner], route)
}

// A live owner still on this uplink can observe a withdrawal before its peers.
func (c *Controller) deleteWithdrawnRoute(owner string, route netlink.Route) error {
	c.routeOwnersMutex.Lock()
	defer c.routeOwnersMutex.Unlock()
	current, err := c.currentUplinkRoutes(route)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(current, func(candidate netlink.Route) bool { return sameRouteDestination(candidate, route) }) {
		return fmt.Errorf("uplink route changed before removing EgressIP route %s", route.String())
	}
	if err := c.deleteWithdrawnRoutesLocked(route); err != nil {
		return fmt.Errorf("delete withdrawn uplink routes for EgressIP %s: %w", owner, err)
	}
	return nil
}

// The caller confirmed the uplink no longer advertises this destination.
func (c *Controller) deleteWithdrawnRoutesLocked(route netlink.Route) error {
	withdrawn := []netlink.Route{route}
	for _, routes := range c.routeOwners {
		for _, claimed := range routes {
			if sameRouteDestination(claimed, route) &&
				!slices.ContainsFunc(withdrawn, func(other netlink.Route) bool { return routemanager.SameKey(other, claimed) }) {
				withdrawn = append(withdrawn, claimed)
			}
		}
	}
	if err := c.deleteSharedRoutesLocked(withdrawn); err != nil {
		return fmt.Errorf("delete withdrawn uplink routes for %s: %w", route.String(), err)
	}
	return nil
}

func (c *Controller) deleteSharedRoutesLocked(routes []netlink.Route) error {
	var errs []error
	for _, route := range routes {
		if err := c.deleteSharedRouteLocked(route); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

// Caller holds routeOwnersMutex. Drop every claim only after removing the route.
func (c *Controller) deleteSharedRouteLocked(route netlink.Route) error {
	if err := c.routeManager.Del(route); err != nil {
		return fmt.Errorf("delete obsolete uplink route %s: %w", route.String(), err)
	}
	for peer := range c.routeOwners {
		c.forgetRouteClaim(peer, route)
	}
	return nil
}

func (c *Controller) deleteOwnedRoute(owner string, route netlink.Route) error {
	c.routeOwnersMutex.Lock()
	defer c.routeOwnersMutex.Unlock()
	return c.deleteOwnedRouteLocked(owner, route)
}

// Caller holds routeOwnersMutex so metric replacement cannot move the claim mid-delete.
func (c *Controller) deleteOwnedRouteLocked(owner string, route netlink.Route) error {
	shared := false
	for peer, routes := range c.routeOwners {
		if peer != owner && slices.ContainsFunc(routes, func(other netlink.Route) bool {
			return routemanager.SameKey(other, route)
		}) {
			shared = true
			break
		}
	}
	if !shared {
		if err := c.routeManager.Del(route); err != nil {
			return fmt.Errorf("delete route for EgressIP %s: %w", owner, err)
		}
	}
	c.forgetRouteClaim(owner, route)
	return nil
}

// Caller holds routeOwnersMutex.
func (c *Controller) forgetRouteClaim(owner string, route netlink.Route) {
	c.routeOwners[owner] = slices.DeleteFunc(c.routeOwners[owner], func(other netlink.Route) bool {
		return routemanager.SameKey(other, route)
	})
	if len(c.routeOwners[owner]) == 0 {
		delete(c.routeOwners, owner)
	}
}

// A first reconciliation may replace claims seeded by startup repair without
// having an applied cache entry. Keep only claims represented by its new state.
// Caller holds the owner's cache lock.
func (c *Controller) pruneOwnedResources(owner string, applied *state) error {
	wantedRules := sets.New[iprulemanager.IPRule]()
	var wantedRoutes []netlink.Route
	if applied != nil {
		for _, pods := range applied.namespacesWithPodIPConfigs {
			for _, configs := range pods {
				for _, config := range configs.elems {
					wantedRules.Insert(config.ipRule)
				}
			}
		}
		wantedRoutes = applied.eIPConfig.routes
	}
	c.ruleOwnersMutex.Lock()
	obsoleteRules := c.ruleOwners[owner].Difference(wantedRules)
	c.ruleOwnersMutex.Unlock()
	var errs []error
	for rule := range obsoleteRules {
		if err := c.deleteOwnedIPRule(owner, rule); err != nil {
			errs = append(errs, err)
		}
	}
	c.routeOwnersMutex.Lock()
	defer c.routeOwnersMutex.Unlock()
	var current []netlink.Route
	withdrawn := sets.New[routeDestination]()
	for _, route := range slices.Clone(c.routeOwners[owner]) {
		// The applied snapshot describes the destinations this owner uses.
		// Its route metrics can be stale if a peer refreshed the shared table.
		if slices.ContainsFunc(wantedRoutes, func(wanted netlink.Route) bool {
			return sameRouteDestination(wanted, route)
		}) {
			continue
		}
		// The snapshot can predate a newly shared prefix. Retain it while
		// the owner uses this uplink and the kernel still advertises it.
		if len(wantedRoutes) > 0 && sameUplinkRouteTable(wantedRoutes[0], route) {
			if current == nil {
				var err error
				current, err = c.currentUplinkRoutes(route)
				if err != nil {
					return utilerrors.Join(append(errs, err)...)
				}
			}
			if slices.ContainsFunc(current, func(candidate netlink.Route) bool {
				return sameRouteDestination(candidate, route)
			}) {
				continue
			}
			key := routeDestinationFor(route)
			if !withdrawn.Has(key) {
				withdrawn.Insert(key)
				errs = append(errs, c.deleteWithdrawnRoutesLocked(route))
			}
			continue
		}
		if err := c.deleteOwnedRouteLocked(owner, route); err != nil {
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}
