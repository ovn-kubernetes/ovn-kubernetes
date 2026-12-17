// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package testcontext

import (
	"errors"
	"sync"

	"k8s.io/kubernetes/test/e2e/framework"
)

type TestContext struct {
	sync.Mutex
	cleanUpFns                         []func() error
	retainedExternalContainerPortsLock sync.Mutex
	retainedExternalContainerPorts     map[uint16]struct{}
}

func (c *TestContext) AddCleanUpFn(cleanUpFn func() error) {
	c.Lock()
	defer c.Unlock()
	c.addCleanUpFn(cleanUpFn)
}

func (c *TestContext) addCleanUpFn(cleanUpFn func() error) {
	c.cleanUpFns = append(c.cleanUpFns, cleanUpFn)
}

func (c *TestContext) AddExternalContainerPortCleanUpFn(port uint16, cleanUpFn func() error) {
	c.AddCleanUpFn(func() error {
		c.retainedExternalContainerPortsLock.Lock()
		defer c.retainedExternalContainerPortsLock.Unlock()
		_, retained := c.retainedExternalContainerPorts[port]
		if retained {
			return nil
		}
		return cleanUpFn()
	})
}

// RetainExternalContainerPort keeps the reservation when its listener could
// not be removed, preventing another test from allocating the bound port.
func (c *TestContext) RetainExternalContainerPort(port uint16) {
	c.retainedExternalContainerPortsLock.Lock()
	defer c.retainedExternalContainerPortsLock.Unlock()
	if c.retainedExternalContainerPorts == nil {
		c.retainedExternalContainerPorts = map[uint16]struct{}{}
	}
	c.retainedExternalContainerPorts[port] = struct{}{}
}

func (c *TestContext) CleanUp() error {
	c.Lock()
	defer c.Unlock()
	err := c.cleanUp()
	if err != nil {
		framework.Logf("Cleanup failed: %v", err)
	}
	return err
}

// CleanUp must be synchronized by caller
func (c *TestContext) cleanUp() error {
	var errs []error
	// generic cleanup activities
	for i := len(c.cleanUpFns) - 1; i >= 0; i-- {
		if err := c.cleanUpFns[i](); err != nil {
			errs = append(errs, err)
		}
	}
	c.cleanUpFns = nil
	return errors.Join(errs...)
}
