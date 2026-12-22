// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build linux
// +build linux

package managementport

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"strings"
	"time"

	"github.com/vishvananda/netlink"

	"k8s.io/klog/v2"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

func bringupManagementPortLink(netName string, link netlink.Link, macAddr *net.HardwareAddr, ifName string, mtu int) error {
	if err := prepareManagementPortLink(netName, link, macAddr, ifName, mtu); err != nil {
		return err
	}
	if err := util.GetNetLinkOps().LinkSetUp(link); err != nil {
		return fmt.Errorf("failed to set link up for management port %s for network %s: %v", ifName, netName, err)
	}
	return nil
}

// prepareManagementPortLink leaves link-up to the caller so it can apply
// interface sysctls under the final name before IPv6 creates a link-local address.
func prepareManagementPortLink(netName string, link netlink.Link, macAddr *net.HardwareAddr, ifName string, mtu int) error {
	var err error

	klog.V(5).Infof("Create management port link %s mac %+v current name %s mtu %v for network %s",
		ifName, macAddr, link.Attrs().Name, mtu, netName)

	setMac := false
	setMTU := false
	oldIfName := link.Attrs().Name
	setName := oldIfName != ifName
	if macAddr != nil {
		setMac = link.Attrs().HardwareAddr.String() != macAddr.String()
	}
	if mtu != 0 {
		setMTU = link.Attrs().MTU != mtu
	}
	if setMac || setName || setMTU {
		err = util.GetNetLinkOps().LinkSetDown(link)
		if err != nil {
			return fmt.Errorf("failed to set link down for management port %s for network %s: %v", oldIfName, netName, err)
		}

		if setMac {
			err = util.GetNetLinkOps().LinkSetHardwareAddr(link, *macAddr)
			if err != nil {
				return fmt.Errorf("failed to set MAC address %s for management port %s for network %s: %v", macAddr.String(), ifName, netName, err)
			}
		}

		if setName {
			err = util.GetNetLinkOps().LinkSetName(link, ifName)
			if err != nil {
				return fmt.Errorf("failed to rename management port name from %s to %s for network %s: %v", oldIfName, ifName, netName, err)
			}
			// when creating the management port, set the old link name as alias, it can then be used to rename the link back.
			err = util.GetNetLinkOps().LinkSetAlias(link, oldIfName)
			if err != nil {
				return fmt.Errorf("failed to set alias %s on the renamed link %s for network %s: %v", oldIfName, ifName, netName, err)
			}
		}

		if setMTU {
			err = util.GetNetLinkOps().LinkSetMTU(link, mtu)
			if err != nil {
				return fmt.Errorf("failed to set MTU %d for management port %s for network %s: %v", mtu, ifName, netName, err)
			}
		}
	}
	return nil
}

// ErrRestoreDAD means the VF must stay reserved until its DAD policy is restored.
var ErrRestoreDAD = errors.New("failed to restore DAD")

// At startup the original network may be gone, so leave enabled policies and
// devices without IPv6 support alone.
func restoreManagementPortDAD(ifName string) error {
	path := "ipv6/conf/" + ifName + "/accept_dad"
	current, err := os.ReadFile(util.SysctlNetPath(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(current)) != "0" {
		return nil
	}
	defaultDAD, err := os.ReadFile(util.SysctlNetPath("ipv6/conf/default/accept_dad"))
	if err != nil {
		return err
	}
	return util.SetSysctlNet(path, string(defaultDAD))
}

// TearDownManagementPortLink brings down the link and restores its original name.
// Restore DAD first so a failed attempt leaves the VF under its management port
// name where cleanup can find it again.
func TearDownManagementPortLink(netName string, link netlink.Link, originalIfName string, restoreDAD bool) error {
	attrs := link.Attrs()
	if restoreDAD {
		if err := restoreManagementPortDAD(attrs.Name); err != nil {
			return fmt.Errorf("%w on management port %s for network %s: %w", ErrRestoreDAD, attrs.Name, netName, err)
		}
	}
	// check if the interface's original interface name is saved in the alias,
	// it overrides the save name in open-vswitch external-id
	savedName := attrs.Alias
	if savedName == "" {
		if originalIfName != "" {
			savedName = originalIfName
		}
	}
	ifName := attrs.Name
	if savedName != "" && savedName != ifName {
		if _, err := util.GetNetLinkOps().LinkByName(savedName); err == nil {
			// saved name already be taken by other link
			klog.Warningf("Saved management port link name for %s is %s, but is already taken by another link",
				ifName, savedName)
			savedName = ""
		}
	}

	if savedName == "" {
		// rename to "net" + "ddmmyyHHMMSS"
		savedName = time.Now().Format("net010206150405")
		klog.Warningf("No saved management port name for %s, renaming to %s", ifName, savedName)
	}

	klog.V(5).Infof("Tear down management port link %s for network %s", ifName, netName)

	err := util.LinkAddrFlush(link)
	if err != nil {
		klog.Warningf("Failed to flush IP addresses on management port %s for network %s: %v", ifName, netName, err)
	}

	err = util.GetNetLinkOps().LinkSetDown(link)
	if err != nil {
		return fmt.Errorf("failed to set link down for management port %s for network %s: %v", ifName, netName, err)
	}

	if savedName != "" && ifName != savedName {
		klog.V(5).Infof("Restore the original management port name from %s to %s for network %s", ifName, savedName, netName)
		err = util.GetNetLinkOps().LinkSetName(link, savedName)
		if err != nil {
			return fmt.Errorf("failed to rename management port name from %s to %s for network %s: %v", ifName, savedName, netName, err)
		}
	}
	return nil
}

func createManagementPortOVSRepresentor(ovsClient libovsdbclient.Client, netName, ifname, ifaceid string, mtu int, externalIDs map[string]string) error {
	if ovsClient == nil {
		return fmt.Errorf("OVS client is required to create management port representor %s for network %s", ifname, netName)
	}

	bridge, err := ops.GetBridge(ovsClient, "br-int")
	if err != nil {
		return fmt.Errorf("failed to get datapath type for bridge br-int: %w", err)
	}
	ifaceExternalIDs := map[string]string{"iface-id": ifaceid}
	maps.Copy(ifaceExternalIDs, externalIDs)
	iface := &vswitchd.Interface{ExternalIDs: ifaceExternalIDs}
	if bridge.DatapathType == types.DatapathUserspace {
		iface.Type = "dpdk"
		iface.MTURequest = &mtu
	} else {
		// Kernel representor MTU is managed through netlink. Preserve any
		// existing OVS request, as ovs-vsctl add-port did in this path.
		existing, err := ops.GetOVSInterface(ovsClient, ifname)
		if err != nil && !errors.Is(err, libovsdbclient.ErrNotFound) {
			return fmt.Errorf("failed to get representor %s: %w", ifname, err)
		}
		if err == nil {
			iface.MTURequest = existing.MTURequest
		}
	}

	klog.V(5).Infof("Add OVS representor OVS interface %s to bridge br-int for network %s: ifaceID %s mtu %v externalIDs %v",
		ifname, netName, ifaceid, mtu, externalIDs)
	ovsdbOps, err := ops.CreateOrUpdateOVSPortOps(ovsClient, nil, "br-int", ifname, &vswitchd.Port{}, iface)
	if err != nil {
		return fmt.Errorf("failed to build operations for representor %q: %w", ifname, err)
	}
	if err := ops.TransactAndCheckAndWaitForVSwitchd(context.Background(), ovsClient, ovsdbOps); err != nil {
		return fmt.Errorf("failed to add port %q to br-int: %w", ifname, err)
	}
	return nil
}

// deleteManagementPortOVSInterface delete the management port OVS interface from the br-int bridge:
func deleteManagementPortOVSInterface(ovsClient libovsdbclient.Client, network, ovsIfName string) error {
	if ovsClient == nil {
		return fmt.Errorf("OVS client is required to delete port %s from br-int for network %s", ovsIfName, network)
	}
	if err := ops.DeletePortWithInterfacesAndWaitForVSwitchd(context.Background(), ovsClient, "br-int", ovsIfName); err != nil {
		return fmt.Errorf("failed to delete port %s from br-int for network %s: %w", ovsIfName, network, err)
	}
	return nil
}

// DeleteManagementPortInternalOVSInterface delete the management port OVS internal interface:
func DeleteManagementPortInternalOVSInterface(ovsClient libovsdbclient.Client, network, ovsIfName string) error {
	klog.V(5).Infof("Removed OVS management port internal OVS interface %s for network %s", ovsIfName, network)

	err := deleteManagementPortOVSInterface(ovsClient, network, ovsIfName)
	if err != nil {
		return err
	}

	// verify linux device removal - insurance in case something happens with OVS/OVSDB and interface is not removed
	if link, err := netlink.LinkByName(ovsIfName); err == nil {
		klog.Warningf("Management port interface %s still exists after OVS del-port, deleting manually", ovsIfName)
		err = netlink.LinkDel(link)
		if err != nil {
			return fmt.Errorf("failed force remove management port %q, error: %w", ovsIfName, err)
		}
	}
	return nil
}

func DeleteManagementPortRepInterface(ovsClient libovsdbclient.Client, network, repDevice, savedName string) error {
	klog.V(5).Infof("Removed OVS management port Representor OVS interface %s for network %s", repDevice, network)

	err := deleteManagementPortOVSInterface(ovsClient, network, repDevice)
	if err != nil {
		return err
	}

	link, err := util.GetNetLinkOps().LinkByName(repDevice)
	if err != nil {
		if !util.GetNetLinkOps().IsLinkNotFoundError(err) {
			return fmt.Errorf("failed to lookup management port representor interface %s for network %s: %v", repDevice, network, err)
		}

		klog.V(5).Infof("Management port representor interface %s is already removed for network %s", repDevice, network)

		return nil
	}

	err = TearDownManagementPortLink(network, link, savedName, false)
	if err != nil {
		return fmt.Errorf("cleanup management port %s for network %s failed: %v", repDevice, network, err)
	}
	return nil
}
