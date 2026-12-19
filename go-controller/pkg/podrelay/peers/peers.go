// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

// Package peers discovers and ranks direct Pod relays.
package peers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/netip"
	"slices"

	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	typed "k8s.io/client-go/kubernetes/typed/discovery/v1"
)

const Port = "10443"

// Discover reads the headless Service's endpoints before cluster DNS is
// available. The regular OVN EndpointSlice informer excludes headless Services.
func Discover(ctx context.Context, client typed.EndpointSliceInterface) ([]string, error) {
	list, err := client.List(ctx, metav1.ListOptions{LabelSelector: discovery.LabelServiceName + "=ovn-pod-relay"})
	if err != nil {
		return nil, err
	}
	var addresses []string
	for _, slice := range list.Items {
		for _, ep := range slice.Endpoints {
			if ep.Conditions.Ready != nil && !*ep.Conditions.Ready ||
				ep.Conditions.Terminating != nil && *ep.Conditions.Terminating {
				continue
			}
			for _, ip := range ep.Addresses {
				if addr, err := netip.ParseAddr(ip); err == nil && addr.IsGlobalUnicast() {
					addresses = append(addresses, net.JoinHostPort(addr.String(), Port))
				}
			}
		}
	}
	if len(addresses) == 0 {
		return nil, errors.New("no ready Pod relay endpoints")
	}
	slices.Sort(addresses)
	return slices.Compact(addresses), nil
}

// Ranked uses rendezvous hashing so removing a relay only redistributes
// workers that were connected to it, regardless of EndpointSlice order.
func Ranked(nodeName string, addresses []string) []string {
	ranked := slices.Clone(addresses)
	slices.SortFunc(ranked, func(a, b string) int {
		left := sha256.Sum256([]byte(nodeName + "\x00" + a))
		right := sha256.Sum256([]byte(nodeName + "\x00" + b))
		return bytes.Compare(right[:], left[:])
	})
	return ranked
}
