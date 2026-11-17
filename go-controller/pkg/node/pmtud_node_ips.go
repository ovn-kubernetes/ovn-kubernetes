// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package node

import (
	"context"
	"fmt"
	"net"
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/knftables"

	nodenft "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/nftables"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
)

var nodeIPSets = []knftables.Object{
	&knftables.Set{Name: types.NFTRemoteNodeIPsv4},
	&knftables.Set{Name: types.NFTRemoteNodeIPsv6},
}

// pmtudNodeIPStartup skips writes already completed by startup sync. The watch
// factory replays the same snapshot before delivering live events. Its initial
// callbacks run concurrently, so consuming the snapshot needs a mutex.
type pmtudNodeIPStartup struct {
	sync.Mutex
	initialIPs sets.Set[string]
}

func pmtudNodeIPElement(ip net.IP) knftables.Object {
	set := types.NFTRemoteNodeIPsv6
	if ip.To4() != nil {
		set = types.NFTRemoteNodeIPsv4
	}
	return &knftables.Element{Set: set, Key: []string{ip.String()}}
}

func (s *pmtudNodeIPStartup) add(ctx context.Context, ips []net.IP) error {
	s.Lock()

	var objects []knftables.Object
	for _, ip := range ips {
		if s.initialIPs.Has(ip.String()) {
			// Consume even if writing the remaining addresses fails: a retry
			// must use the normal write path, not retain startup skip state.
			s.initialIPs.Delete(ip.String())
		} else {
			objects = append(objects, pmtudNodeIPElement(ip))
		}
	}
	if len(s.initialIPs) == 0 {
		s.initialIPs = nil
	}
	s.Unlock()

	if len(objects) == 0 {
		return nil
	}
	return nodenft.AddObjects(ctx, objects)
}

func removePMTUDNodeNFTRules(ctx context.Context, ips []net.IP) error {
	var objects []knftables.Object
	for _, ip := range ips {
		objects = append(objects, pmtudNodeIPElement(ip))
	}
	if len(objects) > 0 {
		if err := nodenft.DeleteObjects(ctx, objects); err != nil {
			return fmt.Errorf("unable to remove PMTUD rules for nodes: %w", err)
		}
	}
	return nil
}

func (s *pmtudNodeIPStartup) sync(ctx context.Context, ips []net.IP) error {
	objects := make([]knftables.Object, 0, len(ips))
	for _, ip := range ips {
		objects = append(objects, pmtudNodeIPElement(ip))
	}
	if err := nodenft.SyncObjects(ctx, nodeIPSets, objects); err != nil {
		return err
	}
	s.Lock()
	defer s.Unlock()
	s.initialIPs = sets.New[string]()
	for _, ip := range ips {
		s.initialIPs.Insert(ip.String())
	}
	return nil
}
