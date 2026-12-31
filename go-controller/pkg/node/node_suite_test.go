// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"testing"

	nodenft "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/nftables"
	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestNodeSuite(t *testing.T) {
	ovntest.DisableWatchListClient()
	RegisterFailHandler(Fail)
	// Specs delete the Node object their controller runs on behalf of; keep
	// that from terminating the test binary.
	ownNodeDeletedExit = func(nodeName string) {
		GinkgoWriter.Printf("ovnkube-node would exit: node %q was deleted\n", nodeName)
	}
	util.SetFakeIPTablesHelpers()
	nodenft.SetFakeNFTablesHelper()
	util.SetSupportsIPv6InterfaceForwarding(false)
	RunSpecs(t, "Node Suite")
}

// Every spec writes sysctls into its own scratch directory, so a spec sees
// only the values it set itself.
var _ = BeforeEach(func() {
	DeferCleanup(util.SetProcSysNetForTesting(GinkgoT().TempDir()))
})
