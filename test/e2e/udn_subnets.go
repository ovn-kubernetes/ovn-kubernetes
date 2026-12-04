// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/allocators"
)

// One reservation per spec attempt. BeforeEach and the spec body share it, and
// a flake retry allocates a new block after the previous attempt releases its.
var (
	specSubnetMu            sync.Mutex
	specSubnetKey           string
	specSubnet              allocators.UDNSubnets
	specSubnetSet           bool
	specSubnetBeforeRelease func(context.Context)
)

// rewriteSharedUDNSubnets maps the primary UDN CIDRs shared by the
// network-segmentation specs onto this spec's block. Gateway, reserved, and
// infrastructure addresses passed in the same attempt stay inside that block.
// Unrelated addresses are returned unchanged.
func rewriteSharedUDNSubnets(cs kubernetes.Interface, addresses string) string {
	if addresses == "" || !allocators.SharedUDNCandidate(addresses) {
		return addresses
	}
	return reserveSpecUDNSubnets(cs).Rewrite(addresses)
}

func rewriteCIDRStrings(cs kubernetes.Interface, cidrs []string) []string {
	if len(cidrs) == 0 {
		return cidrs
	}
	rewritten := rewriteSharedUDNSubnets(cs, strings.Join(cidrs, ","))
	if rewritten == "" {
		return nil
	}
	return strings.Split(rewritten, ",")
}

func reserveSpecUDNSubnets(cs kubernetes.Interface) allocators.UDNSubnets {
	report := ginkgo.CurrentSpecReport()
	key := fmt.Sprintf("%s:%d:%d", report.LeafNodeLocation.FileName, report.LeafNodeLocation.LineNumber, report.NumAttempts)

	specSubnetMu.Lock()
	defer specSubnetMu.Unlock()
	if specSubnetSet && specSubnetKey == key {
		return specSubnet
	}

	// A new attempt must not run the previous attempt's pre-release work.
	specSubnetBeforeRelease = nil

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	subnets, release, err := allocators.ReserveUDNSubnets(ctx, cs)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "failed to reserve primary UDN subnets")
	specSubnet = subnets
	specSubnetKey = key
	specSubnetSet = true
	// The block cannot be reused while a primary UDN still has it. Cleanup
	// registered after this one runs first. A UDN removed only by the
	// framework's namespace teardown was registered earlier, so that teardown
	// runs after the release. runBeforeSpecSubnetRelease records that UDN so
	// this cleanup deletes it before returning the block.
	ginkgo.DeferCleanup(func() {
		specSubnetMu.Lock()
		beforeRelease := specSubnetBeforeRelease
		specSubnetMu.Unlock()
		if beforeRelease != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			beforeRelease(ctx)
		}

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		gomega.Expect(release(ctx)).To(gomega.Succeed(), "failed to release primary UDN subnet reservation")
		specSubnetMu.Lock()
		defer specSubnetMu.Unlock()
		if specSubnetKey == key {
			specSubnetSet = false
			specSubnetKey = ""
			specSubnetBeforeRelease = nil
		}
	})
	return subnets
}

// runBeforeSpecSubnetRelease records work that must finish before this spec's
// reserved block is returned. The egress-firewall primary UDN is deleted with
// its namespace, and that namespace cleanup was registered before the
// reservation. Without this, the block is released while the UDN still holds
// the subnet.
func runBeforeSpecSubnetRelease(fn func(context.Context)) {
	specSubnetMu.Lock()
	defer specSubnetMu.Unlock()
	specSubnetBeforeRelease = fn
}
