#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
# SPDX-License-Identifier: Apache-2.0

set -e
set -o pipefail

source "$(dirname "${BASH_SOURCE}")/init.sh"

# Check for `go` binary and set ${GOPATH}.
setup_env

function gocmd {
    cmd="go $1 -buildvcs=false"
    shift
    $cmd "$@"
}

# Disable WatchListClient feature gate for tests.
# Fake clientsets from third-party libraries don't yet support WatchList semantics
# introduced in K8s 1.35, causing informers to hang waiting for bookmark events.
# See: https://github.com/kubernetes/kubernetes/issues/135895
export KUBE_FEATURE_WatchListClient=false

# client-go's cache mutation detector deep-copies objects observed by shared
# informers and panics if they are mutated. It is enabled at package
# initialization, so it must be set before each `go test` process starts.
export KUBE_CACHE_MUTATION_DETECTOR=true

cd "${OVN_KUBE_ROOT}"

PKGS=$(gocmd list -mod vendor -f '{{if len .TestGoFiles}} {{.ImportPath}} {{end}}' ${PKGS:-./cmd/... ./pkg/... ./hybrid-overlay/... ./observability-lib/...} | xargs)

if [[ "$1" == "focus" && "$2" != "" ]]; then
    ginkgo_focus="-ginkgo.focus="$(echo ${2} | sed 's/ /\\s/g')""
fi

TEST_REPORT_DIR=${TEST_REPORT_DIR:="./_artifacts"}
function testrun {
    local idx="${1}"
    local pkg="${2}"
    local go_test="gocmd test -mod=vendor"
    local otherargs="${@:3} "
    local args=""
    local ginkgoargs=
    # enable go race detector
    # FIXME race detector fails with hybrid-overlay tests
    if [[ ! -z "${RACE:-}" ]]; then
        args="-race "
    fi
    if [[ "$USER" != root && " ${root_pkgs[*]} " =~ " $pkg " && -z "${DOCKER_TEST:-}" ]]; then
        testfile=$(mktemp --tmpdir ovn-test.XXXXXXXX)
        echo "sudo required for ${pkg}, compiling test to ${testfile}"
        if [[ ! -z "${RACE:-}" ]]; then
            gocmd test -mod=vendor -race -covermode atomic -c "${pkg}" -o "${testfile}"
        else
            gocmd test -mod=vendor -covermode set -c "${pkg}" -o "${testfile}"
        fi
        args=""
        if [ "$NOROOT" = "TRUE" ]; then
            go_test="${testfile}"
        else
            go_test="sudo -E ${testfile}"
        fi
    fi
    if [[ -n "$ginkgo_focus" ]]; then
        local ginkgoargs=${ginkgo_focus:-}
    fi
    local path=${pkg#github.com/ovn-kubernetes/ovn-kubernetes/go-controller}
    if [ ! -z "${COVERALLS:-}" ]; then
        args="${args} -test.coverprofile=${idx}.coverprofile "
    fi
    if [[ " ${big_pkgs[*]} " =~ " $pkg " ]]; then
        echo "Increasing timeout to 20m for package ${pkg}"
        args="${args} -test.timeout=20m"
    fi
    if grep -q "ginkgo" ."${path}"/*_test.go; then
	    prefix=$(echo "${path}" | cut -c 2- | sed 's,/,_,g')
        ginkgoargs="-ginkgo.v ${ginkgo_focus} -ginkgo.junit-report ${TEST_REPORT_DIR}/junit-${prefix}.xml"
    fi
    args="${args}${otherargs}"
    if [ "$go_test" == "gocmd test -mod=vendor" ]; then
        args=${args}${pkg}
    fi
    echo "${go_test} -test.v ${args} ${ginkgoargs}"
    ${go_test} -test.v ${args} ${ginkgoargs} 2>&1
}

# These packages requires root for network namespace manipulation in unit tests
root_pkgs=(
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/cni"
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/controllermanager"
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node"
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/controllers/egressip"
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/iptables"
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/managementport"
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/routemanager"
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/rulemanager"
    "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/node/vrfmanager"
)

# These packages are big and require more than the 10m default to run the unit tests
big_pkgs=("github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn")

i=0
for pkg in ${PKGS}; do
    testrun "${i}" "${pkg}"
    i=$((i+1))
done

rm -f /tmp/ovn-test.* || true
