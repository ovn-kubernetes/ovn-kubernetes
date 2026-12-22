// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package cni

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb"
	ovsops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/vswitchd"
)

type trackingOVSClient struct {
	libovsdbclient.Client
	transactions  int
	afterTransact func()
}

type interfaceLookupErrorClient struct {
	libovsdbclient.Client
	err error
}

func testInterfaceNames(ifaces []*vswitchd.Interface) []string {
	names := make([]string, 0, len(ifaces))
	for _, iface := range ifaces {
		names = append(names, iface.Name)
	}
	return names
}

func (c *interfaceLookupErrorClient) WhereCache(interface{}) libovsdbclient.ConditionalAPI {
	return &interfaceLookupErrorQuery{err: c.err}
}

type interfaceLookupErrorQuery struct {
	libovsdbclient.ConditionalAPI
	err error
}

func (q *interfaceLookupErrorQuery) List(context.Context, interface{}) error {
	return q.err
}

func TestOVSClientInterfaceLookupErrors(t *testing.T) {
	lookupErr := errors.New("cache unavailable")
	c := &interfaceLookupErrorClient{err: lookupErr}

	_, err := findInterfacesWithSandbox(c, "sandbox-id")
	require.ErrorIs(t, err, lookupErr)
	require.ErrorContains(t, err, "sandbox-id")

	_, err = findPodInterfaces(c, "sandbox-id", "net1", "blue", "ns/blue")
	require.ErrorIs(t, err, lookupErr)
	require.ErrorContains(t, err, "sandbox-id")
	require.ErrorContains(t, err, "net1")
	require.ErrorContains(t, err, "ns/blue")
}

func (c *trackingOVSClient) WatchOVSInterface(name string) (<-chan struct{}, func()) {
	return c.Client.(libovsdb.OVSInterfaceWatcher).WatchOVSInterface(name)
}

func (c *trackingOVSClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	c.transactions++
	results, err := c.Client.Transact(ctx, ops...)
	if c.afterTransact != nil {
		c.afterTransact()
	}
	return results, err
}

func TestConfigureOVSCanceledBeforeBandwidth(t *testing.T) {
	ovsClient, _ := newShimOVSTestServer(t, []libovsdbtest.TestData{
		&vswitchd.OpenvSwitch{UUID: "ovs", Bridges: []string{"bridge"}},
		&vswitchd.Bridge{UUID: "bridge", Name: "br-int", Ports: []string{"port"}},
		&vswitchd.Port{UUID: "port", Name: "pod-port", Interfaces: []string{"iface"}},
		&vswitchd.Interface{UUID: "iface", Name: "pod-port", ExternalIDs: map[string]string{
			"sandbox": "sandbox", "iface-id": "ns_pod",
		}},
	})
	require.NoError(t, setPodBandwidthForTest(ovsClient, "sandbox", "pod-port", 10_000_000, 2_000_000))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel after the port update commits, before bandwidth is submitted.
	c := &trackingOVSClient{Client: ovsClient, afterTransact: cancel}
	err := ConfigureOVS(ctx, c, "ns", "pod", "eth0", "pod-port", &PodInterfaceInfo{
		NetName: types.DefaultNetworkName, NADKey: types.DefaultNetworkName,
	}, "sandbox", "", false, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "configure bandwidth for interface pod-port")
	require.Equal(t, 1, c.transactions)
	port, err := ovsops.GetOVSPort(ovsClient, "pod-port")
	require.NoError(t, err)
	require.NotNil(t, port.QOS)
	iface, err := ovsops.GetOVSInterface(ovsClient, "pod-port")
	require.NoError(t, err)
	require.Equal(t, 2000, iface.IngressPolicingRate)
	require.Equal(t, 200, iface.IngressPolicingBurst)
}

func TestAddOrUpdatePodPortCanceled(t *testing.T) {
	ovsClient, cleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{
		OVSData: []libovsdbtest.TestData{
			&vswitchd.OpenvSwitch{UUID: "root-ovs", Bridges: []string{"bridge"}},
			&vswitchd.Bridge{UUID: "bridge", Name: "br-int"},
		},
	})
	require.NoError(t, err)
	t.Cleanup(cleanup.Cleanup)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = addOrUpdatePodPort(ctx, ovsClient, "veth-canceled", map[string]string{"iface-id": "ns_pod"}, false, 1400, false)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "veth-canceled")

	_, err = ovsops.GetOVSPort(ovsClient, "veth-canceled")
	require.ErrorIs(t, err, libovsdbclient.ErrNotFound)
	ovs, err := ovsops.GetOpenvSwitch(ovsClient)
	require.NoError(t, err)
	require.Zero(t, ovs.NextCfg, "a canceled request must not submit the port transaction")
}

func TestOVSClientInterfaceLookups(t *testing.T) {
	const (
		rootUUID           = "00000000-0000-0000-0000-000000000001"
		bridgeUUID         = "00000000-0000-0000-0000-000000000002"
		defaultPortUUID    = "00000000-0000-0000-0000-000000000003"
		defaultIfaceUUID   = "00000000-0000-0000-0000-000000000004"
		secondaryPortUUID  = "00000000-0000-0000-0000-000000000005"
		secondaryIfaceUUID = "00000000-0000-0000-0000-000000000006"
		otherPortUUID      = "00000000-0000-0000-0000-000000000007"
		otherIfaceUUID     = "00000000-0000-0000-0000-000000000008"
	)
	ovsClient, cleanup, err := libovsdbtest.NewOVSTestHarness(libovsdbtest.TestSetup{
		OVSData: []libovsdbtest.TestData{
			&vswitchd.OpenvSwitch{UUID: rootUUID, Bridges: []string{bridgeUUID}},
			&vswitchd.Bridge{UUID: bridgeUUID, Name: "br-int", Ports: []string{
				defaultPortUUID,
				secondaryPortUUID,
				otherPortUUID,
			}},
			&vswitchd.Port{UUID: defaultPortUUID, Name: "veth-default", Interfaces: []string{defaultIfaceUUID}},
			&vswitchd.Interface{
				UUID: defaultIfaceUUID,
				Name: "veth-default",
				ExternalIDs: map[string]string{
					"sandbox":     "sandbox-id",
					"pod-if-name": "eth0",
				},
			},
			&vswitchd.Port{UUID: secondaryPortUUID, Name: "veth-blue", Interfaces: []string{secondaryIfaceUUID}},
			&vswitchd.Interface{
				UUID: secondaryIfaceUUID,
				Name: "veth-blue",
				ExternalIDs: map[string]string{
					"sandbox":           "sandbox-id",
					"pod-if-name":       "net1",
					types.NADExternalID: "ns/blue",
					"vf-netdev-name":    "vf0",
				},
			},
			&vswitchd.Port{UUID: otherPortUUID, Name: "veth-other", Interfaces: []string{otherIfaceUUID}},
			&vswitchd.Interface{
				UUID: otherIfaceUUID,
				Name: "veth-other",
				ExternalIDs: map[string]string{
					"sandbox":     "other-sandbox",
					"pod-if-name": "eth0",
				},
			},
		},
	})
	require.NoError(t, err, "create the OVS test database for sandbox interface lookups")
	t.Cleanup(cleanup.Cleanup)

	ifaces, err := findInterfacesWithSandbox(ovsClient, "sandbox-id")
	require.NoError(t, err, "list OVS interfaces for sandbox-id")
	require.ElementsMatch(t, []string{"veth-default", "veth-blue"}, testInterfaceNames(ifaces), "find only the interfaces owned by sandbox-id")

	ifaces, err = findPodInterfaces(ovsClient, "sandbox-id", "eth0", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err, "look up eth0 on the default network")
	require.Equal(t, []string{"veth-default"}, testInterfaceNames(ifaces), "eth0 must match only the default port in sandbox-id")

	ifaces, err = findPodInterfaces(ovsClient, "sandbox-id", "net1", "blue", "ns/blue")
	require.NoError(t, err, "look up net1 on NAD ns/blue")
	require.Equal(t, []string{"veth-blue"}, testInterfaceNames(ifaces), "net1 must match only the ns/blue attachment")
	require.Equal(t, "vf0", ifaces[0].ExternalIDs["vf-netdev-name"], "the matched net1 row must contain the original VF name")

	for _, name := range []string{"missing", "eth0"} {
		ifaces, err = findPodInterfaces(ovsClient, "sandbox-id", name, "blue", "ns/blue")
		require.NoError(t, err, "look up absent interface %q on NAD ns/blue", name)
		require.Empty(t, ifaces, "secondary lookup must not fall back to a sibling when %s is absent from the NAD", name)
	}
	for _, name := range []string{"missing", "net1"} {
		ifaces, err = findPodInterfaces(ovsClient, "sandbox-id", name, types.DefaultNetworkName, types.DefaultNetworkName)
		require.NoError(t, err, "look up %q on the default network", name)
		require.Equal(t, []string{"veth-default"}, testInterfaceNames(ifaces), "use the sole default port when %q does not match", name)
	}
	ifaces, err = findPodInterfaces(ovsClient, "missing-sandbox", "eth0", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err, "look up eth0 in a missing sandbox")
	require.Empty(t, ifaces, "a missing sandbox must not match another sandbox's eth0")
}

func TestFindPodInterfacesPrefersNameWithinNAD(t *testing.T) {
	bridge := &vswitchd.Bridge{UUID: "bridge", Name: "br-int"}
	data := []libovsdbtest.TestData{&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{bridge.UUID}}, bridge}
	for _, port := range []struct{ name, podIfName, nad string }{
		{"default", "net1", ""},
		{"unnamed", "", ""},
		{"net1", "net1", "ns/blue"},
		{"net2", "net2", "ns/blue/1"},
	} {
		bridge.Ports = append(bridge.Ports, port.name+"-port")
		data = append(data, &vswitchd.Port{UUID: port.name + "-port", Name: port.name, Interfaces: []string{port.name + "-iface"}},
			&vswitchd.Interface{UUID: port.name + "-iface", Name: port.name, ExternalIDs: map[string]string{
				"sandbox": "sandbox", "pod-if-name": port.podIfName, types.NADExternalID: port.nad,
			}})
	}
	c, _ := newShimOVSTestServer(t, data)
	for _, name := range []string{"net1", "net2"} {
		ifaces, err := findPodInterfaces(c, "sandbox", name, "blue", "ns/blue")
		require.NoError(t, err, "look up %s among repeated ns/blue attachments", name)
		require.Equal(t, []string{name}, testInterfaceNames(ifaces), "only the ns/blue attachment named %s should match", name)
	}
	ifaces, err := findPodInterfaces(c, "sandbox", "net1", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err, "look up net1 among multiple default ports")
	require.Equal(t, []string{"default"}, testInterfaceNames(ifaces), "prefer the exact name within the default network")
	ifaces, err = findPodInterfaces(c, "sandbox", "missing", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err, "look up an absent interface among multiple default ports")
	require.ElementsMatch(t, []string{"default", "unnamed"}, testInterfaceNames(ifaces), "return both default ports when neither name matches")
}
