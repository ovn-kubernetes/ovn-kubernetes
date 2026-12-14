# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

E2E_REPORT_DIR?=$(CURDIR)/_artifacts
JOB_NAME?="$@"

# CRD integration tests — run against a real kube-apiserver + etcd (envtest).
# setup-envtest downloads the required binaries on first run and caches them in
# ENVTEST_ASSETS_DIR.  No Kind cluster is needed.
#
# Long-term goal: tests from testscenario/ (CRD validation, CEL rules,
# defaulting) that do not require a full Kind cluster will migrate here.
# Tracking issue: https://github.com/ovn-kubernetes/ovn-kubernetes/issues/6932
#
# Usage:
#   make test-crd
#   make test-crd ENVTEST_K8S_VERSION=1.37.0   # override k8s version
ENVTEST_ASSETS_DIR ?= $(CURDIR)/_artifacts/envtest-bin
# Use the latest envtest asset release for this k8s minor (may lag K8S_VERSION
# in .github/workflows/test.yml when patch assets are not published yet).
ENVTEST_K8S_VERSION ?= 1.37.0

.PHONY: test-crd
test-crd:
	mkdir -p $(ENVTEST_ASSETS_DIR)
	cd crd-integration && \
	KUBEBUILDER_ASSETS="$$(go tool setup-envtest \
	    use $(ENVTEST_K8S_VERSION) --bin-dir $(abspath $(ENVTEST_ASSETS_DIR)) -p path)" \
	go test -count=1 -v ./...

# Make no assumptions about network, so run all tests. If on IPv4 or
# IPv6 only network, set appropriately to skip related tests.
PLATFORM_IPV4_SUPPORT?=false
PLATFORM_IPV6_SUPPORT?=false
DUALSTACK_CONVERSION?=false

# Coredump detection settings
# Directory where kind clusters store coredumps
COREDUMP_DIR?=/tmp/kind/logs/coredumps
# Processes to skip when checking for coredumps (pipe-separated for grep)
# https://github.com/ovn-kubernetes/ovn-kubernetes/issues/5782
# https://github.com/ovn-kubernetes/ovn-kubernetes/issues/6299
#
# Don't remove this skip until we trust frr enough not to puke coredumps that
# often.
SKIPPED_COREDUMPS?=zebra|bgpd|mgmtd|bfdd

# Check for coredumps and fail if any are found (excluding skipped processes)
# Usage: $(call check-coredumps)
define check-coredumps
	@if [ -d "$(COREDUMP_DIR)" ]; then \
		coredumps=$$(find "$(COREDUMP_DIR)" -maxdepth 1 -type f 2>/dev/null | grep -v -E '$(SKIPPED_COREDUMPS)' || true); \
		if [ -n "$$coredumps" ]; then \
			echo "ERROR: Coredumps found:"; \
			echo "$$coredumps"; \
			exit 1; \
		fi; \
	fi
endef

# Install the tools the lanes use in /usr/local/bin, in the versions CI uses. It
# replaces the ones already there, and needs sudo.
.PHONY: install-tools
install-tools:
	./scripts/install-tools.sh

# Create a kind cluster. Run install-tools once before.
.PHONY: install-kind
install-kind:
	PLATFORM_IPV4_SUPPORT=$(PLATFORM_IPV4_SUPPORT) \
	PLATFORM_IPV6_SUPPORT=$(PLATFORM_IPV6_SUPPORT) \
	./scripts/install-kind.sh

.PHONY: staged-upgrade-ovn
staged-upgrade-ovn:
	./scripts/staged-upgrade-ovn.sh

.PHONY: shard-%
shard-%:
	E2E_REPORT_DIR=$(E2E_REPORT_DIR) \
	E2E_REPORT_PREFIX=$(JOB_NAME)_ \
	PLATFORM_IPV4_SUPPORT=$(PLATFORM_IPV4_SUPPORT) \
	PLATFORM_IPV6_SUPPORT=$(PLATFORM_IPV6_SUPPORT) \
	DUALSTACK_CONVERSION=$(DUALSTACK_CONVERSION) \
	SINGLE_NODE_CLUSTER=$(SINGLE_NODE_CLUSTER) \
	./scripts/e2e-kind.sh $@ "$(WHAT)"
	$(call check-coredumps)

# control-plane: coredump check is handled by the test framework (wrappedTestFramework)
.PHONY: control-plane
control-plane:
	E2E_REPORT_DIR=$(E2E_REPORT_DIR) \
	E2E_REPORT_PREFIX=$(JOB_NAME)_ \
	PLATFORM_IPV4_SUPPORT=$(PLATFORM_IPV4_SUPPORT) \
	PLATFORM_IPV6_SUPPORT=$(PLATFORM_IPV6_SUPPORT) \
	SUITE="$(SUITE)" \
	./scripts/e2e-cp.sh "$(WHAT)"

.PHONY: conformance
conformance:
	E2E_REPORT_DIR=$(E2E_REPORT_DIR) \
	E2E_REPORT_PREFIX=$(JOB_NAME)_ \
	./scripts/conformance.sh
	$(call check-coredumps)

.PHONY: tools
tools:
	./scripts/test-ovnkube-trace.sh
	$(call check-coredumps)

.PHONY: traffic-flow-tests
traffic-flow-tests:
	TRAFFIC_FLOW_TESTS=$(TRAFFIC_FLOW_TESTS) \
	./scripts/traffic-flow-tests.sh "$(WHAT)"
	$(call check-coredumps)

# The lanes of CI, see test/profiles/README.md. LANE is <lane> or <lane>/<job>;
# SUITE and WHAT narrow it to one suite and a Ginkgo focus.
LANE_TOOL = go -C lane run .

.PHONY: run-lane test-lane list-specs print-env
# Run a lane on a local kind cluster, creating it if needed.
run-lane: COMMAND = run
# Run the suites of a lane on the cluster of KUBECONFIG.
test-lane: COMMAND = test
# List the specs a lane selects, without a cluster.
list-specs: COMMAND = specs
# Print the environment of a lane.
print-env: COMMAND = env
run-lane test-lane list-specs print-env:
	$(if $(LANE),,$(error LANE is required, such as "make $@ LANE=bgp-local-ipv6"; "make list-lanes" lists them))
	@SUITE="$(SUITE)" WHAT="$(WHAT)" $(LANE_TOOL) $(COMMAND) "$(LANE)"

.PHONY: list-lanes
list-lanes:
	@$(LANE_TOOL) lanes

# Print the lanes that run the specs whose name matches WHAT, without a cluster.
.PHONY: find-lanes
find-lanes:
	$(if $(WHAT),,$(error WHAT is required, a regular expression for the name of a spec))
	@$(LANE_TOOL) which "$(WHAT)"

# Check the profiles and suites: that each lane selects specs, and that the jobs
# of a split lane run each of its specs once.
.PHONY: check-lanes
check-lanes:
	@$(LANE_TOOL) check

# The tables of the lanes, suites and settings in the documentation.
REFERENCE = ../docs/developer-guide/testing-reference.md

.PHONY: update-reference
update-reference:
	$(LANE_TOOL) reference > $(REFERENCE)

.PHONY: verify-reference
verify-reference:
	@$(LANE_TOOL) reference | diff -u $(REFERENCE) - || \
		{ echo "$(REFERENCE) is out of date: run make -C test update-reference" >&2; exit 1; }

# Compare the specs that ran in CI with test/uncovered.yaml. REPORTS is a
# directory with the e2e-reports-* artifacts of a run.
.PHONY: check-coverage
check-coverage:
	$(if $(REPORTS),,$(error REPORTS is required, the directory with the e2e-reports-* artifacts))
	@$(LANE_TOOL) coverage "$(abspath $(REPORTS))"
