// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package allocators

import (
	"context"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
)

const parallelUDNKey = "primary-udn"

// Addresses the network-segmentation specs used to share. Primary UDNs on one
// cluster cannot use the same CIDR, so each spec maps these onto its own block.
var (
	sharedL2V4         = mustParseCIDR("172.16.0.0/16")
	sharedL2V6         = mustParseCIDR("2014:100:200::0/60")
	sharedAnnotationV4 = mustParseCIDR("103.0.0.0/16")
	sharedUDN4         = mustParseCIDR("10.0.0.0/10")
	sharedUDN6         = mustParseCIDR("fd10::/42")
	poolUDN4           = mustParseCIDR("10.64.0.0/10")
	poolUDN6           = mustParseCIDR("fd20::/42")
)

// UDNSubnets is one IPv4 /16 and one IPv6 /52 reserved for a single spec.
type UDNSubnets struct {
	IPv4 string
	IPv6 string
}

var (
	parallelOnce           sync.Once
	parallelReady          atomic.Bool
	parallelV4, parallelV6 subnetSpec

	templateOnce sync.Once
	templateV4   [2]*net.IPNet
	templateV6   [2]*net.IPNet
)

// ReserveUDNSubnets allocates a primary-UDN block and returns a function that
// releases it. The index comes from AllocateInt, so specs running in different
// processes do not receive the same block.
func ReserveUDNSubnets(ctx context.Context, cs kubernetes.Interface) (UDNSubnets, func(context.Context) error, error) {
	ensureParallelPools()
	maxUsable := min(parallelV4.usable(), parallelV6.usable())
	n, err := allocateInt(ctx, &framework.Framework{ClientSet: cs}, parallelUDNKey, maxUsable)
	if err != nil {
		return UDNSubnets{}, nil, err
	}
	subnets := UDNSubnets{
		IPv4: parallelV4.cidr(parallelV4.nthFree(n)),
		IPv6: parallelV6.cidr(parallelV6.nthFree(n)),
	}
	framework.Logf("ReserveUDNSubnets: %s %s (index %d)", subnets.IPv4, subnets.IPv6, n)
	release := func(ctx context.Context) error {
		return deallocateInt(ctx, &framework.Framework{ClientSet: cs}, parallelUDNKey, n)
	}
	return subnets, release, nil
}

// SharedUDNCandidate reports whether addresses contains a shared primary-UDN
// CIDR or an address already taken from the parallel pool.
func SharedUDNCandidate(addresses string) bool {
	if !containsCandidateIP(addresses) {
		return false
	}
	for _, token := range splitAddressList(addresses) {
		ip, prefixes := parseAddressToken(token)
		if ip == nil {
			continue
		}
		if networkFitsTemplate(ip, prefixes, sharedL2V4) ||
			networkFitsTemplate(ip, prefixes, sharedL2V6) ||
			networkFitsTemplate(ip, prefixes, sharedAnnotationV4) {
			return true
		}
		if poolUDN4.Contains(ip) || poolUDN6.Contains(ip) {
			ensureParallelPools()
			if _, ok := parallelV4.usableBlock(ip); ok {
				return true
			}
			if _, ok := parallelV6.usableBlock(ip); ok {
				return true
			}
		}
		if sharedUDN4.Contains(ip) || sharedUDN6.Contains(ip) {
			loadUDNTemplates()
			if networkFitsTemplate(ip, prefixes, templateV4[0]) || networkFitsTemplate(ip, prefixes, templateV6[0]) {
				return true
			}
		}
	}
	return false
}

// Rewrite maps shared primary-UDN addresses onto this block. An address already
// in u is unchanged. The failed attempt released its block and left that
// block's CIDR in the spec. The retry reserves again, so that CIDR is shifted
// onto the block reserved for this attempt.
func (u UDNSubnets) Rewrite(addresses string) string {
	if addresses == "" {
		return ""
	}
	v4, v6 := mustParseCIDR(u.IPv4), mustParseCIDR(u.IPv6)
	mappings := []addressMapping{
		{src: sharedL2V4, dst: v4},
		{src: sharedAnnotationV4, dst: v4},
		{src: sharedL2V6, dst: subnetAt(v6, 60, 0)},
	}
	if mentionsSharedUDNRange(addresses) {
		loadUDNTemplates()
		mappings = append(mappings,
			addressMapping{src: templateV4[0], dst: subnetAt(v4, 20, 0)},
			addressMapping{src: templateV6[0], dst: v6},
		)
		// One Layer3 network can list two subnets when the multi-subnet configuration is on.
		// The first subnet was mapped above. This adds the second subnet to the same reserved block.
		if addressListUsesBothTemplates(addresses) {
			mappings = append(mappings,
				addressMapping{src: templateV4[1], dst: subnetAt(v4, 20, 1)},
				addressMapping{src: templateV6[1], dst: subnetAt(v6, 60, 1)},
			)
		}
	}
	parts := splitAddressList(addresses)
	for i, token := range parts {
		parts[i] = rewriteAddressToken(token, v4, v6, mappings)
	}
	return strings.Join(parts, ",")
}

type addressMapping struct {
	src, dst *net.IPNet
}

func rewriteAddressToken(token string, currentV4, currentV6 *net.IPNet, mappings []addressMapping) string {
	ip, prefixes := parseAddressToken(token)
	if ip == nil {
		return token
	}
	if poolUDN4.Contains(ip) || poolUDN6.Contains(ip) {
		ensureParallelPools()
		if block, ok := parallelV4.usableBlock(ip); ok {
			return formatAddress(shiftIP(ip, block, currentV4), prefixes)
		}
		if block, ok := parallelV6.usableBlock(ip); ok {
			return formatAddress(shiftIP(ip, block, currentV6), prefixes)
		}
	}
	for _, mapping := range mappings {
		if mapping.src == nil || mapping.dst == nil || !networkFitsTemplate(ip, prefixes, mapping.src) {
			continue
		}
		out := append([]int(nil), prefixes...)
		dstPrefix := prefixLen(mapping.dst)
		// If the second IPv6 subnet is a /52 block, since it is larger than a /60
		// block, we change the subnet prefix to /60.
		if len(out) > 0 && out[0] < dstPrefix {
			out[0] = dstPrefix
		}
		return formatAddress(shiftIP(ip, mapping.src, mapping.dst), out)
	}
	return token
}

func networkFitsTemplate(ip net.IP, prefixes []int, template *net.IPNet) bool {
	if template == nil || !template.Contains(ip) {
		return false
	}
	if len(prefixes) == 0 {
		return true
	}
	// A prefix shorter than the template describes a larger network than the
	// one the specs share.
	return prefixes[0] >= prefixLen(template)
}

func containsCandidateIP(addresses string) bool {
	for _, token := range splitAddressList(addresses) {
		ip, _ := parseAddressToken(token)
		if ip == nil {
			continue
		}
		if sharedL2V4.Contains(ip) || sharedL2V6.Contains(ip) || sharedAnnotationV4.Contains(ip) ||
			sharedUDN4.Contains(ip) || sharedUDN6.Contains(ip) ||
			poolUDN4.Contains(ip) || poolUDN6.Contains(ip) {
			return true
		}
	}
	return false
}

func addressListUsesBothTemplates(addresses string) bool {
	sawFirst, sawSecond := false, false
	for _, token := range splitAddressList(addresses) {
		ip, prefixes := parseAddressToken(token)
		if ip == nil {
			continue
		}
		if networkFitsTemplate(ip, prefixes, templateV4[0]) || networkFitsTemplate(ip, prefixes, templateV6[0]) {
			sawFirst = true
		}
		if networkFitsTemplate(ip, prefixes, templateV4[1]) || networkFitsTemplate(ip, prefixes, templateV6[1]) {
			sawSecond = true
		}
	}
	return sawFirst && sawSecond
}

func mentionsSharedUDNRange(addresses string) bool {
	for _, token := range splitAddressList(addresses) {
		ip, _ := parseAddressToken(token)
		if ip != nil && (sharedUDN4.Contains(ip) || sharedUDN6.Contains(ip)) {
			return true
		}
	}
	return false
}

func loadUDNTemplates() {
	templateOnce.Do(func() {
		v4, v6 := GetNthFirstUDNSubnets(2)
		templateV4[0], templateV4[1] = mustParseCIDR(v4[0]), mustParseCIDR(v4[1])
		templateV6[0], templateV6[1] = mustParseCIDR(v6[0]), mustParseCIDR(v6[1])
	})
}

func ensureParallelPools() {
	if parallelReady.Load() {
		return
	}
	v4, v6 := infrastructureNetworkExclusions()
	initParallelPools(append(append([]string{}, v4...), "10.88.0.0/16", "10.96.0.0/16"), v6)
}

func initParallelPools(v4Exclusions, v6Exclusions []string) {
	parallelOnce.Do(func() {
		parallelV4 = newSubnetSpec(parallelUDNSubnets, v4Exclusions)
		parallelV6 = newSubnetSpec(parallelUDNSubnets6, v6Exclusions)
		parallelReady.Store(true)
	})
}

func subnetAt(parent *net.IPNet, prefix, index int) *net.IPNet {
	parentPrefix, bits := parent.Mask.Size()
	if prefix < parentPrefix || prefix > bits {
		panic(fmt.Sprintf("subnetAt: /%d is outside /%d of %s", prefix, parentPrefix, parent))
	}
	offset := new(big.Int).Lsh(big.NewInt(int64(index)), uint(bits-prefix))
	base := intToIP(new(big.Int).Add(ipToInt(parent.IP), offset), parent.IP.To4() != nil)
	return &net.IPNet{IP: base, Mask: net.CIDRMask(prefix, bits)}
}

func shiftIP(ip net.IP, src, dst *net.IPNet) net.IP {
	offset := new(big.Int).Sub(ipToInt(ip), ipToInt(src.IP))
	return intToIP(new(big.Int).Add(ipToInt(dst.IP), offset), dst.IP.To4() != nil)
}

func splitAddressList(addresses string) []string {
	if addresses == "" {
		return nil
	}
	parts := strings.Split(addresses, ",")
	for i, part := range parts {
		parts[i] = strings.TrimSpace(part)
	}
	return parts
}

func parseAddressToken(token string) (net.IP, []int) {
	if token == "" {
		return nil, nil
	}
	slash := strings.Index(token, "/")
	ipText := token
	var prefixText []string
	if slash >= 0 {
		ipText = token[:slash]
		prefixText = strings.Split(token[slash+1:], "/")
	}
	ip := net.ParseIP(ipText)
	if ip == nil {
		return nil, nil
	}
	prefixes := make([]int, 0, len(prefixText))
	for _, text := range prefixText {
		prefix, err := strconv.Atoi(text)
		if err != nil {
			return nil, nil
		}
		prefixes = append(prefixes, prefix)
	}
	return ip, prefixes
}

func formatAddress(ip net.IP, prefixes []int) string {
	var b strings.Builder
	b.WriteString(ip.String())
	for _, prefix := range prefixes {
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(prefix))
	}
	return b.String()
}

func prefixLen(n *net.IPNet) int {
	ones, _ := n.Mask.Size()
	return ones
}

func mustParseCIDR(cidr string) *net.IPNet {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(fmt.Sprintf("invalid CIDR %q: %v", cidr, err))
	}
	return network
}
