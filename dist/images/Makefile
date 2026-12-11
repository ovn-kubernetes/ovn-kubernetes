# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

# build image for ovn overlay network cni plugin

# OVN-Kubernetes deployment components use this image.
# This image is built from files in this directory and pushed to
# a docker registry that is accesseble on each node.

# For a user created registry, the registry must be setup ahead of time.
# The registry is configured in /etc/containers/registries.conf
# on each node in both "registries:" and "insecure_registries:" sections.

all: ubuntu-image fedora-image

SLASH = -
ARCH ?= $(subst aarch64,arm64,$(subst x86_64,amd64,$(patsubst i%86,386,$(shell uname -m))))
IMAGE_ARCH = $(SLASH)$(ARCH)
IMAGE ?= ovn-daemonset-fedora
UBUNTU_IMAGE ?= $(if $(filter ovn-daemonset-fedora,$(IMAGE)),ovn-kube-ubuntu$(IMAGE_ARCH),$(IMAGE))
UBUNTU_IMAGE_LATEST ?= $(if $(filter ovn-daemonset-fedora,$(IMAGE)),ovn-kube-ubuntu,$(IMAGE))

OVN_REPO ?= https://github.com/ovn-org/ovn
OVN_GITREF ?=
ifeq ($(OVN_GITREF),)
OVN_FROM := koji
else
OVN_FROM := source
OVN_GITSHA := $(shell git ls-remote "${OVN_REPO}" "${OVN_GITREF}" | sort -k2  -V  |tail -1 | awk '{ print $$1 }')
endif
GO_VERSION ?= 1.26
GO_IMAGE = quay.io/projectquay/golang:${GO_VERSION}
OVN_KUBERNETES_DIR ?= .
KUBECTL_MINOR ?= $(shell awk '/^[[:space:]]*k8s.io\/kubernetes v/ {gsub(/^v/, "", $$2); split($$2, version, "."); print version[1] "." version[2]; exit}' ../../go-controller/go.mod)
UBUNTU_BASE_IMAGE ?= ubuntu:26.10
OVN_DEB_VERSION ?= 26.09.0-1
FEDORA_BASE_IMAGE ?= quay.io/fedora/fedora:44

ifeq ($(strip $(KUBECTL_MINOR)),)
$(error failed to derive KUBECTL_MINOR from ../../go-controller/go.mod)
endif

.PHONY: print-kubectl-minor
print-kubectl-minor:
	@printf '%s\n' '$(KUBECTL_MINOR)'

OCI_BIN ?= docker

# The image of ovnkube/ovn-daemonset-ubuntu should be multi-arched before using it on arm64
ubuntu-image:
	${OCI_BIN} build \
		--build-arg OVN_KUBERNETES_DIR=${OVN_KUBERNETES_DIR} \
		--build-arg BUILDER_IMAGE=${GO_IMAGE} \
		--build-arg KUBECTL_MINOR=${KUBECTL_MINOR} \
		--build-arg UBUNTU_BASE_IMAGE=${UBUNTU_BASE_IMAGE} \
		--build-arg OVN_DEB_VERSION=${OVN_DEB_VERSION} \
		--platform=linux/${ARCH} \
		-t ${UBUNTU_IMAGE} \
		-f Dockerfile.ubuntu ../..
ifeq ($(ARCH),amd64)
ifneq ($(UBUNTU_IMAGE),$(UBUNTU_IMAGE_LATEST))
	${OCI_BIN} tag "${UBUNTU_IMAGE}" \
              "${UBUNTU_IMAGE_LATEST}"
endif
endif

fedora-image:
	${OCI_BIN} pull --platform=linux/${ARCH} ${FEDORA_BASE_IMAGE} 2>/dev/null || true; \
	FEDORA_BASE_DIGEST=$$(${OCI_BIN} inspect --format='{{index .RepoDigests 0}}' ${FEDORA_BASE_IMAGE} 2>/dev/null || echo ""); \
	${OCI_BIN} build \
		--build-arg OVN_FROM=${OVN_FROM} \
		--build-arg OVN_REPO=${OVN_REPO} \
		--build-arg OVN_GITREF=${OVN_GITSHA} \
		--build-arg OVN_KUBERNETES_DIR=${OVN_KUBERNETES_DIR} \
		--build-arg BUILDER_IMAGE=${GO_IMAGE} \
		--build-arg FEDORA_BASE_IMAGE=${FEDORA_BASE_IMAGE} \
		--build-arg FEDORA_BASE_DIGEST=$${FEDORA_BASE_DIGEST} \
		--platform=linux/${ARCH} \
		-t ${IMAGE} \
		-f Dockerfile.fedora ./../..

# Build the image and package the chart with it as the default image into
# CHART_DIR, using OCI_BIN to build. See contrib/kind-helm.sh --package-chart.
CHART_DIR ?= _output
.PHONY: helm-chart
helm-chart:
	../../contrib/kind-helm.sh --experimental-provider $(OCI_BIN) --package-chart $(CHART_DIR)

DOCKER_IMAGE_TAG = latest

# Multi-arch the ubuntu based image with fat-manifest
ubuntu-image-multi-arch:
	./push_manifest.sh ovn-daemonset-ubuntu $(DOCKER_IMAGE_TAG)

.PHONY: ../../go-controller/_output/go/bin/ovnkube

../../go-controller/_output/go/bin/ovnkube:
	cd ../../go-controller ; make

BRANCH = $(shell git rev-parse  --symbolic-full-name HEAD)
COMMIT = $(shell git rev-parse  HEAD)
bld: ../../go-controller/_output/go/bin/ovnkube
	find ../../go-controller/_output/go/bin/ -maxdepth 1 -type f -exec cp -f {} . \;
	rm -rf LICENSES
	cp -R ../../LICENSES .
	echo "ref: ${BRANCH}  commit: ${COMMIT}" > git_info
