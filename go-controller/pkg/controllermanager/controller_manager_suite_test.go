// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package controllermanager

import (
	"testing"

	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestNodeSuite(t *testing.T) {
	ovntest.DisableWatchListClient()
	RegisterFailHandler(Fail)
	RunSpecs(t, "ovnkube controller suite")
}
