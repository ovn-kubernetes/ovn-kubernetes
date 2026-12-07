// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
)

func GetPortGroupName(dbIDs *ops.DbObjectIDs) string {
	return util.HashForOVN(dbIDs.GetExternalIDs()[ops.PrimaryIDKey.String()])
}

// GetPortGroupAddressSetNames returns the names of the IPv4 and IPv6 address
// sets that ovn-northd creates for every port group, and keeps in sync with
// the addresses of the logical switch ports in the group.
func GetPortGroupAddressSetNames(portGroupName string) (string, string) {
	return portGroupName + "_ip4", portGroupName + "_ip6"
}

func BuildPortGroup(pgIDs *ops.DbObjectIDs, ports []*nbdb.LogicalSwitchPort, acls []*nbdb.ACL) *nbdb.PortGroup {
	externalIDs := pgIDs.GetExternalIDs()
	pg := nbdb.PortGroup{
		Name:        util.HashForOVN(externalIDs[ops.PrimaryIDKey.String()]),
		ExternalIDs: externalIDs,
	}

	if len(acls) > 0 {
		pg.ACLs = make([]string, 0, len(acls))
		for _, acl := range acls {
			pg.ACLs = append(pg.ACLs, acl.UUID)
		}
	}

	if len(ports) > 0 {
		pg.Ports = make([]string, 0, len(ports))
		for _, port := range ports {
			pg.Ports = append(pg.Ports, port.UUID)
		}
	}

	return &pg
}
