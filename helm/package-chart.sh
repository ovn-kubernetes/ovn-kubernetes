#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

# Build the image from this checkout and package the chart into <dir> with that
# image as its default, so `helm install <dir>/ovn-kubernetes-*.tgz` deploys it.
set -euo pipefail

out=${1:?usage: $0 <dir>}
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
repo=${IMAGE_REPO:-localhost/ovn-kube-ubuntu}
tag="$(git -C "${root}" rev-parse --short HEAD)"
# Uncommitted changes get their own tag, since pods pull with IfNotPresent.
if ! git -C "${root}" diff --quiet HEAD; then
  tag+="-dirty-$(git -C "${root}" diff HEAD | git hash-object --stdin | cut -c1-8)"
fi

make -C "${root}/dist/images" ubuntu-image IMAGE="${repo}:${tag}"

stage="$(mktemp -d)"
trap 'rm -rf "${stage}"' EXIT
cp -R "${root}/helm/ovn-kubernetes" "${stage}/"
# The chart has no values.yaml; install the single-node-zone values as the defaults.
sed -e "s|^    repository: .*|    repository: ${repo}|" -e "s|^    tag: .*|    tag: \"${tag}\"|" \
  "${root}/helm/ovn-kubernetes/values-single-node-zone.yaml" > "${stage}/ovn-kubernetes/values.yaml"
helm package "${stage}/ovn-kubernetes" --app-version "${tag}" -d "${out}"
echo "Image: ${repo}:${tag}"
