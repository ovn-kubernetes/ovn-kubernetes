---
description: Steps to cut a new OVN-Kubernetes release.
---

# Release Documentation

## Overview

Each new release of OVN-Kubernetes is defined with a "version" that represents the Git tag of a release, such as v1.0.0. This contains the following:

* Source Code
* Binaries
    * `ovnkube`: which is our main single all-in-one binary executable used to launch the ovnkube control plane and data plane pods in a kubernetes deployment
    * `ovn-k8s-cni-overlay`: is the cni executable to be placed in /opt/cni/bin (or another directory in which kubernetes will look for the plugin) so that it can be invoked for each pod event by kubernetes
    * `hybrid-overlay-node`
    * `ovn-kube-util`: contains the Utils for ovn-kubernetes
    * `ovnkube-trace`: is the binary that contains ovnkube-trace which is an abstraction used to invoke OVN/OVS packet tracing utils
    * `ovnkube-identity`: is the executable that is invoked to run ovn-kubernetes identity manager, which includes the admission webhook and the CertificateSigningRequest approver
* `ovnkube` API configuration 
* scripts used to deploy OVN-Kubernetes including helm charts
* Images for [fedora](https://github.com/ovn-kubernetes/ovn-kubernetes/pkgs/container/ovn-kubernetes%2Fovn-kube-fedora) and [ubuntu](https://github.com/ovn-kubernetes/ovn-kubernetes/pkgs/container/ovn-kubernetes%2Fovn-kube-ubuntu)

## Roadmap

The [public roadmap board](https://github.com/orgs/ovn-kubernetes/projects/1/views/4)
tracks the features and other significant work planned for upcoming releases.
Together with the release [milestones](https://github.com/ovn-kubernetes/ovn-kubernetes/milestones)
and the [enhancement proposals (OKEPs)](../okeps/index.md), it is how the project
plans its direction in the open.

### Adding work to the roadmap

1. Open a GitHub issue that describes the feature or change.
2. For a new feature or another significant change, propose an OKEP, using the
   [OKEP template](../okeps/okep-4368-template.md) and the issue number.
3. To get the request added to the roadmap, bring it up at a
   [community meeting](../governance/MEETINGS.md), or in a thread in the
   [#ovn-kubernetes Slack channel](https://cloud-native.slack.com/archives/C08452HR8V6)
   that tags the maintainers. Do this while the OKEP is still in review, so
   that it can be prioritized early. The maintainers then add the issue to
   the roadmap board and to the milestone of the release it targets.

### Prioritization

The maintainers prioritize roadmap items based on their impact on users and
adopters, their feasibility, whether there are contributors to implement and
maintain them, and how well they fit the project's goals. Priorities are
discussed in the open: in GitHub issues and OKEPs, at the
[community meetings](../governance/MEETINGS.md) and in the
[#ovn-kubernetes Slack channel](https://cloud-native.slack.com/archives/C08452HR8V6).

### Changing the roadmap

Anyone can propose adding, re-prioritizing, moving or removing a roadmap item,
by commenting on its issue, opening a new issue, or raising it at a community
meeting. The maintainers decide, following the
[governance](../governance/GOVERNANCE.md). Changes can be proposed and made
at the community meetings. When a release is cut, items that
did not make it into the release move to a later release milestone or to the
[Unplanned Backlog](https://github.com/ovn-kubernetes/ovn-kubernetes/milestone/9).

## Release Planning

* OVN-Kubernetes uses [milestones](https://github.com/ovn-kubernetes/ovn-kubernetes/milestones) to track release planning
* All feature PRs and OKEPs **must** be tagged with the milestone corresponding to their target release before merging,
  so that they are included in release planning and release notes generation
* Bug fix PRs should also be tagged with the milestone of the release they target
* If you are unsure which release a feature or fix will land in, tag it under the
  [Unplanned Backlog](https://github.com/ovn-kubernetes/ovn-kubernetes/milestone/9) milestone — a maintainer
  will triage and assign it to the correct release
* See the [Roadmap](#roadmap) section for how work is planned across releases

## Release Cadence

* We will do three major releases each year. Ex: 1.x.0 in April 2026 and 1.y.0 in August 2026 and 1.z.0 in December 2026
* The release timings have been fixed roughly to be 3 or so months after a major Kubernetes release (allowing time for that to stabilize and for us to consume that kube release before we cut our own release)
* At a given time we will maintain only two active major releases
  (So when 1.2.0 is released we will stop maintaining and backporting fixes into 1.0.0)
* For a supported major release we will continue to do backports for bug fixes and offer
  support. Patch releases (for example 1.0.1, 1.0.2) do not follow a fixed schedule: they are
  cut case by case, at the maintainers' discretion, based on the fixes that have been backported
  and on demand from end users. Fixes for security vulnerabilities (CVEs) may lead to patch
  releases more frequently.

## Release Process

* You can find our current releases [here](https://github.com/ovn-kubernetes/ovn-kubernetes/releases).
* A major release cut may optionally be preceded by an alpha prerelease and a
  beta prerelease.

### Version strings

A release sets the same version string in several places. Steps 1 and 3 below
change all of them together, because the image checks at startup that its
version matches the `OVN_DAEMONSET_VERSION` set by the chart:

* `Version` in `go-controller/pkg/config/config.go` (reported by `--version`)
* `dist/images/ovnkube.sh`: `ovnkube_version`, the default
  `OVN_DAEMONSET_VERSION`, every `check_ovn_daemonset_version` call and the
  version comments
* `OVN_DAEMONSET_VERSION` in `dist/images/run-ovn-dpu.sh` and
  `dist/images/run-ovnkube-node-dpu.sh`
* `version` and `appVersion` in `helm/ovn-kubernetes/Chart.yaml` (including the
  subchart dependency versions), in each subchart's `Chart.yaml` and in
  `helm/sdn-dashboard/Chart.yaml`
* the `OVN_DAEMONSET_VERSION` values in the chart templates
* the version badge in `helm/ovn-kubernetes/README.md` (see
  [regenerating the chart README](#regenerating-the-chart-readme))

These PRs change `OVN_DAEMONSET_VERSION`, so `ovn-upgrade-e2e` is expected to
fail on them: the node it keeps on the old image starts with the new version
and fails the startup version check in `ovnkube.sh`.

### Regenerating the chart README

`helm/ovn-kubernetes/README.md` is generated by
[helm-docs](https://github.com/norwoodj/helm-docs) from `README.md.gotmpl`. The
chart has no `values.yaml`, so a default `helm-docs` run skips it. Point
helm-docs at the values file instead:

```
cd helm/ovn-kubernetes && helm-docs --chart-search-root . --chart-to-generate . --values-file values-single-node-zone.yaml
```

### Steps for releasing X.Y.0

1. **Release PR on `master`:** in one PR (see the
   [sample release PR](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/4333)):
    * set all the [version strings](#version-strings) to the release version,
      for example from `1.5.0-dev` to `1.5.0`;
    * change the default image tags and install instructions from `master` to
      `release-X.Y`, so that the release chart and docs deploy the release
      image:
        * `global.image.tag` in `helm/ovn-kubernetes/values-single-node-zone.yaml`
        * `global.dpuImage.tag` in `helm/ovn-kubernetes/values-single-node-zone-dpu.yaml`
        * the `global.image.tag` default in `helm/ovn-kubernetes/README.md` (see
          [regenerating the chart README](#regenerating-the-chart-readme))
        * the default `TAG` in `helm/basic-deploy.sh`, which passes it to
          `helm install` with `--set` and would otherwise override the chart
          default, and the same tag in the `BUILD_IMAGE` check below it, which
          stops a local build from being deployed without being pushed
        * the example `helm install` command in
          `docs/installation/launching-ovn-kubernetes-with-helm.md`
        * the `global.image` and `global.dpuImage` examples in
          `docs/installation/launching-ovn-kubernetes-with-dpu.md`
        * in `docs/installation/INSTALL.KUBEADM.md`, the public image it
          refers to, and the `git clone` command (add `-b release-X.Y` so that
          the release chart is used)

    Release images are published per branch and are multi-arch (for example
    `ghcr.io/ovn-kubernetes/ovn-kubernetes/ovn-kube-ubuntu:release-X.Y`), so
    without the tag change the release chart deploys the development image.
    The `vX.Y.0` tag and GitHub release are created from this commit.

2. **Cut the branch:** once the release PR merges, cut `release-X.Y` from that
   commit on the same day. The branch starts with the release version and the
   `release-X.Y` image tags, so no changes are needed on the branch.

3. **Back on `master`:** in one PR, set all the
   [version strings](#version-strings) to the next development version, for
   example from `1.5.0` to `1.6.0-dev`, and change the image tags and install
   instructions from step 1 back to `master` (including removing
   `-b release-X.Y` from the kubeadm `git clone`). This makes it clear that
   charts and binaries built from `master` are development code, not the
   previous release.

4. **Housekeeping:**
    * Create the `backport:release-X.Y` label for the new branch, and delete
      the label of the release that goes out of support.
    * Mark the release that goes out of support as not maintained anymore in
      [Information on Past Releases](#information-on-past-releases).
    * Add a row for the new release to the tables in
      [External requirements](../features/requirements.md).

### Patch releases

Patch releases (`vX.Y.Z`) are made from the `release-X.Y` branch, which carries
the backported fixes and the `release-X.Y` image tags from step 1. Create the
`vX.Y.Z` tag and GitHub release on `release-X.Y`, never on `master`, and make
any version updates for the patch release on that branch.

### Release Notes

* Every PR must include a `release-note` fenced code block in its description (enforced by CodeRabbit).
  These notes are collected during release cuts to highlight user-facing changes in the changelog.
  The block must contain either a short user-facing description of the change or the single word `NONE`.
  ````
  ```release-note
  Added support for X feature in Y component.
  ```
  ````
  or for non-user-facing changes:
  ````
  ```release-note
  NONE
  ```
  ````
* **Write a release note** when the PR does any of the following:
  - Adds a new user-facing feature or capability
  - Introduces or changes a CLI flag, config knob, or Helm value that operators set
  - Adds, changes, or removes a CRD, API field, or user-facing annotation contract
  - Changes Helm chart templates, default values, or upgrade behavior that affects rendered output
  - Deprecates or removes existing functionality
  - Introduces a breaking change or migration step that affects operators or end users
  - Changes default behavior users or operators rely on
  - Fixes a bug whose resolution changes user-visible behavior or compatibility
    (exception: if the bug was never reported by users and the fix lands before
    any release ships with the broken behavior, `NONE` is acceptable)
* **Use `NONE`** for everything else: routine bug fixes, refactors, test changes, CI improvements,
  docs, internal-only changes, performance/scale work, and internal architecture migrations.
* Release notes are generated from the `release-note` blocks of all PRs merged into a release. Any PR with
  a meaningful (non-`NONE`) `release-note` block will be included in the release notes.

## Backport Request

* If a PR needs to be backported to an older release, request it by adding a
  `backport:release-X.Y` label to the PR for each target release. Only
  maintained releases have a label.
* If you cannot add labels, ask in a PR comment, on slack or at the community
  meeting and someone with triage or write access will add them.

### Automated backport

The `backport` GitHub workflow acts on the `backport:release-X.Y` labels. They
can be added before or after the merge. Once the PR is merged, the workflow
cherry-picks its commits onto each labeled release branch and opens a PR titled
`[release-X.Y] <original title>` that links to the original PR and copies its
description and assignees.

If a cherry-pick does not apply cleanly, or the PR branch contains merge
commits, no PR is opened for that release and the workflow posts a comment on
the original PR with the commands to cherry-pick locally. Follow the manual
steps below in that case.

### Preparing a backport manually

1. Create a branch from the target `release-X.Y` branch.
2. Cherry-pick the original commits with `git cherry-pick -x <commit>` so each
   backport commit records its source.
3. Resolve any conflicts, keeping the fix appropriate for the release branch.
   When conflicts occur, we recommend keeping a `Conflicts:` section in the
   final commit message. List the affected files and briefly explain why each
   conflict occurred and how it was resolved. For example:

    ```text
    Conflicts:
        go-controller/pkg/ovn/example.go
            The release branch lacks the helper introduced by a later
            refactor. Applied the fix to the existing inline logic.
    ```

4. Run the relevant tests on the release branch, including coverage of any
   conflict resolutions.
5. Open a PR targeting `release-X.Y`, link the original PR, and describe any
   adaptations and the testing performed. Prepare a separate PR for each target
   release.

## Information on Past Releases

* [v1.0.0](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/release-1.0) - [release-notes](https://github.com/ovn-kubernetes/ovn-kubernetes/releases/tag/v1.0.0) - not maintained anymore.
* [v1.1.0](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/release-1.1) - [release-notes](https://github.com/ovn-kubernetes/ovn-kubernetes/releases/tag/v1.1.0) - not maintained anymore.
* [v1.2.0](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/release-1.2) - [release-notes](https://github.com/ovn-kubernetes/ovn-kubernetes/releases/tag/v1.2.0) - not maintained anymore.
* [v1.3.0](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/release-1.3) - [release-notes](https://github.com/ovn-kubernetes/ovn-kubernetes/releases/tag/v1.3.0) - not maintained anymore.
* [v1.4.0](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/release-1.4) - [release-notes](https://github.com/ovn-kubernetes/ovn-kubernetes/releases/tag/v1.4.0) - actively maintained
* [v1.5.0](https://github.com/ovn-kubernetes/ovn-kubernetes/tree/release-1.5) - [release-notes](https://github.com/ovn-kubernetes/ovn-kubernetes/releases/tag/v1.5.0) - actively maintained
