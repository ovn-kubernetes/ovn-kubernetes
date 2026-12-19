// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package metrics

import (
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
)

func TestPodRecorderStopsWithController(t *testing.T) {
	_, sbClient, cleanup, err := libovsdbtest.NewNBSBTestHarness(libovsdbtest.TestSetup{})
	require.NoError(t, err, "create recorder database harness")
	t.Cleanup(cleanup.Cleanup)
	synctest.Test(t, func(t *testing.T) {
		recorder := NewPodRecorder()
		stop := make(chan struct{})
		recorder.Run(sbClient, stop)
		recorder.AddPod("pod-uid")
		synctest.Wait()
		require.NotNil(t, recorder.getRecord("pod-uid"), "the recorder worker must consume pod observations before shutdown")
		close(stop)
		synctest.Wait()
		require.True(t, recorder.queue.ShuttingDown(), "shutdown must wake the worker blocked on the empty queue")
	})
}
