// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressip

import (
	"context"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/knftables"

	ovnconfig "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	eipv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/egressip/v1"
	trafficv1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/trafficclass/v1"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/iprulemanager"
	nodenft "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/nftables"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

const selectiveSNATChain = "egress-ip-snat-filtered"

func (c *Controller) onTrafficClassAdd(obj interface{}, initial bool) {
	// Initial EgressIP events already queue every existing owner.
	if !initial {
		c.onTrafficClassChange(obj)
	}
}

// A class change can reject a winner or promote a previously rejected peer.
// Queue every selective owner, including owners that no longer select this class.
func (c *Controller) onTrafficClassChange(_ interface{}) {
	c.enqueueSelectivePeers()
}

func (c *Controller) onTrafficClassUpdate(old, new interface{}) {
	before := old.(*trafficv1.TrafficClass)
	after := new.(*trafficv1.TrafficClass)
	if reflect.DeepEqual(before.Labels, after.Labels) && reflect.DeepEqual(before.Spec, after.Spec) {
		return
	}
	c.enqueueSelectivePeers()
}

func containsRoute(routes []netlink.Route, candidate netlink.Route) bool {
	for _, route := range routes {
		if util.RouteEqual(&route, &candidate) {
			return true
		}
	}
	return false
}

// Keep a working SNAT path if steering cannot be removed. Rule claims remain
// until SNAT withdrawal succeeds, so a peer cannot activate in between.
func (c *Controller) withdrawObsoleteSelectiveSteering(ctx context.Context, owner string, applied *state, desired *config) error {
	var errs []error
	var reverted []*podIPConfig
	var restore []iprulemanager.IPRule
	obsolete := false
	for namespace, pods := range applied.namespacesWithPodIPConfigs {
		for podKey, entries := range pods {
			wanted := desired.podConfigs(namespace, podKey)
			recheck := false
			for _, entry := range entries.elems {
				if !entry.trafficMatch.CIDR.IsValid() {
					continue
				}
				if wanted != nil && wanted.has(entry) {
					// SNAT stays ready when withdrawal fails. If the selector
					// reverts, confirm the wildcard and any rules it displaced.
					if entry.failed && entry.snatReady {
						reverted = append(reverted, entry)
						recheck = true
					}
					continue
				}
				obsolete = true
				if !entry.snatReady {
					continue
				}
				entry.failed = true
				if err := c.deleteSelectiveIPRule(entry.ipRule); err != nil {
					errs = append(errs, err)
					continue
				}
				entry.snatReady = false
			}
			if recheck {
				for _, entry := range entries.elems {
					if entry.snatReady && wanted.has(entry) {
						restore = append(restore, entry.ipRule)
					}
				}
			}
		}
	}
	if len(restore) > 0 {
		if err := c.ruleManager.EnsureRules(restore...); err != nil {
			errs = append(errs, fmt.Errorf("%w: restore selective steering: %w", errSelectiveCleanup, err))
		} else {
			for _, entry := range reverted {
				entry.failed = false
			}
		}
	}
	if obsolete {
		if err := c.syncSelectiveSNAT(ctx, owner, applied); err != nil {
			errs = append(errs, fmt.Errorf("%w: %w", errSelectiveCleanup, err))
		}
	}
	return utilerrors.Join(errs...)
}

// Withdraw only newly installed steering. If deletion fails, matching traffic
// can still use the selected table without SNAT until the next successful retry.
func (c *Controller) rollbackSelectiveIPRules(ctx context.Context, owner string, applied *state, installed []iprulemanager.IPRule) error {
	if len(installed) == 0 {
		return nil
	}
	rules := sets.New(installed...)
	for _, pods := range applied.namespacesWithPodIPConfigs {
		for _, configs := range pods {
			for _, entry := range configs.elems {
				if entry.trafficMatch.CIDR.IsValid() && rules.Has(entry.ipRule) {
					entry.snatReady = false
					entry.failed = true
				}
			}
		}
	}
	// Keep overlapping peers blocked until the kernel has withdrawn the SNAT rules.
	applied.rollbackRules = rules.UnsortedList()
	if err := c.syncSelectiveSNAT(ctx, owner, applied); err != nil {
		return fmt.Errorf("%w: %w", errSelectiveCleanup, err)
	}
	var errs []error
	applied.rollbackRules = applied.rollbackRules[:0]
	for rule := range rules {
		if err := c.deleteOwnedIPRule(owner, rule); err != nil {
			applied.rollbackRules = append(applied.rollbackRules, rule)
			errs = append(errs, err)
		}
	}
	return utilerrors.Join(errs...)
}

// Caller holds the owner's cache lock. Copy its contribution before publishing;
// no worker reads another owner's mutable applied state.
func (c *Controller) syncSelectiveSNAT(ctx context.Context, owner string, applied *state) error {
	var contribution []string
	if applied != nil {
		for _, pods := range applied.namespacesWithPodIPConfigs {
			for _, pod := range pods {
				for _, config := range pod.elems {
					if config.snatReady && config.trafficMatch.CIDR.IsValid() {
						contribution = append(contribution, selectiveSNATRule(config))
					}
				}
			}
		}
	}
	slices.Sort(contribution)
	contribution = slices.Compact(contribution)
	c.snatMutex.Lock()
	defer c.snatMutex.Unlock()
	if !c.snatDirty && slices.Equal(c.snatRules[owner], contribution) {
		return nil
	}
	if len(contribution) == 0 {
		delete(c.snatRules, owner)
	} else {
		c.snatRules[owner] = contribution
	}
	// Retain contributions on transaction failure so the next publication retries them.
	var rules []string
	for _, ownerRules := range c.snatRules {
		rules = append(rules, ownerRules...)
	}
	err := c.syncSelectiveSNATRules(ctx, rules)
	c.snatDirty = err != nil
	return err
}

func (c *Controller) syncSelectiveSNATRules(ctx context.Context, rules []string) error {
	if !ovnconfig.OVNKubernetesFeature.EnableTrafficClass {
		return nil
	}
	slices.Sort(rules)
	rules = slices.Compact(rules)
	nft, err := nodenft.GetNFTablesHelper()
	if err != nil {
		return fmt.Errorf("get nftables helper for selective SNAT: %w", err)
	}
	tx := nft.NewTransaction()
	tx.Add(&knftables.Chain{Name: selectiveSNATChain})
	tx.Flush(&knftables.Chain{Name: selectiveSNATChain})
	for _, rule := range rules {
		tx.Add(&knftables.Rule{Chain: selectiveSNATChain, Rule: rule})
	}
	if err := nft.Run(ctx, tx); err != nil {
		return fmt.Errorf("replace selective SNAT rules: %w", err)
	}
	return nil
}

func selectiveSNATRule(config *podIPConfig) string {
	family := "ip"
	if config.v6 {
		family = "ip6"
	}
	d := config.trafficMatch
	parts := []string{family, "saddr", config.snatKey, "oifname", fmt.Sprintf("%q", config.ifName), family, "daddr", d.CIDR.String()}
	if d.HasL4Filter() {
		protocol := d.ProtocolName()
		parts = append(parts, "meta", "l4proto", protocol)
		if d.DestinationPort != (egressip.PortRange{}) {
			parts = append(parts, protocol, "dport", d.DestinationPort.String())
		}
		if d.SourcePort != (egressip.PortRange{}) {
			parts = append(parts, protocol, "sport", d.SourcePort.String())
		}
	}
	parts = append(parts, "snat", family, "to", config.snatValue)
	return strings.Join(parts, " ")
}

// All selective peers may change winners when one owner is edited or removed.
func (c *Controller) enqueueSelectivePeers() {
	if !ovnconfig.OVNKubernetesFeature.EnableTrafficClass {
		return
	}
	eips, err := c.eIPLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("Failed to list selective EgressIPs: %v", err)
		return
	}
	for _, eip := range eips {
		if egressip.HasTrafficSelector(eip.Spec) {
			c.eIPQueue.Add(eip.Name)
		}
	}
}

// Linux ignores a /0 destination when comparing policy rules. Adding it after
// a narrower rule can return EEXIST, and deleting it can remove that rule.
// Use two explicit prefixes for both steering and SNAT, once per owner.
func hostDestinations(destinations []egressip.Destination) []egressip.Destination {
	if !slices.ContainsFunc(destinations, func(d egressip.Destination) bool { return d.CIDR.Bits() == 0 }) {
		return destinations
	}
	// The resolver already removed duplicates, but a class may also select
	// either half explicitly with the same transport filters.
	explicit := sets.New(destinations...)
	result := make([]egressip.Destination, 0, len(destinations)+1)
	for _, d := range destinations {
		if d.CIDR.Bits() != 0 {
			result = append(result, d)
			continue
		}
		halves := [2]string{"0.0.0.0/1", "128.0.0.0/1"}
		if d.CIDR.Addr().Is6() {
			halves = [2]string{"::/1", "8000::/1"}
		}
		for _, half := range halves {
			d.CIDR = netip.MustParsePrefix(half)
			if !explicit.Has(d) {
				result = append(result, d)
			}
		}
	}
	return result
}

// resolvePodTraffic snapshots peers once per owner reconciliation or startup repair.
func (c *Controller) resolvePodTraffic(eips []*eipv1.EgressIP) (egressip.PodTrafficSelection, error) {
	if !ovnconfig.OVNKubernetesFeature.EnableTrafficClass {
		return nil, nil
	}
	classes, err := c.trafficLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list TrafficClasses for host traffic selection: %w", err)
	}
	return c.trafficSelection.Resolve(eips, classes)
}

func acceptsPodTraffic(selection egressip.PodTrafficSelection, conflicts egressip.TrafficConflictCache, eip *eipv1.EgressIP, pod *corev1.Pod, namespace *corev1.Namespace) bool {
	if !egressip.HasTrafficSelector(eip.Spec) {
		return true
	}
	selected := selection.SelectPodWithCache(pod, namespace.Labels, conflicts)
	conflict, included := selected[eip.Name]
	return included && conflict == nil
}
