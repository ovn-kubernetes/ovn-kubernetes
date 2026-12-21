// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build linux
// +build linux

package cni

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ip"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/safchain/ethtool"
	"github.com/vishvananda/netlink"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kubevirt"
	ovsops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

func addRoute(ipn *net.IPNet, gw net.IP, dev netlink.Link, mtu, table int) error {
	return util.GetNetLinkOps().RouteAdd(&netlink.Route{
		LinkIndex: dev.Attrs().Index,
		Scope:     netlink.SCOPE_UNIVERSE,
		Dst:       ipn,
		Gw:        gw,
		MTU:       mtu,
		Table:     table,
	})
}

func replaceRouteECMP(ipn *net.IPNet, gw net.IP, devs []netlink.Link, mtu int) error {
	ecmpRoute := &netlink.Route{
		Dst: ipn,
		MTU: mtu,
	}
	ecmpRoute.MultiPath = make([]*netlink.NexthopInfo, len(devs))
	for i, dev := range devs {
		ecmpRoute.MultiPath[i] = &netlink.NexthopInfo{
			LinkIndex: dev.Attrs().Index,
			Gw:        gw,
			Hops:      0, // Weight (0 means weight of 1)
		}
	}
	return util.GetNetLinkOps().RouteReplace(ecmpRoute)
}

// This is a good value that allows fast streams of small packets to be aggregated,
// without introducing noticeable latency in slower traffic.
const udpPacketAggregationTimeout = 50 * time.Microsecond

var udpPacketAggregationTimeoutBytes = []byte(fmt.Sprintf("%d\n", udpPacketAggregationTimeout.Nanoseconds()))

// sets up the host side of a veth for UDP packet aggregation
func setupVethUDPAggregationHost(ifname string) error {
	e, err := ethtool.NewEthtool()
	if err != nil {
		return fmt.Errorf("failed to initialize ethtool: %v", err)
	}
	defer e.Close()

	err = e.Change(ifname, map[string]bool{
		"rx-gro":                true,
		"rx-udp-gro-forwarding": true,
	})
	if err != nil {
		return fmt.Errorf("could not enable interface features: %v", err)
	}
	channels, err := e.GetChannels(ifname)
	if err == nil {
		channels.RxCount = uint32(runtime.NumCPU())
		_, err = e.SetChannels(ifname, channels)
	}
	if err != nil {
		return fmt.Errorf("could not update channels: %v", err)
	}

	timeoutFile := fmt.Sprintf("/sys/class/net/%s/gro_flush_timeout", ifname)
	err = os.WriteFile(timeoutFile, udpPacketAggregationTimeoutBytes, 0644)
	if err != nil {
		return fmt.Errorf("could not set flush timeout: %v", err)
	}

	return nil
}

// sets up the container side of a veth for UDP packet aggregation
func setupVethUDPAggregationContainer(ifname string) error {
	e, err := ethtool.NewEthtool()
	if err != nil {
		return fmt.Errorf("failed to initialize ethtool: %v", err)
	}
	defer e.Close()

	channels, err := e.GetChannels(ifname)
	if err == nil {
		channels.TxCount = uint32(runtime.NumCPU())
		_, err = e.SetChannels(ifname, channels)
	}
	if err != nil {
		return fmt.Errorf("could not update channels: %v", err)
	}

	return nil
}

func renameLink(curName, newName string) error {
	link, err := util.GetNetLinkOps().LinkByName(curName)
	if err != nil {
		return err
	}

	if err := util.GetNetLinkOps().LinkSetDown(link); err != nil {
		return err
	}
	if err := util.GetNetLinkOps().LinkSetName(link, newName); err != nil {
		return err
	}
	if err := util.GetNetLinkOps().LinkSetUp(link); err != nil {
		return err
	}

	return nil
}

func setSysctl(sysctl string, newVal int) error {
	return os.WriteFile(sysctl, []byte(strconv.Itoa(newVal)), 0o640)
}

// safely move the netdev to the pod namespace, making sure to avoid name conflicts
func safeMoveIfToNetns(ifname string, netns ns.NetNS, containerID string) (newNetdeviceName string, err error) {
	newNetdeviceName = ifname
	err = moveIfToNetns(ifname, netns)

	if err != nil {
		if strings.Contains(err.Error(), "file exists") {
			// netdev with the same name exists in the pod
			newNetdeviceName = generateIfName(containerID)
			err = renameLink(ifname, newNetdeviceName)
			if err != nil {
				return ifname, err
			}
			err = moveIfToNetns(newNetdeviceName, netns)
			if err != nil {
				return ifname, err
			}
		} else {
			return ifname, err
		}
	}
	return newNetdeviceName, nil
}

func moveIfToNetns(ifname string, netns ns.NetNS) error {
	dev, err := util.GetNetLinkOps().LinkByName(ifname)
	if err != nil {
		return fmt.Errorf("failed to lookup device %v: %q", ifname, err)
	}

	// move netdevice to ns
	if err = util.GetNetLinkOps().LinkSetNsFd(dev, int(netns.Fd())); err != nil {
		return fmt.Errorf("failed to move device %+v to netns: %q", ifname, err)
	}

	return nil
}

func setupNetwork(link netlink.Link, ifInfo *PodInterfaceInfo) error {
	// make sure link is up
	if link.Attrs().Flags&net.FlagUp == 0 {
		if err := util.GetNetLinkOps().LinkSetUp(link); err != nil {
			return fmt.Errorf("failed to set up interface %s: %v", link.Attrs().Name, err)
		}
	}

	if ifInfo.SkipIPConfig {
		klog.Infof("Skipping network configuration for pod: %s", ifInfo.PodUID)
		return nil
	}

	// set the IP address
	for _, ip := range ifInfo.IPs {
		addr := &netlink.Addr{IPNet: ip}
		if err := util.GetNetLinkOps().AddrAdd(link, addr); err != nil {
			return fmt.Errorf("failed to add IP addr %s to %s: %v", ip, link.Attrs().Name, err)
		}
	}
	for _, gw := range ifInfo.Gateways {
		if err := addRoute(nil, gw, link, ifInfo.RoutableMTU, 0); err != nil {
			return fmt.Errorf("failed to add gateway route to link '%s': %v", link.Attrs().Name, err)
		}
	}

	// all pod links of the same secondary UDN up to the current one
	var links []netlink.Link
	var iptableNum int

	if len(ifInfo.PodIfNamesOfSameNAD) != 0 {
		// this is a pod with multiple interfaces of the same non-primary UDN, we need to configure the following sysctl configuration
		// stop ARP flux and stop RP filter drop from happening
		//   sysctl -w net.ipv4.conf.<linkName>.arp_ignore=1 # only reply to ARP requests if its sent to the IP on this interface
		//   sysctl -w net.ipv4.conf.<linkName>.arp_announce=2 # when sending ARP use the IP that belongs to this interface
		//   sysctl -w net.ipv4.conf.<linkName>.rp_filter=2 # allow reverse path filter check to pass if there is any route to the source
		linkName := link.Attrs().Name
		if err := setSysctl(fmt.Sprintf("/proc/sys/net/ipv4/conf/%s/arp_ignore", linkName), 1); err != nil {
			return fmt.Errorf("failed to set arp_ignore for %s: %v", linkName, err)
		}
		if err := setSysctl(fmt.Sprintf("/proc/sys/net/ipv4/conf/%s/arp_announce", linkName), 2); err != nil {
			return fmt.Errorf("failed to set arp_announce for %s: %v", linkName, err)
		}
		if err := setSysctl(fmt.Sprintf("/proc/sys/net/ipv4/conf/%s/rp_filter", linkName), 2); err != nil {
			return fmt.Errorf("failed to set rp_filter for %s: %v", linkName, err)
		}

		if len(ifInfo.Routes) != 0 {
			// needs ip table for each Pod interface of the same secondary UDN, table number start from 100
			iptableNum = 100 + link.Attrs().Index

			// ECMP routes are needed
			// get all the Pod interface names of the same nadName
			// up to the current link name. This is used for configuring ECMP routes via multiple pod interfaces
			links = make([]netlink.Link, 0, len(ifInfo.PodIfNamesOfSameNAD))
			for _, ifName := range ifInfo.PodIfNamesOfSameNAD {
				if ifName == link.Attrs().Name {
					// loop all pod interfaces of the same secondary UDN until the current pod interface
					links = append(links, link)
					break
				}
				ifLink, err := util.GetNetLinkOps().LinkByName(ifName)
				if err != nil {
					return fmt.Errorf("failed to lookup pod interface %s when setup route for link %s: %v", ifName, link.Attrs().Name, err)
				}
				links = append(links, ifLink)
			}

			// ip rules are needed to force traffic from an ip to egress the correct interface via a route table for that interface:
			//   ip rule add from <IP_on_this_interface> table <iptableNum>
			for _, ip := range ifInfo.IPs {
				rule := netlink.NewRule()
				rule.Src = util.GetIPNetFullMaskFromIP(ip.IP)
				rule.Table = iptableNum
				if err := util.GetNetLinkOps().RuleAdd(rule); err != nil {
					return fmt.Errorf("failed to add IP rule for %s to table %d: %v", ip.IP, iptableNum, err)
				}

				// add scope link route to the specific table
				route := &netlink.Route{
					LinkIndex: link.Attrs().Index,
					Scope:     netlink.SCOPE_LINK,
					Dst:       util.IPsToNetworkIPs(ip)[0],
					Table:     iptableNum,
				}
				if err := util.GetNetLinkOps().RouteAdd(route); err != nil {
					return fmt.Errorf("failed to add link scope route to %v via %v to table %v: %v", ip, linkName, iptableNum, err)
				}
			}
		}
	}

	for _, route := range ifInfo.Routes {
		if len(ifInfo.PodIfNamesOfSameNAD) == 0 {
			// if there is no other interface of the same NAD, just add route directly
			if err := addRoute(route.Dest, route.NextHop, link, ifInfo.RoutableMTU, 0); err != nil {
				return fmt.Errorf("failed to add pod route %v via %v: %v", route.Dest, route.NextHop, err)
			}
		} else {
			if len(links) == 1 {
				// if this is the first pod interface of this NAD, just add route directly
				if err := addRoute(route.Dest, route.NextHop, link, ifInfo.RoutableMTU, 0); err != nil {
					return fmt.Errorf("failed to add pod route %v via %v: %v", route.Dest, route.NextHop, err)
				}
			} else {
				// otherwise replace it with ECMP routes
				if err := replaceRouteECMP(route.Dest, route.NextHop, links, ifInfo.RoutableMTU); err != nil {
					return fmt.Errorf("failed to replace pod route %v via %v through links %v: %v", route.Dest, route.NextHop, links, err)
				}
			}

			// add ECMP route to specific IP route table
			if err := addRoute(route.Dest, route.NextHop, link, ifInfo.RoutableMTU, iptableNum); err != nil {
				return fmt.Errorf("failed to add pod route %v nexthop %v via %v table %v: %v", route.Dest, route.NextHop, link.Attrs().Name, iptableNum, err)
			}
		}
	}

	return nil
}

// Secondary veths share the sandbox ID, so reserve space for the container
// interface index. Return an empty name if the sandbox prefix is too short.
func hostVethName(sandboxID string, ifIndex int) string {
	suffix := ""
	if ifIndex != 0 {
		suffix = fmt.Sprintf("_%d", ifIndex)
	}
	prefixLen := types.MaxInterfaceNameLength - len(suffix)
	if len(sandboxID) < prefixLen {
		return ""
	}
	return sandboxID[:prefixLen] + suffix
}

func setupInterface(netns ns.NetNS, containerID, ifName string, ifInfo *PodInterfaceInfo) (*current.Interface, *current.Interface, error) {
	hostIface := &current.Interface{}
	contIface := &current.Interface{}
	if ifInfo.NetName == types.DefaultNetworkName {
		hostIface.Name = hostVethName(containerID, 0)
		if hostIface.Name == "" {
			return nil, nil, errors.New("sandbox ID too short for default host veth name")
		}
	}

	var oldHostVethName string
	err := netns.Do(func(hostNS ns.NetNS) error {
		contIface.Mac = ifInfo.MAC.String()
		hostVeth, containerVeth, err := ip.SetupVethWithName(ifName, hostIface.Name, ifInfo.MTU, contIface.Mac, hostNS)
		if err != nil {
			return err
		}
		hostIface.Mac = hostVeth.HardwareAddr.String()
		contIface.Name = containerVeth.Name

		link, err := util.GetNetLinkOps().LinkByName(contIface.Name)
		if err != nil {
			return fmt.Errorf("failed to lookup %s: %v", contIface.Name, err)
		}
		if ifInfo.NetName != types.DefaultNetworkName {
			// The index is only available after creation. Remove the pair if naming fails.
			hostIface.Name = hostVethName(containerID, containerVeth.Index)
			if hostIface.Name == "" {
				cleanupErr := util.GetNetLinkOps().LinkDelete(link)
				return errors.Join(errors.New("sandbox ID too short for secondary host veth name"), cleanupErr)
			}
		}

		err = setupNetwork(link, ifInfo)
		if err != nil {
			return err
		}
		contIface.Sandbox = netns.Path()

		if ifInfo.EnableUDPAggregation {
			err = setupVethUDPAggregationContainer(contIface.Name)
			if err != nil {
				return fmt.Errorf("could not enable UDP packet aggregation in container: %v", err)
			}
		}

		oldHostVethName = hostVeth.Name
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// rename the host end of veth pair for the secondary network
	if ifInfo.NetName != types.DefaultNetworkName {
		if err := renameLink(oldHostVethName, hostIface.Name); err != nil {
			return nil, nil, fmt.Errorf("failed to rename %s to %s: %v", oldHostVethName, hostIface.Name, err)
		}
	}

	if ifInfo.EnableUDPAggregation {
		err = setupVethUDPAggregationHost(hostIface.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("could not enable UDP packet aggregation on host veth interface %q: %v", hostIface.Name, err)
		}
	}

	return hostIface, contIface, nil
}

// generate a unique interface name for the temporary netdev that will be moved to pod namespace
func generateIfName(containerID string) string {
	randomId := util.GenerateId(5) // random ID with 5 chars
	// ifname max length is 15
	return containerID[:(15-len(randomId))] + randomId
}

// Setup sriov interface in the pod
func setupSriovInterface(netns ns.NetNS, containerID, ifName string, ifInfo *PodInterfaceInfo, deviceID string, isVFIO bool) (*current.Interface, *current.Interface, error) {
	hostIface := &current.Interface{}
	contIface := &current.Interface{}
	netdevice := ifInfo.NetdevName

	// 0. init contIface for VFIO
	if isVFIO {
		if util.IsAuxDeviceName(deviceID) {
			return nil, nil, fmt.Errorf("VFIO not supported for device %s", deviceID)
		}
		// if the SR-IOV device is bound to VFIO, then there is nothing
		// to do as it will be passed to the KVM VM directly
		contIface.Name = ifName
		contIface.Mac = ifInfo.MAC.String()
		contIface.Sandbox = netns.Path()
	} else {
		// 1. Move netdevice to Container namespace
		if len(netdevice) != 0 {
			// Record the original netdevice name as the link alias before touching
			// the device. It shows which VF backs the renamed pod interface, and
			// CNI DEL renames the VF back from it when the pod annotations are
			// already gone. Only simulated devices depend on it: they are veths
			// identified by name alone, so without the alias they could not be
			// returned to the host (see returnSimulatedNetdevsToHost). Physical
			// VFs are found again through their PCI address whatever their name.
			hostLink, err := util.GetNetLinkOps().LinkByName(netdevice)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to lookup device %s: %v", netdevice, err)
			}
			if err := util.GetNetLinkOps().LinkSetAlias(hostLink, netdevice); err != nil {
				return nil, nil, fmt.Errorf("failed to set alias on device %s: %v", netdevice, err)
			}
			newNetdevName, err := safeMoveIfToNetns(netdevice, netns, containerID)
			if err != nil {
				return nil, nil, err
			}
			err = netns.Do(func(_ ns.NetNS) error {
				contIface.Name = ifName
				err = renameLink(newNetdevName, contIface.Name)
				if err != nil {
					return err
				}
				link, err := util.GetNetLinkOps().LinkByName(contIface.Name)
				if err != nil {
					return err
				}
				err = util.GetNetLinkOps().LinkSetHardwareAddr(link, ifInfo.MAC)
				if err != nil {
					return err
				}
				err = util.GetNetLinkOps().LinkSetMTU(link, ifInfo.MTU)
				if err != nil {
					return err
				}
				err = util.GetNetLinkOps().LinkSetUp(link)
				if err != nil {
					return err
				}

				err = setupNetwork(link, ifInfo)
				if err != nil {
					return err
				}

				contIface.Mac = ifInfo.MAC.String()
				contIface.Sandbox = netns.Path()

				return nil
			})
			if err != nil {
				return nil, nil, err
			}
		}
	}

	if !ifInfo.IsDPUHostMode {
		// 2. get device representor name
		hostRepName, err := util.GetFunctionRepresentorName(deviceID)
		if err != nil {
			return nil, nil, err
		}

		// 3. it's not possible to set mac address within container netns for VFIO case,
		// hence set it through VF representor (PCI device IDs only).
		if util.IsPCIDeviceName(deviceID) {
			if err := util.SetVFHardwreAddress(deviceID, ifInfo.MAC); err != nil {
				return nil, nil, err
			}
		}

		hostIface.Name = hostRepName
		link, err := util.GetNetLinkOps().LinkByName(hostIface.Name)
		if err != nil {
			return nil, nil, err
		}

		hostIface.Mac = link.Attrs().HardwareAddr.String()
		// Do not bring the representor up or set MTU here. In full mode the representor must be
		// added to br-int first, then brought up (and set MTU) in ConfigureOVS after the port
		// is added to br-int. This avoids a race where an old pod's CmdDel could bring down the
		// same VF representor and remove it from br-int after we brought the link up but before
		// we added it to br-int.
	}

	return hostIface, contIface, nil
}

func getPfEncapIP(ovsClient client.Client, deviceID string) (string, error) {
	ovs, err := ovsops.GetOpenvSwitch(ovsClient)
	if err != nil {
		return "", fmt.Errorf("failed to get Open_vSwitch row: %w", err)
	}
	return parsePfEncapIPMapping(ovs.ExternalIDs["ovn-pf-encap-ip-mapping"], deviceID)
}

func parsePfEncapIPMapping(mapping, deviceID string) (string, error) {
	if mapping == "" {
		return "", nil
	}
	encapIpMapping := map[string]string{}
	for _, entry := range strings.Split(mapping, ",") {
		tokens := strings.Split(entry, ":")
		if len(tokens) != 2 {
			return "", fmt.Errorf("bad ovn-pf-encap-ip-mapping config: %s", mapping)
		}
		encapIpMapping[tokens[0]] = tokens[1]
	}
	uplinkRepName, err := util.GetUplinkRepresentorName(deviceID)
	if err != nil {
		// FIXME(leih): unlikely to happen, treat this as a valid case and ignore for now.
		klog.Errorf("Failed to get uplink representor for VF PCI address %s: %v",
			deviceID, err)
		return "", nil
	}
	return encapIpMapping[uplinkRepName], nil
}

func getBrIntDatapathType(ovsClient client.Client) (string, error) {
	br, err := ovsops.GetBridge(ovsClient, "br-int")
	if err != nil {
		return "", fmt.Errorf("failed to get bridge br-int: %w", err)
	}
	return br.DatapathType, nil
}

// deleteStalePodPorts removes any existing OVS ports on br-int whose
// Interface external_ids[iface-id] == ifaceID, except hostIfaceName itself
// (which may be a legitimate re-add by a restarted ovnkube-node).
func deleteStalePodPorts(ovsClient client.Client, ifaceID, hostIfaceName string) error {
	stale, err := ovsops.FindInterfacesWithPredicate(ovsClient, func(i *vswitchd.Interface) bool {
		return i.ExternalIDs["iface-id"] == ifaceID
	})
	if err != nil {
		return fmt.Errorf("failed to list interfaces with iface-id %s: %w", ifaceID, err)
	}
	for _, s := range stale {
		if s.Name == hostIfaceName {
			continue
		}
		if err := ovsops.DeletePortWithInterfaces(ovsClient, "br-int", s.Name); err != nil {
			klog.Warningf("Failed to delete stale OVS port %q with iface-id %q from br-int: %v",
				s.Name, ifaceID, err)
		}
	}
	return nil
}

// getExistingIfaceMeta returns the iface-id and effective NAD key recorded in
// the named Interface's external_ids, or (_, _, false) if the interface does
// not exist. An absent NADExternalID is mapped to types.DefaultNetworkName so
// callers can compare directly against ifInfo.NADKey.
func getExistingIfaceMeta(ctx context.Context, ovsClient client.Client, name string, refresh bool) (string, string, bool, error) {
	var existing *vswitchd.Interface
	var err error
	if refresh {
		existing, err = ovsops.GetOVSInterfaceFromDB(ctx, ovsClient, name)
	} else {
		existing, err = ovsops.GetOVSInterface(ovsClient, name)
	}
	if err != nil {
		if errors.Is(err, client.ErrNotFound) {
			return "", "", false, nil
		}
		return "", "", false, fmt.Errorf("failed to get metadata for OVS interface %s: %w", name, err)
	}
	nadKey := existing.ExternalIDs[types.NADExternalID]
	if nadKey == "" {
		nadKey = types.DefaultNetworkName
	}
	return existing.ExternalIDs["iface-id"], nadKey, true, nil
}

func findInterfacesWithSandbox(ovsClient client.Client, sandboxID string) ([]*vswitchd.Interface, error) {
	ifaces, err := ovsops.FindInterfacesWithPredicate(ovsClient, func(iface *vswitchd.Interface) bool {
		return iface.ExternalIDs["sandbox"] == sandboxID
	})
	if err != nil {
		return nil, fmt.Errorf("failed to find OVS interfaces for sandbox %s: %w", sandboxID, err)
	}
	return ifaces, nil
}

// findPodInterfaces returns OVS interfaces matching the sandbox and network.
func findPodInterfaces(ovsClient client.Client, sandboxID, podIfName, netName, nadName string) ([]*vswitchd.Interface, error) {
	ifaces, err := ovsops.FindInterfacesWithPredicate(ovsClient, func(iface *vswitchd.Interface) bool {
		if iface.ExternalIDs["sandbox"] != sandboxID {
			return false
		}
		nadKey := iface.ExternalIDs[types.NADExternalID]
		if netName == types.DefaultNetworkName {
			return nadKey == ""
		}
		// A replacement Pod may reorder NADs, making its indexed NAD keys
		// unreliable for DEL. Match the base NAD and container interface name
		// to distinguish repeated attachments to the same NAD.
		if iface.ExternalIDs["pod-if-name"] != podIfName {
			return false
		}
		nad, _, err := util.GetNadFromIndexedNADKey(nadKey)
		return err == nil && nad == nadName
	})
	if err != nil {
		return nil, fmt.Errorf("failed to find OVS interfaces for sandbox %s, interface %s, NAD %s: %w", sandboxID, podIfName, nadName, err)
	}
	// Prefer a unique name match, but allow a lone default port without pod-if-name.
	if netName == types.DefaultNetworkName && len(ifaces) > 1 {
		var matches []*vswitchd.Interface
		for _, iface := range ifaces {
			if iface.ExternalIDs["pod-if-name"] == podIfName {
				matches = append(matches, iface)
			}
		}
		if len(matches) == 1 {
			return matches, nil
		}
	}
	return ifaces, nil
}

// addOrUpdatePodPort creates or updates the OVS port and its single backing
// Interface on br-int for the given pod iface. extIDs becomes the Interface
// external_ids without removing keys owned by other components. On the default
// network, stripDefaultNetIDs=true explicitly removes NetworkExternalID and
// NADExternalID left by a previous owner. If useDPDK is true the Interface
// type is set to dpdk with mtu_request=mtu.
func addOrUpdatePodPort(ctx context.Context, ovsClient client.Client, hostIfaceName string,
	extIDs map[string]string, useDPDK bool, mtu int, stripDefaultNetIDs bool) error {
	iface := &vswitchd.Interface{ExternalIDs: extIDs}
	if useDPDK {
		m := mtu
		iface.Type = "dpdk"
		iface.MTURequest = &m
	}
	port := &vswitchd.Port{OtherConfig: map[string]string{"transient": "true"}}
	ops, err := ovsops.CreateOrUpdateOVSPortOps(ovsClient, nil, "br-int", hostIfaceName, port, iface)
	if err != nil {
		return fmt.Errorf("failed to build operations for plugging pod interface %s: %w", hostIfaceName, err)
	}
	if stripDefaultNetIDs {
		ops, err = ovsops.RemoveOVSInterfaceExternalIDsOps(ovsClient, ops, hostIfaceName, types.NetworkExternalID, types.NADExternalID)
		if err != nil {
			return fmt.Errorf("failed to clear default-network external IDs from interface %s: %w", hostIfaceName, err)
		}
	}
	if _, err := ovsops.TransactAndCheckWithContext(ctx, ovsClient, ops); err != nil {
		return fmt.Errorf("failure in plugging pod interface %s: %w", hostIfaceName, err)
	}
	return nil
}

// ConfigureOVS performs OVS configurations in order to set up Pod networking.
func ConfigureOVS(ctx context.Context, ovsClient client.Client, namespace, podName, podIfName, hostIfaceName string,
	ifInfo *PodInterfaceInfo, sandboxID, deviceID string, isVFIO bool, getter PodInfoGetter) error {

	var release func()
	if deviceID != "" {
		var err error
		release, err = ovsops.LockOVSInterfaces(ctx, ovsClient, hostIfaceName)
		if err != nil {
			return fmt.Errorf("failed to lock OVS interface %s for pod %s/%s: %w", hostIfaceName, namespace, podName, err)
		}
		defer release()
	}

	ifaceID := util.GetIfaceId(namespace, podName)
	if ifInfo.NetName != types.DefaultNetworkName {
		ifaceID = util.GetUDNIfaceId(namespace, podName, ifInfo.NADKey)
	}
	initialPodUID := ifInfo.PodUID
	ipStrs := make([]string, len(ifInfo.IPs))
	for i, ip := range ifInfo.IPs {
		ipStrs[i] = ip.String()
	}

	dpType, err := getBrIntDatapathType(ovsClient)
	if err != nil {
		return err
	}

	klog.Infof("ConfigureOVS: namespace: %s, podName: %s, hostIfaceName: %s, network: %s, NAD %s, SandboxID: %q, PCI device ID: %s, UID: %q, MAC: %s, IPs: %v",
		namespace, podName, hostIfaceName, ifInfo.NetName, ifInfo.NADKey, sandboxID, deviceID, initialPodUID, ifInfo.MAC, ipStrs)

	// Find and remove any existing OVS port with this iface-id. Pods can
	// have multiple sandboxes if some are waiting for garbage collection,
	// but only the latest one should have the iface-id set.
	if err := deleteStalePodPorts(ovsClient, ifaceID, hostIfaceName); err != nil {
		return err
	}

	// if the specified port was created for other Pod/NAD, return error
	if existingIfaceID, existingNADKey, exists, err := getExistingIfaceMeta(ctx, ovsClient, hostIfaceName, deviceID != ""); err != nil {
		return err
	} else if exists {
		if existingIfaceID != ifaceID {
			return fmt.Errorf("OVS port %s was added for iface-id (%s), now re-adding it for (%s)", hostIfaceName, existingIfaceID, ifaceID)
		}
		if existingNADKey != ifInfo.NADKey {
			return fmt.Errorf("OVS port %s was added for NAD (%s), expect (%s)", hostIfaceName, existingNADKey, ifInfo.NADKey)
		}
	}

	// Add the new sandbox's OVS port, tag the port as transient so stale
	// pod ports are scrubbed on hard reboot
	extIDs := map[string]string{
		"attached_mac": ifInfo.MAC.String(),
		"iface-id":     ifaceID,
		"iface-id-ver": initialPodUID,
		"sandbox":      sandboxID,
	}

	// pod interface name, used to identify CNI request with the same NAD
	if podIfName != "" {
		extIDs["pod-if-name"] = podIfName
	}

	// In case of multi-vtep, host has multipe NICs and each NIC has a VTEP interface, the mapping
	// of VTEP IP to NIC is stored in Open_vSwitch table's `external_ids:ovn-pf-encap-ip-mapping`,
	// the value's format is:
	//   enp1s0f0:<vtep-ip1>,enp193s0f0:<vtep-ip2>,enp197s0f0:<vtep-ip3>
	// Here configure the OVS Interface's encap-ip according to the mapping.
	if deviceID != "" {
		encapIP, err := getPfEncapIP(ovsClient, deviceID)
		if err != nil {
			return err
		}
		if len(encapIP) > 0 {
			extIDs["encap-ip"] = encapIP
		}
	}

	// IPAM is optional for secondary flatL2 networks; thus, the ifaces may not
	// have IP addresses.
	if len(ifInfo.IPs) > 0 {
		extIDs["ip_addresses"] = strings.Join(ipStrs, ",")
	}

	useDPDK := false
	if dpType == types.DatapathUserspace {
		if _, err := util.GetSriovnetOps().GetRepresentorPortFlavour(hostIfaceName); err != nil {
			// The error is not important: the given port is not a switchdev one and won't
			// be used with DPDK. It can happen for legitimate reason. Keep a trace of the
			// event and continue configuring OVS.
			klog.Infof("Port %s cannot be used with DPDK, will use netlink interface in OVS",
				hostIfaceName)
		} else {
			useDPDK = true
		}
	}

	if len(ifInfo.NetdevName) != 0 {
		// NOTE: For SF representor same external_id is used due to https://github.com/ovn-kubernetes/ovn-kubernetes/pull/3054
		// Review this line when upgrade mechanism will be implemented
		extIDs["vf-netdev-name"] = ifInfo.NetdevName
	}
	if isVFIO {
		// VFIO case
		extIDs["vf-is-vfio"] = "true"
	}

	stripDefaultNetIDs := false
	if ifInfo.NetName != types.DefaultNetworkName {
		extIDs[types.NetworkExternalID] = ifInfo.NetName
		extIDs[types.NADExternalID] = ifInfo.NADKey
	} else {
		// Remove network IDs left by an earlier secondary-network attachment.
		stripDefaultNetIDs = true
	}

	if err := addOrUpdatePodPort(ctx, ovsClient, hostIfaceName, extIDs, useDPDK, ifInfo.MTU, stripDefaultNetIDs); err != nil {
		return err
	}

	bandwidthOps, err := clearPodBandwidthOps(ovsClient, sandboxID, hostIfaceName)
	if err != nil {
		return fmt.Errorf("failed to build bandwidth cleanup for interface %s: %w", hostIfaceName, err)
	}
	var link netlink.Link
	if deviceID != "" || ifInfo.Ingress > 0 || ifInfo.Egress > 0 {
		// Preserve cleanup before potentially failing netlink operations. When
		// no link setup is needed, batch cleanup with the policing reset below.
		if _, err = ovsops.TransactAndCheckWithContext(ctx, ovsClient, bandwidthOps); err != nil {
			return fmt.Errorf("failed to clear bandwidth for interface %s: %w", hostIfaceName, err)
		}
		bandwidthOps = nil
		if link, err = util.GetNetLinkOps().LinkByName(hostIfaceName); err != nil {
			return fmt.Errorf("failed to find interface %s: %v", hostIfaceName, err)
		}
	}

	if deviceID != "" {
		// 4. set MTU on the representor
		if err = util.GetNetLinkOps().LinkSetMTU(link, ifInfo.MTU); err != nil {
			return fmt.Errorf("failed to set MTU on %s: %v", hostIfaceName, err)
		}
		// 5. if the interface is not up, set it to up
		err = util.GetNetLinkOps().LinkSetUp(link)
		if err != nil {
			return fmt.Errorf("failed to set link UP on %s: %v", hostIfaceName, err)
		}
	}

	if ifInfo.Ingress > 0 || ifInfo.Egress > 0 {
		err = netlink.LinkSetTxQLen(link, 1000)
		if err != nil {
			return fmt.Errorf("failed to set host veth txqlen: %v", err)
		}
	}
	bandwidthOps, err = setPodBandwidthOps(ovsClient, bandwidthOps, sandboxID, hostIfaceName, ifInfo.Ingress, ifInfo.Egress)
	if err != nil {
		return fmt.Errorf("failed to build bandwidth configuration for interface %s: %w", hostIfaceName, err)
	}
	if _, err = ovsops.TransactAndCheckWithContext(ctx, ovsClient, bandwidthOps); err != nil {
		return fmt.Errorf("failed to configure bandwidth for interface %s: %w", hostIfaceName, err)
	}

	if release != nil {
		// Ownership and link state are now consistent. Do not hold the
		// representor lock while waiting for OVN to install flows.
		release()
	}
	if err := waitForPodInterface(ctx, ovsClient, ifInfo, hostIfaceName, ifaceID, getter,
		namespace, podName, initialPodUID); err != nil {
		// Ensure the error shows up in node logs, rather than just
		// being reported back to the runtime.
		klog.Warningf("[%s/%s %s] pod uid %s: %v", namespace, podName, sandboxID, initialPodUID, err)
		return err
	}
	return nil
}

type PodRequestInterfaceOps interface {
	ConfigureInterface(pr *PodRequest, ovsClient client.Client, getter PodInfoGetter, ifInfo *PodInterfaceInfo) ([]*current.Interface, error)
	UnconfigureInterface(pr *PodRequest, ovsClient client.Client, ifInfo *PodInterfaceInfo, podLister corev1listers.PodLister, pod *corev1.Pod) error
}

type defaultPodRequestInterfaceOps struct{}

var podRequestInterfaceOps PodRequestInterfaceOps = &defaultPodRequestInterfaceOps{}

// ConfigureInterface sets up the container interface
func (*defaultPodRequestInterfaceOps) ConfigureInterface(pr *PodRequest, ovsClient client.Client, getter PodInfoGetter, ifInfo *PodInterfaceInfo) ([]*current.Interface, error) {
	netns, err := ns.GetNS(pr.Netns)
	if err != nil {
		return nil, fmt.Errorf("failed to open netns %q: %v", pr.Netns, err)
	}
	defer netns.Close()

	var hostIface, contIface *current.Interface

	klog.V(5).Infof("CNI Conf %v", pr.CNIConf)
	if pr.CNIConf.DeviceID != "" {
		// SR-IOV Case
		hostIface, contIface, err = setupSriovInterface(netns, pr.SandboxID, pr.IfName, ifInfo, pr.CNIConf.DeviceID, pr.IsVFIO)
	} else {
		if ifInfo.IsDPUHostMode {
			return nil, fmt.Errorf("unexpected configuration, pod request on dpu host. " +
				"device ID must be provided")
		}

		// General case
		hostIface, contIface, err = setupInterface(netns, pr.SandboxID, pr.IfName, ifInfo)
	}
	if err != nil {
		return nil, err
	}

	if !ifInfo.IsDPUHostMode {
		err = ConfigureOVS(pr.ctx, ovsClient, pr.PodNamespace, pr.PodName, pr.IfName, hostIface.Name, ifInfo, pr.SandboxID, pr.CNIConf.DeviceID, pr.IsVFIO, getter)
		if err != nil {
			if cleanupErr := pr.deletePort(ovsClient, hostIface.Name, pr.PodNamespace, pr.PodName); cleanupErr != nil {
				klog.Warningf("Failed to clean up interface after ADD failure: %v", cleanupErr)
			}
			return nil, err
		}
	}

	// Only configure IPv6 specific stuff and wait for addresses to become usable
	// if there are any IPv6 addresses to assign. v4 doesn't have the concept
	// of tentative addresses so it doesn't need any of this.
	haveV6 := false
	for _, ip := range ifInfo.IPs {
		if ip.IP.To4() == nil {
			haveV6 = true
			break
		}
	}
	if haveV6 && !pr.IsVFIO {
		err = netns.Do(func(_ ns.NetNS) error {
			// deny IPv6 neighbor solicitations
			dadSysctlIface := fmt.Sprintf("/proc/sys/net/ipv6/conf/%s/dad_transmits", contIface.Name)
			if _, err := os.Stat(dadSysctlIface); !os.IsNotExist(err) {
				err = setSysctl(dadSysctlIface, 0)
				if err != nil {
					klog.Warningf("Failed to disable IPv6 DAD: %q", err)
				}
			}
			// generate address based on EUI64
			genSysctlIface := fmt.Sprintf("/proc/sys/net/ipv6/conf/%s/addr_gen_mode", contIface.Name)
			if _, err := os.Stat(genSysctlIface); !os.IsNotExist(err) {
				err = setSysctl(genSysctlIface, 0)
				if err != nil {
					klog.Warningf("Failed to set IPv6 address generation mode to EUI64: %q", err)
				}
			}

			return ip.SettleAddresses(contIface.Name, 10*time.Second)
		})
		if err != nil {
			klog.Warningf("Failed to settle addresses: %q", err)
		}
	}

	err = netns.Do(func(_ ns.NetNS) error {
		err := setSysctl("/proc/sys/net/core/txrehash", 0)
		return err
	})
	if err != nil {
		klog.Warningf("Failed to disable", err)
	}

	return []*current.Interface{hostIface, contIface}, nil
}

// returnNetdevToHost renames a container netdevice back to oldName and moves
// it to the host network namespace. Must be called from within the container
// network namespace.
func returnNetdevToHost(link netlink.Link, oldName string, hostNS ns.NetNS) error {
	name := link.Attrs().Name
	if err := util.GetNetLinkOps().LinkSetDown(link); err != nil {
		return fmt.Errorf("failed to bring down container interface %s: %v", name, err)
	}
	if name != oldName {
		if err := util.GetNetLinkOps().LinkSetName(link, oldName); err != nil {
			return fmt.Errorf("failed to rename container interface %s to %s: %v", name, oldName, err)
		}
	}
	if err := util.GetNetLinkOps().LinkSetNsFd(link, int(hostNS.Fd())); err != nil {
		return fmt.Errorf("failed to move container interface %s back to host namespace: %v", oldName, err)
	}
	return nil
}

// returnSimulatedNetdevsToHost returns any simulated netdevices still present in the
// pod network namespace to the host during CNI DEL of the default network.
//
// The runtime only issues a DEL for the default network: the primary UDN
// attachment shares the sandbox and no separate DEL ever comes for it, so
// without this it would be destroyed together with the namespace. A simulated
// device is a veth: losing the pod-side end also destroys the DPU-side
// representor peer, permanently breaking any future pod assigned the same VF.
//
// A link is recognized as a simulated netdevice when its name is the primary
// UDN interface name, or its name or alias matches the simulated netdevice
// naming pattern. The restore name is taken from the link alias recorded at
// setup time, or from the link name itself when that already matches the
// pattern and no alias was recorded. A link whose original name cannot be
// determined is left in place, since the simulated allocator resolves devices
// strictly by name and could never find it again anyway. Renaming before the
// move keeps retries idempotent: a link already renamed by an interrupted run
// is recognized again through its name or alias.
func returnSimulatedNetdevsToHost(netns, hostNS ns.NetNS) error {
	return netns.Do(func(_ ns.NetNS) error {
		links, err := util.GetNetLinkOps().LinkList()
		if err != nil {
			return fmt.Errorf("failed to list container interfaces: %v", err)
		}
		var errs []error
		for _, link := range links {
			attrs := link.Attrs()
			if attrs == nil {
				continue
			}
			name, alias := attrs.Name, attrs.Alias
			isCandidate := name == primaryUDNIfName ||
				util.IsSimulatedNetdevName(name) ||
				util.IsSimulatedNetdevName(alias)
			if !isCandidate {
				continue
			}
			var oldName string
			switch {
			case util.IsSimulatedNetdevName(alias):
				oldName = alias
			case util.IsSimulatedNetdevName(name):
				oldName = name
			default:
				klog.Warningf("Cannot determine the original name of simulated netdevice %s, leaving it in the container namespace", name)
				continue
			}
			if err := returnNetdevToHost(link, oldName, hostNS); err != nil {
				errs = append(errs, err)
				continue
			}
			klog.Infof("Returned simulated netdevice %s to host namespace", oldName)
		}
		return errors.Join(errs...)
	})
}

// GetNS returns NSPathNotExistErr at Statfs, but os.Open returns ENOENT
// if the runtime removes the namespace between the two calls.
func isMissingNetNS(err error) bool {
	var missingNS ns.NSPathNotExistErr
	return errors.As(err, &missingNS) || errors.Is(err, os.ErrNotExist)
}

func (*defaultPodRequestInterfaceOps) UnconfigureInterface(pr *PodRequest, ovsClient client.Client, ifInfo *PodInterfaceInfo, podLister corev1listers.PodLister, pod *corev1.Pod) error {
	podDesc := fmt.Sprintf("for pod %s/%s NAD %s", pr.PodNamespace, pr.PodName, pr.nadName)
	klog.V(5).Infof("Tear down interface (%+v) %s", *pr, podDesc)
	if ifInfo.IsDPUHostMode {
		if pr.CNIConf.DeviceID == "" {
			klog.Warningf("Unexpected configuration %s, pod request on DPU host. device ID must be provided", podDesc)
			return nil
		}
		// nothing else to do in DPUHostMode for VFIO device
		if pr.IsVFIO {
			return nil
		}
		// in the case of VF, we need to rename the container interface to VF name and move it to host
	}

	var ifIndex int
	isSecondary := pr.netName != types.DefaultNetworkName
	var netns ns.NetNS
	var namespaceErr error
	// nothing needs to be done for the VFIO case in the container namespace
	if !pr.IsVFIO {
		var err error
		netns, err = ns.GetNS(pr.Netns)
		if err != nil {
			if ifInfo.IsDPUHostMode {
				if isMissingNetNS(err) {
					// A repeated DEL may arrive after the old sandbox is gone.
					return nil
				}
				return fmt.Errorf("failed to get container namespace %s: %v", podDesc, err)
			}
			// Local host cleanup can use OVS metadata without the namespace.
			var unmountedNS ns.NSPathNotNSErr
			if !isMissingNetNS(err) && !errors.As(err, &unmountedNS) {
				// Preserve access failures for retry even if host cleanup succeeds.
				namespaceErr = fmt.Errorf("failed to get container namespace %s: %w", podDesc, err)
			}
			klog.Warningf("Failed to get container namespace %s: %v; continuing host-side cleanup", podDesc, err)
		}
	}
	if netns != nil {
		defer netns.Close()

		hostNS, err := ns.GetCurrentNS()
		if err != nil {
			return fmt.Errorf("failed to get host namespace %s: %v", podDesc, err)
		}
		defer hostNS.Close()

		// 1. For SRIOV case, we'd need to move device from container namespace back to the host namespace
		// 2. If it is secondary network and not dpu-host mode, then get the container interface index
		//    so that we know the host-side interface name.
		err = netns.Do(func(_ ns.NetNS) error {
			// container side interface deletion
			link, err := util.GetNetLinkOps().LinkByName(pr.IfName)
			if err != nil && ifInfo.IsDPUHostMode && util.GetNetLinkOps().IsLinkNotFoundError(err) &&
				ifInfo.NetdevName != "" && ifInfo.NetdevName != pr.IfName {
				// An earlier DEL may have renamed the device before its move
				// back to the host failed. Look for it in the same sandbox.
				link, err = util.GetNetLinkOps().LinkByName(ifInfo.NetdevName)
			}
			if err != nil {
				if ifInfo.IsDPUHostMode && util.GetNetLinkOps().IsLinkNotFoundError(err) {
					// An earlier DEL may have restored the interface while its
					// annotation cleanup failed and requested this retry.
					return nil
				}
				return fmt.Errorf("failed to get container interface %s %s: %v", pr.IfName, podDesc, err)
			}
			if pr.CNIConf.DeviceID != "" {
				// SR-IOV Case
				// rename the netdevice back to its original name to make sure
				// it is unique in the host namespace. If the original name is
				// unknown, fall back to the link alias recorded at setup time,
				// then to a unique placeholder derived from the sandbox id and
				// the link index.
				oldName := ifInfo.NetdevName
				if oldName == "" {
					oldName = link.Attrs().Alias
				}
				if oldName == "" {
					id := fmt.Sprintf("_0%d", link.Attrs().Index)
					oldName = pr.SandboxID[:(15-len(id))] + id
				}
				if err := returnNetdevToHost(link, oldName, hostNS); err != nil {
					return fmt.Errorf("%v %s", err, podDesc)
				}
			}
			if isSecondary {
				ifIndex = link.Attrs().Index
			}
			return nil
		})
		if err != nil {
			klog.Errorf("Error in UnconfigureInterface: %v", err)
		}

		if ifInfo.IsDPUHostMode && ifInfo.IsSimulatedDPU && !isSecondary {
			// Return any simulated netdevices left in the sandbox (the primary
			// UDN attachment in particular, which gets no DEL of its own) to
			// the host before the namespace is destroyed. Propagate errors so
			// that the runtime retries the DEL rather than proceeding with the
			// namespace teardown.
			if restoreErr := returnSimulatedNetdevsToHost(netns, hostNS); restoreErr != nil {
				return errors.Join(err, fmt.Errorf("failed to return simulated netdevices to host namespace %s: %w", podDesc, restoreErr))
			}
		}
		if ifInfo.IsDPUHostMode {
			return err
		}
	}

	if !ifInfo.IsDPUHostMode {
		var hostIfName string
		var lookupErr error
		switch {
		case pr.CNIConf.DeviceID != "":
			hostIfName, lookupErr = util.GetFunctionRepresentorName(pr.CNIConf.DeviceID)
			if lookupErr != nil {
				lookupErr = fmt.Errorf("failed to get the representor name for DeviceID %s %s: %w", pr.CNIConf.DeviceID, podDesc, lookupErr)
			}
		case isSecondary && ifIndex == 0:
			// Without the container index, the derived name selects the default
			// veth. Use the attachment recorded in OVS, including repeated NADs.
			ifaces, err := findPodInterfaces(ovsClient, pr.SandboxID, pr.IfName, pr.netName, pr.nadName)
			switch {
			case err != nil:
				lookupErr = fmt.Errorf("failed to find secondary attachment %s: %w", podDesc, err)
			case len(ifaces) == 0:
				klog.V(5).Infof("No OVS interface found for secondary attachment %s, sandbox %s interface %s", podDesc, pr.SandboxID, pr.IfName)
			case len(ifaces) == 1:
				hostIfName = ifaces[0].Name
			default:
				klog.Warningf("Skipping ambiguous secondary attachment %s, sandbox %s interface %s: found %d OVS interfaces", podDesc, pr.SandboxID, pr.IfName, len(ifaces))
			}
		default:
			// A short ID cannot identify the host link, but sandbox cleanup can still run.
			hostIfName = hostVethName(pr.SandboxID, ifIndex)
		}
		// Delete the known interface even if discovering other attachments fails.
		var deleteErr, sweepErr error
		if hostIfName != "" {
			deleteErr = pr.deletePort(ovsClient, hostIfName, pr.PodNamespace, pr.PodName)
		}
		var swept []*vswitchd.Interface
		if !isSecondary {
			// Multus calls default DEL last, even after a secondary DEL fails.
			// The sweep also covers primary UDNs and a missing default VF.
			swept, sweepErr = pr.deleteSandboxPorts(ovsClient)
		}
		if lookupErr != nil && pr.CNIConf.DeviceID != "" && sweepErr == nil {
			// A removed device cannot supply its representor name on retry.
			// Only retry if OVSDB still has work the monitor missed.
			remaining, err := pr.hasUnsweptInterfaces(ovsClient, swept)
			if err != nil {
				lookupErr = errors.Join(lookupErr, err)
			} else if !remaining {
				lookupErr = nil
			}
		}
		if err := clearOrphanedPodQoS(ovsClient, pr.SandboxID); err != nil {
			klog.Errorf("Failed to clear orphaned QoS for sandbox %v %s: %v", pr.SandboxID, podDesc, err)
		}
		// After namespace removal, another Pod may already use the IPs in
		// prevResult. VFIO skips namespace lookup even during normal teardown.
		if netns != nil || pr.IsVFIO {
			pr.deletePodConntrack(podLister, pod)
		}
		return errors.Join(namespaceErr, lookupErr, deleteErr, sweepErr)
	}
	return nil
}

func (pr *PodRequest) hasUnsweptInterfaces(ovsClient client.Client, swept []*vswitchd.Interface) (bool, error) {
	ids := map[string]string{"sandbox": pr.SandboxID}
	if pr.netName != types.DefaultNetworkName {
		// Other attachments can still be live during secondary DEL.
		ids["pod-if-name"] = pr.IfName
	}
	owner, _ := ovsdb.NewOvsMap(ids)
	where := []ovsdb.Condition{ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, owner)}
	// A bond member or a port on another bridge was deliberately left
	// alone. Retrying the same row would block DEL indefinitely.
	for _, iface := range swept {
		where = append(where, ovsdb.NewCondition("_uuid", ovsdb.ConditionNotEqual, ovsdb.UUID{GoUUID: iface.UUID}))
	}
	// Bound this fallback read like the direct representor lookup during DEL.
	ctx, cancel := context.WithTimeout(context.Background(), types.OVSDBTimeout)
	defer cancel()
	iface := &vswitchd.Interface{}
	ops, err := ovsClient.Select(iface, &iface.Name)
	if err != nil {
		return false, fmt.Errorf("failed to build remaining interface lookup: %w", err)
	}
	ops[0].Where = where
	results, err := ovsops.TransactAndCheckWithContext(ctx, ovsClient, ops)
	if err != nil {
		return false, fmt.Errorf("failed to check remaining OVS interfaces for sandbox %s: %w", pr.SandboxID, err)
	}
	var ifaces []*vswitchd.Interface
	if err = ovsClient.GetSelectResults(ops, results, &ifaces); err != nil {
		return false, fmt.Errorf("failed to decode remaining OVS interfaces: %w", err)
	}
	// A retry cannot remove a port that DEL deliberately leaves on another bridge.
	for _, candidate := range ifaces {
		port, portErr := getPodPortForCleanup(ctx, ovsClient, candidate, true)
		if portErr != nil {
			return false, portErr
		}
		if port != nil {
			return true, nil
		}
	}
	return false, nil
}

func (pr *PodRequest) deletePodConntrack(podLister corev1listers.PodLister, pod *corev1.Pod) {
	if pr.CNIConf.PrevResult == nil {
		return
	}
	result, err := current.NewResultFromResult(pr.CNIConf.PrevResult)
	if err != nil {
		klog.Warningf("Could not convert result to current version: %v", err)
		return
	}

	// During KubeVirt live migration the VM IPs are preserved and move to the
	// migration target pod running on another node. Flushing them on this
	// pod's CNI DEL would tear down established connections (e.g. the
	// north/south NodePort/SNAT ingress connection routed to the VM) that must
	// survive the migration. Compute, once per DEL, the set of IPs still owned
	// by another living pod of the VM and skip only those; genuinely released
	// IPs (e.g. the source pod's infrastructure IP for a primary UDN) are
	// still flushed as before.
	preservedIPs := pr.migrationPreservedIPs(podLister, pod)

	for _, ip := range result.IPs {
		// Skip known non-sandbox interfaces
		if ip.Interface != nil {
			intIdx := *ip.Interface
			if intIdx >= 0 &&
				intIdx < len(result.Interfaces) && result.Interfaces[intIdx].Sandbox == "" {
				continue
			}
		}
		if preservedIPs.Has(ip.Address.IP.String()) {
			klog.V(5).Infof("Skipping conntrack flush for pod %s/%s IP %s: IP is preserved on another pod of the live-migrated VM",
				pr.PodNamespace, pr.PodName, ip.Address.IP.String())
			continue
		}
		_, err = util.DeleteConntrack(ip.Address.IP.String(), 0, "", netlink.ConntrackReplyAnyIP, nil)
		if err != nil {
			klog.Errorf("Failed to delete Conntrack Entry for %s: %v", ip.Address.IP.String(), err)
			continue
		}
	}
}

// migrationPreservedIPs returns the set of IP addresses that are preserved on
// another living pod of the same KubeVirt VM as the pod being torn down,
// because of a live migration: the migration target pod when the source is
// deleted, or the source pod when a failed migration target is deleted.
// All networks are considered: VMs on the cluster default network can preserve
// their IPs across nodes too. deletePodConntrack still flushes addresses that
// are not owned by the surviving pod, such as released infrastructure IPs.
//
// An empty set is returned (flush everything, the previous behavior) when:
//   - podLister or pod is nil (the unprivileged CNI shim has no apiserver
//     access, or the pod is already gone)
//   - the pod does not belong to a live-migratable VM
//   - there is no live migration, or no other living pod of the VM owns IPs
//
// Note: podLister requires cluster-wide pod visibility, since the surviving
// pod of a live migration always runs on a different node. The cniserver's
// podLister is backed by factory.PodInformer(), which watches pods
// on all nodes.
func (pr *PodRequest) migrationPreservedIPs(podLister corev1listers.PodLister, pod *corev1.Pod) sets.Set[string] {
	preservedIPs := sets.New[string]()
	if podLister == nil || pod == nil {
		return preservedIPs
	}
	// DiscoverLiveMigrationStatus already filters non-VM pods. Primary UDN
	// binding plugins can migrate without the legacy pod-bridge annotation.
	status, err := kubevirt.DiscoverLiveMigrationStatus(podLister, pod)
	if err != nil {
		klog.Warningf("Failed to discover live migration status for pod %s/%s: %v", pr.PodNamespace, pr.PodName, err)
		return preservedIPs
	}
	if status == nil {
		return preservedIPs
	}
	for _, vmPod := range []*corev1.Pod{status.SourcePod, status.TargetPod} {
		if vmPod == nil || vmPod.Name == pr.PodName || util.PodCompleted(vmPod) {
			continue
		}
		podNetworks, err := util.UnmarshalPodAnnotationAllNetworks(vmPod.Annotations)
		if err != nil {
			klog.Warningf("Failed to unmarshal OVN pod annotation of live migration pod %s/%s: %v",
				vmPod.Namespace, vmPod.Name, err)
			continue
		}
		for _, podNetwork := range podNetworks {
			for _, ipStr := range podNetwork.IPs {
				ip, _, err := net.ParseCIDR(ipStr)
				if err != nil {
					klog.Warningf("Failed to parse IP %q from OVN pod annotation of live migration pod %s/%s: %v",
						ipStr, vmPod.Namespace, vmPod.Name, err)
					continue
				}
				preservedIPs.Insert(ip.String())
			}
		}
	}
	return preservedIPs
}

type podPortCleanup int

const (
	cleanupVethPort podPortCleanup = iota
	cleanupVFPort
	cleanupUnmarkedPort
)

// getPodPortForCleanup skips bonds and ports on other bridges.
// The br-int port must have the same name as its only interface.
func getPodPortForCleanup(ctx context.Context, ovsClient client.Client, iface *vswitchd.Interface, retryTopology bool) (*vswitchd.Port, error) {
	port, err := ovsops.GetOVSPort(ovsClient, iface.Name)
	if err != nil && !errors.Is(err, client.ErrNotFound) {
		return nil, fmt.Errorf("failed to look up OVS port %s: %w", iface.Name, err)
	}
	if retryTopology && (err != nil || (len(port.Interfaces) == 1 && port.Interfaces[0] != iface.UUID)) {
		// A bond member may never have a same-named Port. Retry only if
		// OVSDB confirms the monitor missed a matching single-interface Port.
		results, readErr := ovsops.TransactAndCheckWithContext(ctx, ovsClient, []ovsdb.Operation{{
			Op: ovsdb.OperationSelect, Table: vswitchd.PortTable, Columns: []string{"_uuid"},
			Where: []ovsdb.Condition{
				ovsdb.NewCondition("name", ovsdb.ConditionEqual, iface.Name),
				ovsdb.NewCondition("interfaces", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: iface.UUID}),
			},
		}})
		if readErr != nil {
			return nil, fmt.Errorf("failed to check OVS port for interface %s: %w", iface.Name, readErr)
		}
		if len(results[0].Rows) > 0 {
			return nil, fmt.Errorf("OVS monitor port %s does not yet reference interface %s; retry VF cleanup", iface.Name, iface.UUID)
		}
	}
	if err != nil || len(port.Interfaces) != 1 || port.Interfaces[0] != iface.UUID {
		klog.Warningf("Leaving interface %s untouched: not a matching single-interface OVS port", iface.Name)
		return nil, nil
	}
	bridge, err := ovsops.GetBridge(ovsClient, "br-int")
	if err != nil && !errors.Is(err, client.ErrNotFound) {
		return nil, fmt.Errorf("failed to look up br-int for interface %s: %w", iface.Name, err)
	}
	if err == nil && slices.Contains(bridge.Ports, port.UUID) {
		return port, nil
	}
	if retryTopology {
		if err != nil {
			return nil, fmt.Errorf("OVS monitor bridge br-int is missing for port %s; retry VF cleanup", iface.Name)
		}
		// The monitor may lag, but retrying a port on another bridge would
		// block DEL indefinitely. Check both rows in one OVSDB snapshot.
		// OVS can replace the Port while keeping the same Interface.
		portUUID := ovsdb.UUID{GoUUID: port.UUID}
		results, readErr := ovsops.TransactAndCheckWithContext(ctx, ovsClient, []ovsdb.Operation{{
			Op: ovsdb.OperationSelect, Table: vswitchd.PortTable, Columns: []string{"_uuid"},
			Where: []ovsdb.Condition{
				ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, portUUID),
				ovsdb.NewCondition("name", ovsdb.ConditionEqual, iface.Name),
				ovsdb.NewCondition("interfaces", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: iface.UUID}),
			},
		}, {
			Op: ovsdb.OperationSelect, Table: vswitchd.BridgeTable, Columns: []string{"_uuid"},
			Where: []ovsdb.Condition{
				ovsdb.NewCondition("name", ovsdb.ConditionEqual, "br-int"),
				ovsdb.NewCondition("ports", ovsdb.ConditionExcludes, portUUID),
			},
		}})
		if readErr != nil {
			return nil, fmt.Errorf("failed to check br-int membership for port %s: %w", iface.Name, readErr)
		}
		// Skip cleanup only if the cached Port still matches this Interface
		// and br-int exists without that Port.
		if len(results[0].Rows) == 0 || len(results[1].Rows) == 0 {
			return nil, fmt.Errorf("OVS monitor topology for port %s differs from OVSDB; retry VF cleanup", iface.Name)
		}
	}
	klog.Warningf("Leaving interface %s untouched: pod port is not attached to br-int", iface.Name)
	return nil, nil
}

// deletePort skips unowned or unsuitable ports and returns OVS and locking
// failures so DEL can be retried. Host-link cleanup remains best effort.
func (pr *PodRequest) deletePort(ovsClient client.Client, ifaceName, podNamespace, podName string) error {
	cleanup := cleanupVethPort
	if pr.CNIConf.DeviceID != "" {
		cleanup = cleanupVFPort
	}
	return pr.deletePortWithCleanup(ovsClient, ifaceName, podNamespace, podName, cleanup)
}

func (pr *PodRequest) deletePortWithCleanup(ovsClient client.Client, ifaceName, podNamespace, podName string, cleanup podPortCleanup) error {
	podDesc := fmt.Sprintf("%s/%s", podNamespace, podName)
	// Rollback may run with the ADD context already canceled.
	ctx, cancel := context.WithTimeout(context.Background(), types.OVSDBTimeout)
	defer cancel()
	isVFDevice := cleanup == cleanupVFPort
	var link netlink.Link
	var linkErr error
	if cleanup == cleanupUnmarkedPort {
		// Local CNI attaches only veths and representors. A vhost-vDPA
		// representor can lack both VF markers, so check the host link.
		link, linkErr = util.GetNetLinkOps().LinkByName(ifaceName)
		isVFDevice = linkErr == nil && link.Type() != "veth"
	}
	// A failed lookup can hide a representor. Keep VF locking and topology
	// retries unless the error confirms the link is gone.
	var missingLink netlink.LinkNotFoundError
	mayBeVF := isVFDevice || (linkErr != nil && !errors.As(linkErr, &missingLink))
	if mayBeVF {
		// The lock keeps ADD from reclaiming a representor during LinkSetDown.
		// The OVSDB wait guards deletion even if the link lookup races with ADD.
		release, err := ovsops.LockOVSInterfaces(ctx, ovsClient, ifaceName)
		if err != nil {
			return fmt.Errorf("failed to lock pod %q interface %s for deletion: %w", podDesc, ifaceName, err)
		}
		defer release()
	}
	var portOps []ovsdb.Operation
	// ADD rollback can run after ConfigureOVS rejected an existing interface.
	// CNI owns only a same-named, single-interface port in this sandbox on
	// br-int. Check before touching either OVS or the host link; resolving a
	// bond member to its enclosing port would remove the entire bond.
	var iface *vswitchd.Interface
	var err error
	if cleanup != cleanupVethPort {
		// A stale monitor can make a reclaimed port look owned by this sandbox.
		iface, err = ovsops.GetOVSInterfaceFromDB(ctx, ovsClient, ifaceName)
	} else {
		iface, err = ovsops.GetOVSInterface(ovsClient, ifaceName)
	}
	if err == nil {
		// Default DEL intentionally removes attachments from multiple
		// NADs. ADD rollback, however, must not undo an attachment that failed
		// ConfigureOVS's iface-id or NAD ownership check.
		if pr.Command == CNIAdd {
			expectedIfaceID := util.GetIfaceId(podNamespace, podName)
			expectedNAD := ""
			if pr.netName != types.DefaultNetworkName {
				expectedIfaceID = util.GetUDNIfaceId(podNamespace, podName, pr.nadKey)
				expectedNAD = pr.nadKey
			}
			if iface.ExternalIDs["iface-id"] != expectedIfaceID || iface.ExternalIDs[types.NADExternalID] != expectedNAD {
				klog.Warningf("Leaving interface %s untouched: it belongs to a different pod attachment", ifaceName)
				return nil
			}
		}
		if iface.ExternalIDs["sandbox"] != pr.SandboxID {
			klog.V(5).Infof("Leaving interface %s untouched: owned by a different sandbox", ifaceName)
			return nil
		}
		port, portErr := getPodPortForCleanup(ctx, ovsClient, iface, pr.Command == CNIDel && mayBeVF)
		if portErr != nil || port == nil {
			return portErr
		}
		portOps, err = clearPodBandwidthOps(ovsClient, pr.SandboxID, ifaceName)
		if err == nil {
			// A new ADD can reclaim the same Interface UUID. Check ownership
			// in the transaction, not just in the monitor snapshot above.
			owner, _ := ovsdb.NewOvsMap(map[string]string{"sandbox": pr.SandboxID})
			zero := 0
			portOps = append([]ovsdb.Operation{{
				Op: ovsdb.OperationWait, Table: vswitchd.InterfaceTable, Timeout: &zero,
				Where: []ovsdb.Condition{
					ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: iface.UUID}),
					ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, owner),
				},
				Columns: []string{"_uuid"}, Until: string(ovsdb.WaitConditionEqual),
				Rows: []ovsdb.Row{{"_uuid": ovsdb.UUID{GoUUID: iface.UUID}}},
			}}, portOps...)

			portOps, err = ovsops.DeletePortWithInterfacesOps(ovsClient, portOps, port, "br-int")
		}
		if err != nil {
			return fmt.Errorf("failed to build cleanup for pod %q interface %s: %w", podDesc, ifaceName, err)
		}
	} else if !errors.Is(err, client.ErrNotFound) {
		return fmt.Errorf("failed to look up pod %q interface %s before deletion: %w", podDesc, ifaceName, err)
	} else if cleanup == cleanupUnmarkedPort || (cleanup == cleanupVethPort && pr.Command == CNIDel) {
		// Without the OVS owner, a delayed DEL cannot distinguish a reused
		// veth name. ADD rollback still owns the link it just created.
		return nil
	} else if _, portErr := ovsops.GetOVSPort(ovsClient, ifaceName); !errors.Is(portErr, client.ErrNotFound) {
		if portErr != nil {
			return fmt.Errorf("failed to look up OVS port %s: %w", ifaceName, portErr)
		}
		klog.Warningf("Leaving port %s untouched: no matching pod interface", ifaceName)
		return nil
	}

	if cleanup != cleanupUnmarkedPort {
		link, linkErr = util.GetNetLinkOps().LinkByName(ifaceName)
		if linkErr != nil {
			klog.Warningf("Failed to find host-side link %s for pod %q: %v", ifaceName, podDesc, linkErr)
		}
	}

	if isVFDevice && linkErr == nil {
		if err = util.GetNetLinkOps().LinkSetDown(link); err != nil {
			klog.Warningf("Failed to bring down pod %q interface %s: %v", podDesc, ifaceName, err)
		}
	}

	// Delete the checked port and its QoS only while the interface still
	// belongs to this sandbox.
	if _, err := ovsops.TransactAndCheck(ovsClient, portOps); err != nil {
		// An ownership change is a safe skip, rather than a cleanup failure.
		if iface != nil {
			owner, lookupErr := ovsops.GetOVSInterfaceFromDB(ctx, ovsClient, ifaceName)
			if errors.Is(lookupErr, client.ErrNotFound) || (lookupErr == nil &&
				(owner.UUID != iface.UUID || owner.ExternalIDs["sandbox"] != pr.SandboxID)) {
				klog.V(5).Infof("Skipping deletion of interface %s: OVS ownership changed", ifaceName)
				return nil
			}
		}
		return fmt.Errorf("failed to delete pod %q OVS port %s: %w", podDesc, ifaceName, err)
	}
	// A repeated DEL can succeed with no OVS operations.
	if len(portOps) > 0 && pr.Command == CNIDel && pr.netName != types.DefaultNetworkName {
		klog.Infof("Deleted secondary OVS port %s for pod %s interface %s", ifaceName, podDesc, pr.IfName)
	}

	// Delete only the veth we checked. A different link may now have its name.
	if linkErr == nil && !isVFDevice && link.Type() == "veth" {
		if err = util.GetNetLinkOps().LinkDelete(link); err != nil {
			klog.Warningf("Failed to delete pod %q interface %s: %v", podDesc, ifaceName, err)
		}
	}
	return nil
}

// deleteSandboxPorts returns the monitor rows it considered, including
// ports skipped by the ownership and topology checks.
func (pr *PodRequest) deleteSandboxPorts(ovsClient client.Client) ([]*vswitchd.Interface, error) {
	ifaces, err := findInterfacesWithSandbox(ovsClient, pr.SandboxID)
	if err != nil {
		return nil, err
	}
	var sweepErr error
	for _, iface := range ifaces {
		// The default request's DeviceID describes only its own attachment.
		cleanup := cleanupUnmarkedPort
		if iface.ExternalIDs["vf-netdev-name"] != "" || iface.ExternalIDs["vf-is-vfio"] == "true" {
			cleanup = cleanupVFPort
		}
		sweepErr = errors.Join(sweepErr, pr.deletePortWithCleanup(ovsClient, iface.Name, pr.PodNamespace, pr.PodName, cleanup))
	}
	return ifaces, sweepErr
}
