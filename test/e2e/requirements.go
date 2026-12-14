// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"github.com/onsi/ginkgo/v2"

	"github.com/ovn-kubernetes/ovn-kubernetes/test/e2e/requires"
)

// At the top level, this runs before the setup of every container.
var _ = ginkgo.BeforeEach(requires.SkipUnlessMet)
