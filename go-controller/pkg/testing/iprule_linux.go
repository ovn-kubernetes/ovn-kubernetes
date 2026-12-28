// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package testing

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// WithoutIPRuleChanges verifies rule retention through kernel notifications.
// The caller runs inside an isolated network namespace.
func WithoutIPRuleChanges(action func() error) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_NONBLOCK, unix.NETLINK_ROUTE)
	if err != nil {
		return fmt.Errorf("open rule notification socket: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	groups := uint32(1<<(unix.RTNLGRP_IPV4_RULE-1) | 1<<(unix.RTNLGRP_IPV6_RULE-1))
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: groups}); err != nil {
		return fmt.Errorf("subscribe to rule changes: %w", err)
	}
	if err := action(); err != nil {
		return err
	}
	n, _, err := unix.Recvfrom(fd, make([]byte, 8192), unix.MSG_DONTWAIT)
	if !errors.Is(err, unix.EAGAIN) {
		return fmt.Errorf("unchanged rule generated kernel notifications: %d bytes, %v", n, err)
	}
	return nil
}
