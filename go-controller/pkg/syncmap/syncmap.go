// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package syncmap

import (
	"context"
	"sync"

	"k8s.io/klog/v2"
)

type keyLock struct {
	mutex      sync.Mutex
	refCounter int
	unlocked   chan struct{}
}

func (m *keyLock) addRef() {
	m.refCounter++
}

func (m *keyLock) delRef() {
	m.refCounter--
}

// SyncMapComparableKey is a map with lockable keys. It allows to lock the key regardless of whether the entry for
// given key exists. When key is locked other threads can't read/write the key.
type SyncMapComparableKey[T1 comparable, T2 any] struct {
	// keyLocksMutex needs to be locked for every read/write operation with keyLocks.
	// refCounter should be updated for keyLock before keyLocksMutex lock is released.
	// to avoid deadlocks make sure no other locks are acquired when keyLocksMutex is locked.
	keyLocksMutex sync.Mutex
	// map of key mutexes, should only be accessed with keyLocksMutex lock
	// keyLock exists for a key that was locked with LockKey and until all threads that called LockKey
	// execute UnlockKey
	keyLocks map[T1]*keyLock
	// entriesMutex needs to be locked for every read/write operation with entries
	// to avoid deadlocks make sure no other locks are acquired when entriesMutex is locked
	entriesMutex sync.Mutex
	// cache entries
	// should only be accessed with entriesMutex, also
	// read/write for a given key is only allowed with keyLock
	entries map[T1]T2
}

func NewSyncMapComparableKey[T1 comparable, T2 any]() *SyncMapComparableKey[T1, T2] {
	c := SyncMapComparableKey[T1, T2]{
		sync.Mutex{},
		make(map[T1]*keyLock),
		sync.Mutex{},
		make(map[T1]T2),
	}
	return &c
}

// UnlockKey unlocks previously locked key. Call it when all the operations with the given key are done.
func (c *SyncMapComparableKey[T1, T2]) UnlockKey(lockedKey T1) {
	c.keyLocksMutex.Lock()
	defer c.keyLocksMutex.Unlock()
	kLock, ok := c.keyLocks[lockedKey]
	if !ok {
		// this should never happen, since UnlockKey should only be called when the key is Locked
		// and when the key is Locked, c.keyLocks[key] will always have its keyLock.
		// similar to calling Unlock() on unlocked mutex
		klog.Errorf("Unlocking non-existing key %v", lockedKey)
		return
	}
	kLock.delRef()
	// keyLock can be deleted when the last request is being shut down (that is refCount=0)
	// next load request for this key will create a new keyLock
	if kLock.refCounter == 0 {
		delete(c.keyLocks, lockedKey)
	}
	kLock.mutex.Unlock()
	if kLock.unlocked != nil {
		close(kLock.unlocked)
		kLock.unlocked = nil
	}
}

// loadOrStoreKeyLock returns the existing value for keyLock if present.
// Otherwise, it stores and returns the given value.
// The loaded result is true if the value was loaded, false if stored.
// loadOrStoreKeyLock will increase refCounter for returned value
func (c *SyncMapComparableKey[T1, T2]) loadOrStoreKeyLock(lockedKey T1, value *keyLock) (*keyLock, bool) {
	c.keyLocksMutex.Lock()
	defer c.keyLocksMutex.Unlock()
	if kLock, ok := c.keyLocks[lockedKey]; ok {
		kLock.addRef()
		return kLock, true
	} else {
		c.keyLocks[lockedKey] = value
		value.addRef()
		return value, false
	}
}

// LockKey should be called before reading/writing entry value,
// it guarantees exclusive access to the key.
// Unlock(key) should be called once the work for this key is done to unlock other threads
// After the key is unlocked there are no guarantees for the entry for given key
func (c *SyncMapComparableKey[T1, T2]) LockKey(key T1) {
	// if the kLock is not present, we create a new one
	// lock it before adding, to prevent other threads from getting the key lock after we add it
	newKLock := &keyLock{}
	newKLock.mutex.Lock()
	kLock, loaded := c.loadOrStoreKeyLock(key, newKLock)
	// loadOrStoreKeyLock will increase refCounter for the returned kLock,
	// meaning that other threads won't be able to delete this kLock until we decrease refCounter
	// with UnlockKey().
	// if newKLock was stored (!loaded), we already have it locked
	if !loaded {
		return
	}
	// existing kLock was loaded, unlock newKLock since we didn't use it
	newKLock.mutex.Unlock()
	// lock the key
	kLock.mutex.Lock()
}

// TryLockKey acquires the key only if it is immediately available. A successful
// call must be paired with UnlockKey, just like LockKey.
func (c *SyncMapComparableKey[T1, T2]) TryLockKey(key T1) bool {
	c.keyLocksMutex.Lock()
	defer c.keyLocksMutex.Unlock()
	_, acquired := c.tryLockKey(key)
	return acquired
}

// LockKeyWithContext waits for the key or cancellation. Only a successful
// call must be paired with UnlockKey.
func (c *SyncMapComparableKey[T1, T2]) LockKeyWithContext(ctx context.Context, key T1) error {
	if ctx.Done() == nil {
		c.LockKey(key)
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.keyLocksMutex.Lock()
		lock, acquired := c.tryLockKey(key)
		if acquired {
			c.keyLocksMutex.Unlock()
			return nil
		}
		// Subscribe before dropping the map lock so we cannot miss an unlock.
		if lock.unlocked == nil {
			lock.unlocked = make(chan struct{})
		}
		unlocked := lock.unlocked
		c.keyLocksMutex.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-unlocked:
		}
	}
}

// The caller holds keyLocksMutex.
func (c *SyncMapComparableKey[T1, T2]) tryLockKey(key T1) (*keyLock, bool) {
	kLock, ok := c.keyLocks[key]
	if !ok {
		kLock = &keyLock{}
		c.keyLocks[key] = kLock
	}
	// TryLock never waits while holding the map lock.
	if !kLock.mutex.TryLock() {
		return kLock, false
	}
	kLock.addRef()
	return kLock, true
}

// Load returns the value stored in the map for a key, or nil if no value is present.
// The loaded result indicates whether value was found in the map.
func (c *SyncMapComparableKey[T1, T2]) Load(lockedKey T1) (value T2, loaded bool) {
	c.entriesMutex.Lock()
	defer c.entriesMutex.Unlock()
	entry, ok := c.entries[lockedKey]
	return entry, ok
}

// LoadOrStore gets the key value if it's present or creates a new one if it isn't,
// loaded return value signals if the object was present.
func (c *SyncMapComparableKey[T1, T2]) LoadOrStore(lockedKey T1, newEntry T2) (value T2, loaded bool) {
	c.entriesMutex.Lock()
	defer c.entriesMutex.Unlock()
	if entry, ok := c.entries[lockedKey]; ok {
		return entry, true
	} else {
		c.entries[lockedKey] = newEntry
		return newEntry, false
	}
}

// Store sets the value for a key.
// If key-value was already present, it will be over-written
func (c *SyncMapComparableKey[T1, T2]) Store(lockedKey T1, newEntry T2) {
	c.entriesMutex.Lock()
	defer c.entriesMutex.Unlock()
	c.entries[lockedKey] = newEntry
}

// Delete deletes object from the entries map
func (c *SyncMapComparableKey[T1, T2]) Delete(lockedKey T1) {
	c.entriesMutex.Lock()
	defer c.entriesMutex.Unlock()
	delete(c.entries, lockedKey)
}

// GetKeys returns a snapshot of all keys from entries map.
// After this function returns there are no guarantees that the keys in the real entries map are still the same
func (c *SyncMapComparableKey[T1, T2]) GetKeys() []T1 {
	c.entriesMutex.Lock()
	defer c.entriesMutex.Unlock()
	keys := make([]T1, len(c.entries))
	i := 0
	for k := range c.entries {
		keys[i] = k
		i++
	}
	return keys
}

// DoWithLock takes care of locking and unlocking key.
func (c *SyncMapComparableKey[T1, T2]) DoWithLock(key T1, f func(key T1) error) error {
	return c.DoWithLockContext(context.Background(), key, f)
}

// DoWithLockContext skips f if the context is canceled while waiting for the key.
func (c *SyncMapComparableKey[T1, T2]) DoWithLockContext(ctx context.Context, key T1, f func(key T1) error) error {
	if err := c.LockKeyWithContext(ctx, key); err != nil {
		return err
	}
	defer c.UnlockKey(key)
	if err := ctx.Err(); err != nil {
		return err
	}
	return f(key)
}

type SyncMap[T any] struct {
	SyncMapComparableKey[string, T]
}

func NewSyncMap[T any]() *SyncMap[T] {
	return &SyncMap[T]{*NewSyncMapComparableKey[string, T]()}
}
