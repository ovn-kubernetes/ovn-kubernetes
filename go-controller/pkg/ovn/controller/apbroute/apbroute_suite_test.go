// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package apbroute

import (
	"testing"

	ovntest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestApbroute(t *testing.T) {
	ovntest.DisableWatchListClient()
	RegisterFailHandler(Fail)
	RunSpecs(t, "Admin Based Policy External Route Controller Suite")
}
