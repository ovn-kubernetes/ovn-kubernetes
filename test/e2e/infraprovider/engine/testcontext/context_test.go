// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package testcontext

import (
	"errors"
	"reflect"
	"testing"
)

func TestExternalContainerPortCleanup(t *testing.T) {
	tests := []struct {
		name       string
		deleteErr  error
		wantEvents []string
	}{
		{name: "release after delete", wantEvents: []string{"delete", "release"}},
		{name: "retain after failed delete", deleteErr: errors.New("delete failed"), wantEvents: []string{"delete"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			context := &TestContext{}
			events := []string{}
			context.AddExternalContainerPortCleanUpFn(1234, func() error {
				events = append(events, "release")
				return nil
			})
			context.AddCleanUpFn(func() error {
				events = append(events, "delete")
				if tt.deleteErr != nil {
					context.RetainExternalContainerPort(1234)
				}
				return tt.deleteErr
			})

			_ = context.CleanUp()
			if !reflect.DeepEqual(events, tt.wantEvents) {
				t.Fatalf("got cleanup events %v, want %v", events, tt.wantEvents)
			}
		})
	}
}
