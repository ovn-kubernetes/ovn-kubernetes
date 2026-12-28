// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"net"
	"strings"

	mnpapi "github.com/k8snetworkplumbingwg/multi-networkpolicy/pkg/apis/k8s.cni.cncf.io/v1beta1"

	knet "k8s.io/api/networking/v1"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/metrics"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

const PolicyForAnnotation = "k8s.v1.cni.cncf.io/policy-for"

// recordMultiPolicyProgrammed counts a multi-network policy that this controller has just
// programmed. A retried or repeated add of the same policy is counted once. After network
// cleanup nothing is counted: stopping a controller does not wait for an event handler that is
// already running, and its policy is gone with the network.
func (bsnc *BaseUserDefinedNetworkController) recordMultiPolicyProgrammed(policyKey string) {
	bsnc.programmedMultiPoliciesLock.Lock()
	defer bsnc.programmedMultiPoliciesLock.Unlock()
	if bsnc.programmedMultiPoliciesClosed {
		return
	}
	if _, ok := bsnc.programmedMultiPolicies[policyKey]; ok {
		return
	}
	if bsnc.programmedMultiPolicies == nil {
		bsnc.programmedMultiPolicies = map[string]struct{}{}
	}
	bsnc.programmedMultiPolicies[policyKey] = struct{}{}
	metrics.UpdateMultiNetworkPolicyCount(1)
}

// recordMultiPolicyRemoved uncounts a multi-network policy that this controller has just
// removed. Deletes run on every network controller, including those that never programmed the
// policy, so only a policy counted here is uncounted.
func (bsnc *BaseUserDefinedNetworkController) recordMultiPolicyRemoved(policyKey string) {
	bsnc.programmedMultiPoliciesLock.Lock()
	defer bsnc.programmedMultiPoliciesLock.Unlock()
	if _, ok := bsnc.programmedMultiPolicies[policyKey]; !ok {
		return
	}
	delete(bsnc.programmedMultiPolicies, policyKey)
	metrics.UpdateMultiNetworkPolicyCount(-1)
}

// forgetProgrammedMultiPolicies uncounts every multi-network policy this controller still holds.
// Network cleanup removes the policies' OVN entities in bulk, without a delete event per policy,
// so without this a deleted network would stay in the count. The controller counts nothing after
// this, since the network manager discards a controller once it is cleaned up.
func (bsnc *BaseUserDefinedNetworkController) forgetProgrammedMultiPolicies() {
	bsnc.programmedMultiPoliciesLock.Lock()
	defer bsnc.programmedMultiPoliciesLock.Unlock()
	bsnc.programmedMultiPoliciesClosed = true
	if len(bsnc.programmedMultiPolicies) == 0 {
		return
	}
	metrics.UpdateMultiNetworkPolicyCount(-float64(len(bsnc.programmedMultiPolicies)))
	bsnc.programmedMultiPolicies = nil
}

func (bsnc *BaseUserDefinedNetworkController) syncMultiNetworkPolicies(_ context.Context, multiPolicies []interface{}) error {
	expectedPolicies := make(map[string]map[string]bool)
	for _, npInterface := range multiPolicies {
		policy, ok := npInterface.(*mnpapi.MultiNetworkPolicy)
		if !ok {
			return fmt.Errorf("spurious object in syncMultiNetworkPolicies: %v", npInterface)
		}
		if !bsnc.shouldApplyMultiPolicy(policy) {
			klog.V(5).Infof("[network (%s)] skipping syncing policy %s/%s",
				bsnc.GetNetworkName(), policy.Namespace, policy.Name)
			continue
		}
		if nsMap, ok := expectedPolicies[policy.Namespace]; ok {
			nsMap[policy.Name] = true
		} else {
			expectedPolicies[policy.Namespace] = map[string]bool{
				policy.Name: true,
			}
		}
	}

	return bsnc.syncNetworkPoliciesCommon(expectedPolicies)
}

func (bsnc *BaseUserDefinedNetworkController) shouldApplyMultiPolicy(mpolicy *mnpapi.MultiNetworkPolicy) bool {
	policyForAnnot, ok := mpolicy.Annotations[PolicyForAnnotation]
	if !ok {
		klog.V(5).Infof("%s annotation not defined in multi-policy %s/%s", PolicyForAnnotation,
			mpolicy.Namespace, mpolicy.Name)
		return false
	}
	policyForAnnot = strings.ReplaceAll(policyForAnnot, " ", "")
	policyForNetworks := strings.Split(policyForAnnot, ",")
	for _, networkName := range policyForNetworks {
		networkNamespace := mpolicy.Namespace
		substrings := strings.Split(networkName, "/")
		if len(substrings) > 1 {
			networkName = substrings[1]
			networkNamespace = substrings[0]
		}
		nadKey := util.GetNADName(networkNamespace, networkName)
		if bsnc.networkManager.GetNetworkNameForNADKey(nadKey) == bsnc.GetNetworkName() {
			return true
		}
	}
	return false
}

// parseCIDROrIP parses a CIDR, or converts a bare IP into a single-host CIDR,
// by adding a /32 or /128 mask depending on the IP version.
// MultiNetworkPolicy doesn't have CIDR validation, so a bare IP used to work
// before the validation was added since OVN match operands accept bare IPs.
// IPv4-mapped IPv6 values are rejected, like the API server does for NetworkPolicy.
func parseCIDROrIP(value string) (*net.IPNet, error) {
	ip, ipNet, err := net.ParseCIDR(value)
	if err != nil {
		ip = net.ParseIP(value)
		if ip == nil {
			return nil, fmt.Errorf("%q is neither a CIDR nor an IP address", value)
		}
		bits := 32
		if ip.To4() == nil {
			bits = 128
		}
		ipNet = &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)}
	}
	if ip.To4() != nil && strings.Contains(value, ":") {
		return nil, fmt.Errorf("%q is an IPv4-mapped IPv6 address, which is not supported", value)
	}
	return ipNet, nil
}

// convertMultiNetPolicyIPBlock validates the ipBlock the same way the API server
// validates NetworkPolicy ipBlocks. The MultiNetworkPolicy CRD does not validate
// these fields and they are interpolated verbatim into ACL matches.
func convertMultiNetPolicyIPBlock(ipb *mnpapi.IPBlock) (*knet.IPBlock, error) {
	cidrIPNet, err := parseCIDROrIP(ipb.CIDR)
	if err != nil {
		return nil, fmt.Errorf("invalid ipBlock cidr: %w", err)
	}
	var except []string
	if len(ipb.Except) > 0 {
		except = make([]string, 0, len(ipb.Except))
	}
	for _, exceptCIDRStr := range ipb.Except {
		exceptCIDR, err := parseCIDROrIP(exceptCIDRStr)
		if err != nil {
			return nil, fmt.Errorf("invalid ipBlock except: %w", err)
		}
		cidrMaskLen, _ := cidrIPNet.Mask.Size()
		exceptMaskLen, _ := exceptCIDR.Mask.Size()
		if !cidrIPNet.Contains(exceptCIDR.IP) || cidrMaskLen >= exceptMaskLen {
			return nil, fmt.Errorf("ipBlock except %q must be a strict subset of cidr %q", exceptCIDRStr, ipb.CIDR)
		}
		except = append(except, exceptCIDR.String())
	}
	return &knet.IPBlock{CIDR: cidrIPNet.String(), Except: except}, nil
}

func convertMultiNetPolicyToNetPolicy(mpolicy *mnpapi.MultiNetworkPolicy, allowPeerSelectors bool) (*knet.NetworkPolicy, error) {
	var policy knet.NetworkPolicy
	var ipb *knet.IPBlock
	var err error

	policy.Name = mpolicy.Name
	policy.Namespace = mpolicy.Namespace
	policy.Spec.PodSelector = mpolicy.Spec.PodSelector
	policy.Annotations = mpolicy.Annotations
	policy.Spec.Ingress = make([]knet.NetworkPolicyIngressRule, 0, len(mpolicy.Spec.Ingress))
	for i, mingress := range mpolicy.Spec.Ingress {
		var ingress knet.NetworkPolicyIngressRule
		ingress.Ports = make([]knet.NetworkPolicyPort, len(mingress.Ports))
		for j, mport := range mingress.Ports {
			ingress.Ports[j] = knet.NetworkPolicyPort{
				Protocol: mport.Protocol,
				Port:     mport.Port,
				EndPort:  mport.EndPort,
			}
		}
		ingress.From = make([]knet.NetworkPolicyPeer, 0, len(mingress.From))
		for _, mfrom := range mingress.From {
			if !allowPeerSelectors && isPeerSelector(mfrom) {
				return nil, fmt.Errorf("invalid ingress peer %v in multi-network policy %s; IPAM-less networks can only have `ipBlock` peers", mfrom, mpolicy.Name)
			}
			ipb = nil
			if mfrom.IPBlock != nil {
				ipb, err = convertMultiNetPolicyIPBlock(mfrom.IPBlock)
				if err != nil {
					klog.Warningf("Ignoring ingress peer in multi-network policy %s/%s: %v", mpolicy.Namespace, mpolicy.Name, err)
					continue
				}
			}
			ingress.From = append(ingress.From, knet.NetworkPolicyPeer{
				PodSelector:       mfrom.PodSelector,
				NamespaceSelector: mfrom.NamespaceSelector,
				IPBlock:           ipb,
			})
		}
		// an empty peer list allows all sources, so a rule whose peers were all ignored must be dropped
		if len(mingress.From) > 0 && len(ingress.From) == 0 {
			klog.Warningf("Ignoring ingress rule %d in multi-network policy %s/%s: all peers are invalid", i, mpolicy.Namespace, mpolicy.Name)
			continue
		}
		policy.Spec.Ingress = append(policy.Spec.Ingress, ingress)
	}
	policy.Spec.Egress = make([]knet.NetworkPolicyEgressRule, 0, len(mpolicy.Spec.Egress))
	for i, megress := range mpolicy.Spec.Egress {
		var egress knet.NetworkPolicyEgressRule
		egress.Ports = make([]knet.NetworkPolicyPort, len(megress.Ports))
		for j, mport := range megress.Ports {
			egress.Ports[j] = knet.NetworkPolicyPort{
				Protocol: mport.Protocol,
				Port:     mport.Port,
				EndPort:  mport.EndPort,
			}
		}
		egress.To = make([]knet.NetworkPolicyPeer, 0, len(megress.To))
		for _, mto := range megress.To {
			if !allowPeerSelectors && isPeerSelector(mto) {
				return nil, fmt.Errorf("invalid egress peer %v in multi-network policy %s; IPAM-less networks can only have `ipBlock` peers", mto, mpolicy.Name)
			}
			ipb = nil
			if mto.IPBlock != nil {
				ipb, err = convertMultiNetPolicyIPBlock(mto.IPBlock)
				if err != nil {
					klog.Warningf("Ignoring egress peer in multi-network policy %s/%s: %v", mpolicy.Namespace, mpolicy.Name, err)
					continue
				}
			}
			egress.To = append(egress.To, knet.NetworkPolicyPeer{
				PodSelector:       mto.PodSelector,
				NamespaceSelector: mto.NamespaceSelector,
				IPBlock:           ipb,
			})
		}
		if len(megress.To) > 0 && len(egress.To) == 0 {
			klog.Warningf("Ignoring egress rule %d in multi-network policy %s/%s: all peers are invalid", i, mpolicy.Namespace, mpolicy.Name)
			continue
		}
		policy.Spec.Egress = append(policy.Spec.Egress, egress)
	}
	policy.Spec.PolicyTypes = make([]knet.PolicyType, len(mpolicy.Spec.PolicyTypes))
	for i, mpolicytype := range mpolicy.Spec.PolicyTypes {
		policy.Spec.PolicyTypes[i] = knet.PolicyType(mpolicytype)
	}
	return &policy, nil
}

func (bnc *BaseNetworkController) convertMultiNetPolicyToNetPolicy(mpolicy *mnpapi.MultiNetworkPolicy) (*knet.NetworkPolicy, error) {
	// selector peers only need discoverable pod IPs (own IPAM or DHCP-learned)
	allowPeerSelectors := bnc.doesNetworkHaveDiscoverablePodIPs()
	return convertMultiNetPolicyToNetPolicy(mpolicy, allowPeerSelectors)
}

func isPeerSelector(peer mnpapi.MultiNetworkPolicyPeer) bool {
	return peer.PodSelector != nil || peer.NamespaceSelector != nil
}
