// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"slices"
	"strings"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util/egressip"
)

const egressIPDestinationNetworksPrefix = "egressip-dest-nets-"

// egressTrafficMatches is a resolved owner configuration. Its zero value is catch-all.
// Selective owners have nonempty expressions, including false matches for empty selections.
type egressTrafficMatches struct {
	selector       *metav1.LabelSelector
	addressSetName string
	destinations   []egressip.Destination
	v4             string
	v6             string
}

func (m egressTrafficMatches) sameMatch(other egressTrafficMatches) bool {
	return m.v4 == other.v4 && m.v6 == other.v6 && apiequality.Semantic.DeepEqual(m.selector, other.selector)
}

func (m egressTrafficMatches) selective() bool { return m.v4 != "" || m.v6 != "" }

func (m egressTrafficMatches) hasDestinations(ipv6 bool) bool {
	return slices.ContainsFunc(m.destinations, func(destination egressip.Destination) bool {
		return destination.CIDR.Addr().Is6() == ipv6
	})
}

func (m egressTrafficMatches) match(ipv6 bool) string {
	if ipv6 {
		return m.v6
	}
	return m.v4
}

func getEgressIPDestNetworksAddrSetDbIDs(name, controller string) *libovsdbops.DbObjectIDs {
	return libovsdbops.NewDbObjectIDs(libovsdbops.AddressSetEgressIP, controller, map[libovsdbops.ExternalIDKey]string{
		libovsdbops.ObjectNameKey: egressIPDestinationNetworksPrefix + name,
		libovsdbops.NetworkKey:    "",
	})
}

func buildEgressTrafficMatch(addressSet string, l4 []egressip.Destination, ipv6 bool) string {
	clauses := []string{}
	family := ipFamilyName(ipv6)
	if addressSet != "" {
		clauses = append(clauses, fmt.Sprintf("%s.dst == $%s", family, addressSet))
	}
	for _, d := range l4 {
		if d.CIDR.Addr().Is6() != ipv6 {
			continue
		}
		protocol := d.ProtocolName()
		clause := fmt.Sprintf("%s.dst == %s && %s", family, d.CIDR, protocol)
		if d.DestinationPort != (egressip.PortRange{}) {
			clause += " && " + buildPortMatch(protocol+".dst", d.DestinationPort)
		}
		if d.SourcePort != (egressip.PortRange{}) {
			clause += " && " + buildPortMatch(protocol+".src", d.SourcePort)
		}
		clauses = append(clauses, "("+clause+")")
	}
	if len(clauses) == 0 {
		return "0 == 1"
	}
	return "(" + strings.Join(clauses, " || ") + ")"
}

func buildPortMatch(field string, ports egressip.PortRange) string {
	if ports.Start == ports.End {
		return fmt.Sprintf("%s == %d", field, ports.Start)
	}
	return fmt.Sprintf("(%s >= %d && %s <= %d)", field, ports.Start, field, ports.End)
}
