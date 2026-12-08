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
					"test-key":    "default-value",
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
					"test-key":          "secondary-value",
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
	require.NoError(t, err)
	t.Cleanup(cleanup.Cleanup)

	ifaces, err := findInterfacesWithSandbox(ovsClient, "sandbox-id")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"veth-default", "veth-blue"}, testInterfaceNames(ifaces), "find only the interfaces owned by sandbox-id")

	names, err := findPodInterfaces(ovsClient, "sandbox-id", "eth0", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err)
	require.Equal(t, []string{"veth-default"}, names)

	names, err = findPodInterfaces(ovsClient, "sandbox-id", "missing", "blue", "ns/blue")
	require.NoError(t, err)
	require.Equal(t, []string{"veth-blue"}, names)

	// A unique name on a different attachment must not override the NAD.
	names, err = findPodInterfaces(ovsClient, "sandbox-id", "eth0", "blue", "ns/blue")
	require.NoError(t, err)
	require.Equal(t, []string{"veth-blue"}, names)
	names, err = findPodInterfaces(ovsClient, "sandbox-id", "net1", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err)
	require.Equal(t, []string{"veth-default"}, names)

	names, err = findPodInterfaces(ovsClient, "sandbox-id", "missing", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err)
	require.Equal(t, []string{"veth-default"}, names)

	value, err := getInterfaceExternalID(ovsClient, "veth-blue", "test-key")
	require.NoError(t, err)
	require.Equal(t, "secondary-value", value)

	_, err = getInterfaceExternalID(ovsClient, "missing-interface", "test-key")
	require.ErrorIs(t, err, libovsdbclient.ErrNotFound)
	require.ErrorContains(t, err, "missing-interface")
	require.ErrorContains(t, err, "test-key")

	// An ambiguous pod interface name must still fall back to the network.
	iface, err := ovsops.GetOVSInterface(ovsClient, "veth-blue")
	require.NoError(t, err)
	iface.ExternalIDs["pod-if-name"] = "eth0"
	ops, err := ovsClient.Where(iface).Update(iface, &iface.ExternalIDs)
	require.NoError(t, err)
	_, err = ovsops.TransactAndCheck(ovsClient, ops)
	require.NoError(t, err)
	names, err = findPodInterfaces(ovsClient, "sandbox-id", "eth0", "blue", "ns/blue")
	require.NoError(t, err)
	require.Equal(t, []string{"veth-blue"}, names)
	names, err = findPodInterfaces(ovsClient, "sandbox-id", "eth0", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err)
	require.Equal(t, []string{"veth-default"}, names)
	names, err = findPodInterfaces(ovsClient, "missing-sandbox", "eth0", types.DefaultNetworkName, types.DefaultNetworkName)
	require.NoError(t, err)
	require.Empty(t, names)
}

func TestFindPodInterfacesPrefersNameWithinNAD(t *testing.T) {
	bridge := &vswitchd.Bridge{UUID: "bridge", Name: "br-int"}
	data := []libovsdbtest.TestData{&vswitchd.OpenvSwitch{UUID: "root", Bridges: []string{bridge.UUID}}, bridge}
	for _, name := range []string{"net1", "net2"} {
		bridge.Ports = append(bridge.Ports, name+"-port")
		data = append(data, &vswitchd.Port{UUID: name + "-port", Name: name, Interfaces: []string{name + "-iface"}},
			&vswitchd.Interface{UUID: name + "-iface", Name: name, ExternalIDs: map[string]string{
				"sandbox": "sandbox", "pod-if-name": name, types.NADExternalID: "ns/blue",
			}})
	}
	c, _ := newShimOVSTestServer(t, data)
	for _, name := range []string{"net1", "net2"} {
		names, err := findPodInterfaces(c, "sandbox", name, "blue", "ns/blue")
		require.NoError(t, err)
		require.Equal(t, []string{name}, names)
	}
}
