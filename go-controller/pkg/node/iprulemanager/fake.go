// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package iprulemanager

import (
	"fmt"
	"time"
)

type FakeControllerWithError struct {
}

func (f *FakeControllerWithError) Run(_ <-chan struct{}, _ time.Duration) {
}
func (f *FakeControllerWithError) Add(_ IPRule) error {
	return nil
}
func (f *FakeControllerWithError) EnsureRules(rules ...IPRule) error {
	if len(rules) == 0 {
		return nil
	}
	return f.Add(rules[0])
}

func (f *FakeControllerWithError) AddWithMetadata(_ IPRule, _ string) error {
	return nil
}
func (f *FakeControllerWithError) Delete(_ IPRule) error {
	return nil
}
func (f *FakeControllerWithError) DeleteWithoutRetry(rule IPRule) error {
	return f.Delete(rule)
}

func (f *FakeControllerWithError) DeleteWithMetadata(_ string) error {
	return fmt.Errorf("fake delete metadata error")
}
func (f *FakeControllerWithError) OwnPriority(_ int, _ ...IPRule) error {
	return nil
}
func (f *FakeControllerWithError) OwnPriorityWithProtocol(_ int, _ uint8, _ ...IPRule) error {
	return nil
}
