// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package allocators

import (
	"testing"
)

func TestRewriteSharedPrimaryUDNSubnets(t *testing.T) {
	v4 := newSubnetSpec(udnSubnets, nil)
	v6 := newSubnetSpec(udnSubnets6, nil)
	templateOnce.Do(func() {
		templateV4[0], templateV4[1] = mustParseCIDR(v4.cidr(0)), mustParseCIDR(v4.cidr(1))
		templateV6[0], templateV6[1] = mustParseCIDR(v6.cidr(0)), mustParseCIDR(v6.cidr(1))
	})
	initParallelPools([]string{"10.88.0.0/16", "10.96.0.0/16"}, nil)

	first := UDNSubnets{IPv4: parallelV4.cidr(0), IPv6: parallelV6.cidr(0)}
	second := UDNSubnets{IPv4: parallelV4.cidr(1), IPv6: parallelV6.cidr(1)}

	l2 := "172.16.0.0/16,2014:100:200::0/60"
	l2Gateway := "172.16.0.3,2014:100:200::3"
	l2Reserved := "172.16.1.0/24,2014:100:200::100/120"
	l2Infra := "172.16.0.0/30,2014:100:200::/122"
	l2Unmasked := "172.16.0.10/30"
	annotation := "103.0.0.0/16,103.0.0.3/16,2014:100:200::3/60"

	got := first.Rewrite(l2)
	if got != "10.64.0.0/16,fd20::/60" {
		t.Fatalf("L2 network = %s", got)
	}
	if got := first.Rewrite(l2Gateway); got != "10.64.0.3,fd20::3" {
		t.Fatalf("L2 gateway = %s", got)
	}
	if got := first.Rewrite(l2Reserved); got != "10.64.1.0/24,fd20::100/120" {
		t.Fatalf("L2 reserved = %s", got)
	}
	if got := first.Rewrite(l2Infra); got != "10.64.0.0/30,fd20::/122" {
		t.Fatalf("L2 infrastructure = %s", got)
	}
	if got := first.Rewrite(l2Unmasked); got != "10.64.0.10/30" {
		t.Fatalf("unmasked reserved = %s", got)
	}
	if got := first.Rewrite(annotation); got != "10.64.0.0/16,10.64.0.3/16,fd20::3/60" {
		t.Fatalf("annotation network = %s", got)
	}
	if got := first.Rewrite(got); got != "10.64.0.0/16,fd20::/60" {
		t.Fatalf("rewriting the reserved block again = %s", got)
	}

	// Two L3 CIDRs per family: the first is only big enough for two nodes and
	// the second takes the rest. Both have to come out of the one reserved block.
	firstV6 := templateV6[0].IP.String() + "/63/64"
	secondV6 := templateV6[1].IP.String() + "/52/64"
	l3 := "10.0.0.0/23/24,10.0.16.0/20/24," + firstV6 + "," + secondV6
	got = first.Rewrite(l3)
	want := "10.64.0.0/23/24,10.64.16.0/20/24,fd20::/63/64,fd20:0:0:10::/60/64"
	if got != want {
		t.Fatalf("L3 multi = %s, want %s", got, want)
	}
	single := "10.0.0.0/20/24," + templateV6[0].IP.String() + "/52/64"
	if got := first.Rewrite(single); got != "10.64.0.0/20/24,fd20::/52/64" {
		t.Fatalf("L3 single = %s", got)
	}

	moved := second.Rewrite(first.Rewrite(l2))
	if moved != "10.65.0.0/16,fd20:0:0:1000::/60" {
		t.Fatalf("remapped L2 network = %s", moved)
	}
	if got := first.Rewrite("10.96.0.0/16,0.0.0.0/0"); got != "10.96.0.0/16,0.0.0.0/0" {
		t.Fatalf("excluded and unrelated CIDRs changed: %s", got)
	}
	// A later GetNth block used as its own network stays unchanged.
	lone := "10.0.16.0/20," + templateV6[1].IP.String() + "/52"
	if got := first.Rewrite(lone); got != lone {
		t.Fatalf("second block alone = %s", got)
	}
	if SharedUDNCandidate(lone) {
		t.Fatalf("second block alone should not reserve a subnet")
	}
	if !SharedUDNCandidate(l2) || !SharedUDNCandidate(l3) || !SharedUDNCandidate("103.0.0.3/16") {
		t.Fatalf("shared L2, L3, and annotation lists should reserve a subnet")
	}
}
