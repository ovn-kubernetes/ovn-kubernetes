// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package testing

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega/format"

	kruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientfeatures "k8s.io/client-go/features"
	// Ensure k8s.io/kubernetes registers and replaces client-go feature gates
	// before init disables WatchListClient for legacy third-party fake clients.
	_ "k8s.io/kubernetes/pkg/features"
)

// OnSupportedPlatformsIt is a wrapper around ginkgo.It to determine if running
// the test is applicable for the current test environment. This is used to skip
// tests that are unable to execute in certain environments. Such as those without
// root or cap_net_admin privileges
func OnSupportedPlatformsIt(description string, f interface{}) {
	ginkgo.GinkgoHelper()
	if !NoRoot() {
		ginkgo.It(description, f)
	} else {
		defer ginkgo.GinkgoRecover()
		ginkgo.Skip(description)
	}
}

type disableWatchListGates struct {
	base clientfeatures.Gates
}

func (g disableWatchListGates) Enabled(key clientfeatures.Feature) bool {
	if key == clientfeatures.WatchListClient {
		return false
	}
	return g.base.Enabled(key)
}

// DisableWatchListClient disables client-go's WatchListClient gate for tests
// even after Kubernetes 1.38 locked it to true. Third-party fake clientsets
// (such as network-attachment-definition-client and ipamclaims) do not yet
// emit WatchList initial-events bookmarks or implement
// IsWatchListSemanticsUnSupported.
// See https://github.com/kubernetes/kubernetes/issues/135895.
func DisableWatchListClient() {
	if _, ok := clientfeatures.FeatureGates().(disableWatchListGates); ok {
		return
	}
	clientfeatures.ReplaceFeatureGates(disableWatchListGates{base: clientfeatures.FeatureGates()})
}

func init() {
	// Gomega's default string diff behavior makes it impossible to figure
	// out what fake command is failing, so turn it off
	format.TruncatedDiff = false
	// SharedInformers and the Kubernetes cache have internal panic
	// handling that interferes with Gingko. Disable it.
	kruntime.ReallyCrash = false
	DisableWatchListClient()
}
