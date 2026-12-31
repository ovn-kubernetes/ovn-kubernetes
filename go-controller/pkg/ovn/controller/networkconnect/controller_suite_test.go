// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package networkconnect

import (
	"testing"

	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func init() {
	ovntest.DisableWatchListClient()
}

func TestNetworkConnectController(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "OVNKube NetworkConnect Controller Suite")
}
