// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package syncmap

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

func TestTryLockKey(t *testing.T) {
	m := NewSyncMap[int]()
	m.LockKey("busy")
	require.False(t, m.TryLockKey("busy"), "a held key must not be acquired twice")
	require.True(t, m.TryLockKey("other"), "contention must be local to a key")
	m.UnlockKey("other")
	m.UnlockKey("busy")
	require.Empty(t, m.keyLocks, "failed attempts must not retain references")

	require.True(t, m.TryLockKey("busy"), "the key must be reusable after unlock")
	require.False(t, m.TryLockKey("busy"), "TryLockKey must exclude another attempt")
	m.UnlockKey("busy")
	require.Empty(t, m.keyLocks, "the last unlock must remove the key")
}

func TestLockKeyWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewSyncMap[int]()
		m.LockKey("busy")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled, waiting := make(chan error, 1), make(chan error, 1)
		go func() { canceled <- m.LockKeyWithContext(ctx, "busy") }()
		go func() { waiting <- m.LockKeyWithContext(t.Context(), "busy") }()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)
		require.False(t, m.TryLockKey("busy"))
		m.UnlockKey("busy")
		require.NoError(t, <-waiting)
		m.UnlockKey("busy")
		require.Empty(t, m.keyLocks)
	})
}
