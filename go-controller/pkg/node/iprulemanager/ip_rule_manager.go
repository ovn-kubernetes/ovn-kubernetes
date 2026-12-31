// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package iprulemanager

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"sync"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	utilerrors "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/errors"
)

type Interface interface {
	Run(stopCh <-chan struct{}, syncPeriod time.Duration)
	Add(rule IPRule) error
	EnsureRules(rules ...IPRule) error
	AddWithMetadata(rule IPRule, metadata string) error
	Delete(rule IPRule) error
	DeleteWithoutRetry(rule IPRule) error
	DeleteWithMetadata(metadata string) error
	OwnPriority(priority int, installed ...IPRule) error
	OwnPriorityWithProtocol(priority int, protocol uint8, installed ...IPRule) error
}

// This struct should be updated whenever a new netlink.Rule field is used in the codebase.
type IPRule struct {
	Protocol uint8 // FRA_PROTOCOL identifies the rule creator. IPProto matches packet traffic.
	IPProto  int
	Dport    PortRange
	Sport    PortRange
	Priority int
	Table    int
	Family   int
	Mark     uint32
	Src      netip.Prefix
	Dst      netip.Prefix
}

// PortRange keeps optional ports comparable by value for IPRule map keys.
// Set distinguishes an explicit zero interval from an unconstrained port.
type PortRange struct {
	netlink.RulePortRange
	Set bool
}

// normalized matches Linux readback, which omits wildcard prefixes.
func (r IPRule) normalized() IPRule {
	if r.Src.Bits() == 0 {
		r.Src = netip.Prefix{}
	}
	if r.Dst.Bits() == 0 {
		r.Dst = netip.Prefix{}
	}
	return r
}

type deletionMode uint8

const (
	keepInstalled deletionMode = iota
	deleteOnReconcile
	deleteByOwner
)

type ruleState struct {
	metadata string
	deletion deletionMode
}

type Controller struct {
	mu    *sync.Mutex
	rules map[IPRule]ruleState
	// A wildcard delete can remove a more specific destination or transport
	// rule. Index potential matches by source to avoid scanning every pod.
	filteredBySource map[netip.Prefix]sets.Set[IPRule]
	// Stale rule cleanup is scoped by creator protocol. Zero owns the entire priority.
	ownPriorities map[int]uint8
	v4            bool
	v6            bool
}

func (r IPRule) String() string {
	s := fmt.Sprintf("priority:%d table:%d family:%d mark:0x%x", r.Priority, r.Table, r.Family, r.Mark)
	if r.Protocol != 0 {
		s += fmt.Sprintf(" protocol:%d", r.Protocol)
	}
	if r.Src.IsValid() {
		s += fmt.Sprintf(" src:%s", r.Src)
	}
	if r.Dst.IsValid() {
		s += fmt.Sprintf(" dst:%s", r.Dst)
	}
	if r.IPProto != 0 {
		s += fmt.Sprintf(" ipproto:%d", r.IPProto)
	}
	if r.Dport.Set {
		s += fmt.Sprintf(" dport:%d-%d", r.Dport.Start, r.Dport.End)
	}
	if r.Sport.Set {
		s += fmt.Sprintf(" sport:%d-%d", r.Sport.Start, r.Sport.End)
	}
	return s
}

// IPRuleFromNetlinkRule will extract relevant fields from a netlink rule.
// This function does not copy a netlink rule one-to-one.
// If additional fields are needed, they must be added to IPRule.
func IPRuleFromNetlinkRule(r *netlink.Rule) IPRule {
	rule := IPRule{
		Priority: r.Priority,
		Protocol: r.Protocol,
		IPProto:  r.IPProto,
		Table:    r.Table,
		Family:   r.Family,
		Mark:     r.Mark,
		Src:      ipNetToPrefix(r.Src),
		Dst:      ipNetToPrefix(r.Dst),
	}
	if r.Dport != nil {
		rule.Dport = PortRange{RulePortRange: *r.Dport, Set: true}
	}
	if r.Sport != nil {
		rule.Sport = PortRange{RulePortRange: *r.Sport, Set: true}
	}
	return rule.normalized()
}

func (r IPRule) toNetlinkRule() *netlink.Rule {
	nl := netlink.NewRule()
	nl.Priority = r.Priority
	nl.Protocol = r.Protocol
	nl.Table = r.Table
	nl.Family = r.Family
	nl.Mark = r.Mark
	nl.IPProto = r.IPProto
	if r.Dport.Set {
		port := r.Dport.RulePortRange
		nl.Dport = &port
	}
	if r.Sport.Set {
		port := r.Sport.RulePortRange
		nl.Sport = &port
	}
	nl.Src = prefixToIPNet(r.Src)
	nl.Dst = prefixToIPNet(r.Dst)
	return nl
}

func ipNetToPrefix(n *net.IPNet) netip.Prefix {
	if n == nil {
		return netip.Prefix{}
	}
	addr, ok := netip.AddrFromSlice(n.IP)
	if !ok {
		return netip.Prefix{}
	}
	ones, _ := n.Mask.Size()
	return netip.PrefixFrom(addr.Unmap(), ones)
}

func prefixToIPNet(p netip.Prefix) *net.IPNet {
	if !p.IsValid() {
		return nil
	}
	addr := p.Addr()
	var ipLen int
	if addr.Is4() {
		ipLen = net.IPv4len
	} else {
		ipLen = net.IPv6len
	}
	ip := addr.As16()
	return &net.IPNet{
		IP:   net.IP(ip[16-ipLen:]),
		Mask: net.CIDRMask(p.Bits(), ipLen*8),
	}
}

// NewController creates a new linux IP rule manager
func NewController(v4, v6 bool) *Controller {
	return &Controller{
		mu:               &sync.Mutex{},
		rules:            make(map[IPRule]ruleState),
		ownPriorities:    make(map[int]uint8),
		filteredBySource: make(map[netip.Prefix]sets.Set[IPRule]),
		v4:               v4,
		v6:               v6,
	}
}

// Run starts manages linux IP rules
func (rm *Controller) Run(stopCh <-chan struct{}, syncPeriod time.Duration) {
	var err error
	ticker := time.NewTicker(syncPeriod)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			rm.mu.Lock()
			if err = rm.reconcile(); err != nil {
				klog.Errorf("IP Rule manager: failed to reconcile (retry in %s): %v", syncPeriod.String(), err)
			}
			rm.mu.Unlock()
		}
	}
}

// Add ensures an IP rule is applied even if it is altered by something else, it will be restored
func (rm *Controller) Add(rule IPRule) error {
	return rm.AddWithMetadata(rule, "")
}

// AddWithMetadata ensures an IP rule along with its metadata is applied even if it is altered by something else, it will be restored
func (rm *Controller) AddWithMetadata(rule IPRule, metadata string) error {
	rule = rule.normalized()
	rm.mu.Lock()
	defer rm.mu.Unlock()

	if state, ok := rm.rules[rule]; !ok || state.deletion != keepInstalled {
		if err := netlink.RuleAdd(rule.toNetlinkRule()); err != nil && !errors.Is(err, syscall.EEXIST) {
			return fmt.Errorf("failed to add IP rule (%s): %w", rule.String(), err)
		}
	}

	rm.track(rule, metadata)

	return nil
}

// EnsureRules confirms the requested rules are installed even if the store
// already tracks them. Read the kernel inventory once for the whole batch.
func (rm *Controller) EnsureRules(rules ...IPRule) error {
	if len(rules) == 0 {
		return nil
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()

	existing, err := netlink.RuleList(netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("list installed IP rules: %w", err)
	}
	installed := make(map[IPRule]struct{}, len(existing))
	for _, rule := range existing {
		installed[IPRuleFromNetlinkRule(&rule)] = struct{}{}
	}
	for _, rule := range rules {
		rule = rule.normalized()
		if _, ok := installed[rule]; !ok {
			if err := netlink.RuleAdd(rule.toNetlinkRule()); err != nil {
				return fmt.Errorf("install missing IP rule (%s): %w", rule.String(), err)
			}
			installed[rule] = struct{}{}
		}
		rm.track(rule, "")
	}
	return nil
}

// Delete removes an IP rule and retries failed deletions during reconciliation.
func (rm *Controller) Delete(rule IPRule) error {
	return rm.delete(rule, deleteOnReconcile)
}

// DeleteWithoutRetry leaves a failed deletion to the caller, which owns the
// other dataplane state that must remain installed while the rule is active.
func (rm *Controller) DeleteWithoutRetry(rule IPRule) error {
	return rm.delete(rule, deleteByOwner)
}

func (rm *Controller) delete(rule IPRule, mode deletionMode) error {
	rule = rule.normalized()
	rm.mu.Lock()
	defer rm.mu.Unlock()
	if _, ok := rm.rules[rule]; !ok {
		return nil
	}
	return rm.removeRules(sets.New(rule), nil, mode)
}

// DeleteWithMetadata removes all rules managed with the specified metadata.
func (rm *Controller) DeleteWithMetadata(metadata string) error {
	if metadata == "" {
		return nil
	}
	rm.mu.Lock()
	defer rm.mu.Unlock()
	remove := sets.New[IPRule]()
	for rule, state := range rm.rules {
		if state.metadata == metadata {
			remove.Insert(rule)
		}
	}
	return rm.removeRules(remove, nil, deleteOnReconcile)
}

func (rm *Controller) track(rule IPRule, metadata string) {
	rm.rules[rule] = ruleState{metadata: metadata}
	if rule.Dst.IsValid() || rule.IPProto != 0 {
		if rm.filteredBySource[rule.Src] == nil {
			rm.filteredBySource[rule.Src] = sets.New[IPRule]()
		}
		rm.filteredBySource[rule.Src].Insert(rule)
	}
}

func (rm *Controller) forget(rule IPRule) {
	delete(rm.rules, rule)
	group := rm.filteredBySource[rule.Src]
	group.Delete(rule)
	if len(group) == 0 {
		delete(rm.filteredBySource, rule.Src)
	}
}

// Linux ignores an omitted destination or transport field in a delete request.
// An exact port range must match both endpoints, even for overlapping ranges.
func (rule IPRule) matchesDelete(request IPRule) bool {
	if !request.Dst.IsValid() {
		rule.Dst = netip.Prefix{}
	}
	if request.IPProto == 0 {
		rule.IPProto = 0
	}
	if request.Protocol == 0 {
		rule.Protocol = 0
	}
	if !request.Sport.Set {
		rule.Sport = PortRange{}
	}
	if !request.Dport.Set {
		rule.Dport = PortRange{}
	}
	return rule == request
}

// Caller holds rm.mu. Only the caller may retry selective steering while
// coordinating SNAT. Other failed deletes remain pending in the manager.
func (rm *Controller) removeRules(remove sets.Set[IPRule], installed []netlink.Rule, mode deletionMode) error {
	if len(remove) == 0 {
		return nil
	}
	// Linux can take an earlier TCP/443 rule when deleting all TCP.
	// Find potentially affected rules even if a prior attempt already
	// removed the wildcard and failed to restore its survivors.
	blockers := map[IPRule]int{}
	for rule := range remove {
		if state, managed := rm.rules[rule]; managed {
			state.deletion = mode
			rm.rules[rule] = state
		}
		for other := range rm.filteredBySource[rule.Src] {
			if other != rule && other.matchesDelete(rule) {
				blockers[other] = 0
			}
		}
	}
	// Startup already has a dump. A live delete only needs one if ambiguous.
	if installed == nil && len(blockers) > 0 {
		var err error
		installed, err = netlink.RuleList(netlink.FAMILY_ALL)
		if err != nil {
			return fmt.Errorf("list rules before wildcard deletion: %w", err)
		}
	}
	var errs []error
	if installed == nil {
		for rule := range remove {
			if err := rm.deleteInstalled(rule, rule.toNetlinkRule()); err != nil {
				errs = append(errs, err)
			} else {
				rm.forget(rule)
			}
		}
		return utilerrors.Join(errs...)
	}
	// A blocker only needs to move if it precedes a matching deletion.
	// Record the last such request, then delete in kernel order.
	if len(blockers) > 0 {
		for i, r := range installed {
			key := IPRuleFromNetlinkRule(&r)
			if !remove.Has(key) {
				continue
			}
			for other := range rm.filteredBySource[key.Src] {
				if other != key && other.matchesDelete(key) {
					blockers[other] = i
				}
			}
		}
	}
	for i, r := range installed {
		key := IPRuleFromNetlinkRule(&r)
		if !remove.Has(key) && blockers[key] <= i {
			continue
		}
		if err := rm.deleteInstalled(key, &r); err != nil {
			errs = append(errs, err)
		}
	}
	if len(blockers) > 0 {
		if err := rm.verifyDeletion(remove, blockers); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		for rule := range remove {
			rm.forget(rule)
		}
	}
	return utilerrors.Join(errs...)
}

func (rm *Controller) deleteInstalled(key IPRule, rule *netlink.Rule) error {
	if err := netlink.RuleDel(rule); err != nil && !errors.Is(err, syscall.ENOENT) {
		if _, managed := rm.rules[key]; managed {
			return fmt.Errorf("failed to delete IP rule (%s): %w", key, err)
		}
		return fmt.Errorf("failed to delete stale IP rule (%s) found at priority %d: %w", key, rule.Priority, err)
	}
	return nil
}

// Confirm the retired rules are gone and restore any missing survivors
// before releasing the manager lock, even after a partial delete failure.
func (rm *Controller) verifyDeletion(remove sets.Set[IPRule], affected map[IPRule]int) error {
	var errs []error
	current, err := netlink.RuleList(netlink.FAMILY_ALL)
	if err != nil {
		errs = append(errs, fmt.Errorf("verify wildcard deletion: %w", err))
	}
	for _, r := range current {
		key := IPRuleFromNetlinkRule(&r)
		if remove.Has(key) {
			errs = append(errs, fmt.Errorf("IP rule still installed after deletion: %s", key))
		}
		delete(affected, key)
	}
	for rule := range affected {
		if remove.Has(rule) || rm.rules[rule].deletion != keepInstalled {
			continue
		}
		if err := netlink.RuleAdd(rule.toNetlinkRule()); err != nil && !errors.Is(err, syscall.EEXIST) {
			errs = append(errs, fmt.Errorf("restore retained IP rule (%s): %w", rule, err))
		}
	}
	return utilerrors.Join(errs...)
}

// OwnPriority removes all untracked rules at a reserved priority.
func (rm *Controller) OwnPriority(priority int, installed ...IPRule) error {
	return rm.OwnPriorityWithProtocol(priority, 0, installed...)
}

// OwnPriorityWithProtocol limits stale rule cleanup to the given creator at a
// shared priority. A zero protocol reserves the entire priority.
func (rm *Controller) OwnPriorityWithProtocol(priority int, protocol uint8, installed ...IPRule) error {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	// Retain the caller's validated installed rules before the first stale-rule sweep.
	for _, rule := range installed {
		rm.track(rule.normalized(), "")
	}
	rm.ownPriorities[priority] = protocol
	return rm.reconcile()
}

func (rm *Controller) reconcile() error {
	start := time.Now()
	defer func() {
		klog.V(5).Infof("Reconciling IP rules took %v", time.Since(start))
	}()
	var family int
	if rm.v4 && rm.v6 {
		family = netlink.FAMILY_ALL
	} else if rm.v4 {
		family = netlink.FAMILY_V4
	} else if rm.v6 {
		family = netlink.FAMILY_V6
	}

	rulesFound, err := netlink.RuleList(family)
	if err != nil {
		return fmt.Errorf("failed to list IP rules: %w", err)
	}
	var errs []error
	remove := sets.New[IPRule]()
	notInNetlink := maps.Clone(rm.rules)
	for _, r := range rulesFound {
		rule := IPRuleFromNetlinkRule(&r)
		if state, ok := rm.rules[rule]; ok {
			delete(notInNetlink, rule)
			if state.deletion == deleteOnReconcile {
				remove.Insert(rule)
			}
		} else if protocol, owned := rm.ownPriorities[r.Priority]; owned && (protocol == 0 || protocol == r.Protocol) {
			klog.Infof("Rule manager: deleting stale IP rule (%s) found at priority %d", rule.String(), r.Priority)
			remove.Insert(rule)
		}
	}
	if err = rm.removeRules(remove, rulesFound, deleteOnReconcile); err != nil {
		errs = append(errs, err)
	}
	for rule, state := range notInNetlink {
		switch state.deletion {
		case deleteByOwner:
			// The owner may already have withdrawn SNAT. Keep the key so its
			// retry can repair narrower rules even if the wildcard is gone.
			continue
		case deleteOnReconcile:
			rm.forget(rule)
			continue
		}
		if err = netlink.RuleAdd(rule.toNetlinkRule()); err != nil && !errors.Is(err, syscall.EEXIST) {
			errs = append(errs, fmt.Errorf("failed to add IP rule (%s): %w", rule.String(), err))
		}
	}
	return utilerrors.Join(errs...)
}
