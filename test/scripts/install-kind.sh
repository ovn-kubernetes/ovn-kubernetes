#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

# Create a kind cluster with OVN-Kubernetes. It needs the tools that
# install-tools.sh installs.

set -ex

SCRIPT_DIR="$( cd "$( dirname "${BASH_SOURCE[0]}" )" >/dev/null 2>&1 && pwd )"

# The cluster runs the official kindest/node image for K8S_VERSION, pulled
# by kind-helm.sh. If a future Kubernetes bump lands before its kindest/node
# image exists and the node image has to be built here again with
# "kind build node-image", wrap the build in a retry loop: kind fetches the
# server tarball and pulls the control-plane images itself with at most one
# retry, so a single connection reset fails the whole kind setup.
# See https://github.com/ovn-kubernetes/ovn-kubernetes/issues/6929

pushd $SCRIPT_DIR/../../contrib
./kind-helm.sh
popd # go our of $SCRIPT_DIR/../../contrib
