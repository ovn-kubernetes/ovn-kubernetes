# Project Areas

ovn-kubernetes organises its codebase into **areas** — focused domains that are
owned by designated **Area Maintainers**. Each area has a clear scope of files
defined in [`CODEOWNERS`](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/master/CODEOWNERS)
and a set of maintainers and reviewers responsible for its health.

For the full governance details — roles, responsibilities, appointment and
removal process — see [Area Maintainers](../governance/GOVERNANCE.md#area-maintainers)
in the governance docs.

## How Areas Work

* Every area is declared as a section in `CODEOWNERS` with a header comment
  identifying the Area Maintainer(s):
  ```
  # Virtualization (Area Maintainer: @user)
  ```
* GitHub automatically assigns reviewers from the listed owners when a PR
  touches files matching the area's patterns.
* Area Maintainers can request a merge by commenting `/area-maintainer-approved`
  on a PR that **exclusively** touches files within their area. The merge bot
  (`.github/workflows/area-merge.yml`) verifies file scope, CI status, and
  authorization before merging or adding the PR to the queue.
* PRs that touch files across multiple areas require a repo Maintainer to merge.

## Merge Bot (ovn-kubernetes-merge-bot)

The area merge workflow uses the **ovn-kubernetes-merge-bot** GitHub App
to act on behalf of area maintainers. Branch protection restricts who can
push to `master`, so the app is on the branch's allow-list.

**Configuration:**

| Item | Location |
|---|---|
| GitHub App | Installed on the `ovn-kubernetes` org ([app settings](https://github.com/organizations/ovn-kubernetes/settings/apps/ovn-kubernetes-merge-bot)) |
| Client ID | Repository variable: `OVN_KUBERNETES_MERGE_BOT` |
| Private key | Repository secret: `OVN_KUBERNETES_MERGE_BOT` |
| Branch protection | `master` — app listed under "Restrict who can push to matching branches" |

The workflow generates a short-lived installation token via
[`actions/create-github-app-token`](https://github.com/actions/create-github-app-token)
at the start of each run. No long-lived access tokens are used during workflow execution.

If CI is still running when `/area-maintainer-approved` is issued, the bot
posts a waiting comment for the PR's current head commit. It rechecks when
`ovn-ci` or `DPU Offload` finishes, including after a retest and for PRs from
forks. New commits require a new `/area-maintainer-approved` command.

Once checks pass, the bot merges directly on branches without a merge queue.
On branches with a queue, it enqueues the PR with the approved head SHA.
GitHub validates the combined changes and merges the PR when the queue's
requirements are met.

If the queue lookup or enqueue request fails, the bot stops. If the PR leaves
the queue without merging, investigate the cause and issue the command again.
See [merge queue checks and retries](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/master/.github/MERGE_QUEUE.md#area-maintainer-commands-and-retries).

## Current Areas

### Virtualization

| | |
|---|---|
| **Scope** | KubeVirt integration, live migration, multi-homing, localnet |
| **Area Maintainer** | [@maiqueb](https://github.com/maiqueb) |
| **Reviewers** | [@qinqon](https://github.com/qinqon), [@ormergi](https://github.com/ormergi) |

**Files:**

| Category | Paths |
|---|---|
| E2E tests | `/test/e2e/kubevirt.go`, `/test/e2e/kubevirt/`, `/test/e2e/multihoming.go`, `/test/e2e/multihoming_utils.go`, `/test/e2e/multihoming_external_router_utils.go`, `/test/e2e/network_segmentation_localnet.go`, `/test/e2e/localnet-underlay.go`, `/test/e2e/network_segmentation_preconfigured_layer2.go` |
| Unit tests | `/go-controller/pkg/ovn/kubevirt_test.go`, `/go-controller/pkg/ovn/multihoming_test.go`, `/go-controller/pkg/ovn/multipolicy_test.go`, `/go-controller/pkg/ovn/layer2_user_defined_network_controller_test.go`, `/go-controller/pkg/util/multi_network_test.go`, `/test/crd-integration/testscenario/cudn/valid-scenarios-localnet.go`, `/test/crd-integration/testscenario/cudn/invalid-scenarios-localnet-*.go` |
| Production code | `/go-controller/pkg/kubevirt/`, `/go-controller/pkg/util/arp.go`, `/go-controller/pkg/util/ndp/` |
| Docs | `/docs/features/live-migration.md`, `/docs/features/multiple-networks/multi-homing.md`, `/docs/features/multiple-networks/multi-network-policies.md` |

## Adding a New Area

1. Open a PR proposing the new area — the PR must be approved by the repo
   Maintainers (see [Governance](../governance/GOVERNANCE.md#area-maintainers)).
2. Add a new section to `CODEOWNERS` with the file patterns and the proposed
   Area Maintainer in the section header comment.
3. Add an entry to this document describing the area's scope, maintainer(s),
   and reviewers.
4. Once merged, the Area Maintainer can begin using `/area-maintainer-approved`
   to merge qualifying PRs.
