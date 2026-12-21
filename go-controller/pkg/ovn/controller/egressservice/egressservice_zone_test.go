// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package egressservice

import (
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"k8s.io/client-go/util/workqueue"
)

func TestStartupFailureShutsDownQueues(t *testing.T) {
	// The queues have their own timers and goroutines outside the workers'
	// wait group. Only advance the clock for the informer timeout.
	c := &Controller{
		egressServiceSynced: func() bool { return false },
		egressServiceQueue:  workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
		nodesQueue:          workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
	}
	defer c.shutdownQueues()

	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		c.stopCh = stop
		require.ErrorContains(t, c.Run(&sync.WaitGroup{}, 1), "timed out waiting for egress service caches", "startup must fail before the informer syncs")
		require.True(t, c.egressServiceQueue.ShuttingDown(), "failed startup must stop the EgressService queue")
		require.True(t, c.nodesQueue.ShuttingDown(), "failed startup must stop the node queue")
	})
}
