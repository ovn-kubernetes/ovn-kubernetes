// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
)

// Annotator represents the exported methods for handling node annotations
// Implementations should enforce thread safety on the declared methods
type Annotator interface {
	Set(key string, value interface{}) error
	Delete(key string)
	Run(ctx context.Context) error
}

type nodeAnnotator struct {
	kube     Interface
	nodeName string

	changes map[string]interface{}
	sync.Mutex
}

// NewNodeAnnotator returns a new annotator for Node objects
func NewNodeAnnotator(kube Interface, nodeName string) Annotator {
	return &nodeAnnotator{
		kube:     kube,
		nodeName: nodeName,
		changes:  make(map[string]interface{}),
	}
}

func (na *nodeAnnotator) Set(key string, val interface{}) error {
	na.Lock()
	defer na.Unlock()

	if val == nil {
		na.changes[key] = nil
		return nil
	}

	// Annotations must be either a valid string value or nil; coerce
	// any non-empty values to string
	if reflect.TypeOf(val).Kind() == reflect.String {
		na.changes[key] = val.(string)
	} else {
		bytes, err := json.Marshal(val)
		if err != nil {
			return fmt.Errorf("failed to marshal %q value %v to string: %v", key, val, err)
		}
		na.changes[key] = string(bytes)
	}

	return nil
}

func (na *nodeAnnotator) Delete(key string) {
	na.Lock()
	defer na.Unlock()
	na.changes[key] = nil
}

func (na *nodeAnnotator) Run(ctx context.Context) error {
	na.Lock()
	defer na.Unlock()
	if len(na.changes) == 0 {
		return nil
	}

	return na.kube.SetAnnotationsOnNode(ctx, na.nodeName, na.changes)
}
