// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package observability

import (
	"context"
	"testing"
	"time"

	"k8s.io/client-go/tools/cache"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestObservabilityManager(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Observability Manager Suite")
}

const cacheSyncTimeout = 30 * time.Second

// expectCacheSync waits for the given caches to sync, failing the spec if they do not. The
// timeout matters: specs close their stop channel in a defer, which cannot run while they are
// blocked here, so an unsynced informer would hang the suite instead of failing.
func expectCacheSync(synced ...cache.InformerSynced) {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(context.Background(), cacheSyncTimeout)
	defer cancel()
	Expect(cache.WaitForCacheSync(ctx.Done(), synced...)).To(BeTrue(), "informer caches failed to sync")
}
