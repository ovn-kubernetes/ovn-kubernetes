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

## Release Planning

* OVN-Kubernetes uses [milestones](https://github.com/ovn-kubernetes/ovn-kubernetes/milestones) to track release planning
* All feature PRs and OKEPs **must** be tagged with the milestone corresponding to their target release before merging,
  so that they are included in release planning and release notes generation
* Bug fix PRs should also be tagged with the milestone of the release they target
* If you are unsure which release a feature or fix will land in, tag it under the
  [Unplanned Backlog](https://github.com/ovn-kubernetes/ovn-kubernetes/milestone/9) milestone — a maintainer
  will triage and assign it to the correct release
* Please check our [roadmap](https://github.com/orgs/ovn-kubernetes/projects/5/views/4) for more details on our release tracking process

## Release Cadence

* We will do three major releases each year. Ex: 1.x.0 in April 2026 and 1.y.0 in August 2026 and 1.z.0 in December 2026
* The release timings have been fixed roughly to be 3 or so months after a major Kubernetes release (allowing time for that to stabilize and for us to consume that kube release before we cut our own release)
* At a given time we will maintain only two active major releases
  (So when 1.2.0 is released we will stop maintaining and backporting fixes into 1.0.0)
* For a supported major release we will continue to do backports for backfixes and offer
  support. A minor patch release will be done at a cadence of 4 weeks for every major release.
  Ex. Once 1.0.0 is released, we will do 1.0.1, 1.0.2, 1.0.3 etc. This also depends on a case-by-case
  basis based on demands from end-users and backport statuses.

## Release Process

* You can find our current releases [here](https://github.com/ovn-kubernetes/ovn-kubernetes/releases).
* Every major release cut will be preceded by an alpha prerelease and beta prerelease.
* See [sample release PR](https://github.com/ovn-kubernetes/ovn-kubernetes/pull/4333) which
  will become the head commit for a given release.
* Branch will be cut on the day of release once the release PR merges.
* Create the `backport:release-X.Y` label for the new branch, and delete the
  label of the release that goes out of support.
* Mark the release that goes out of support as not maintained anymore in
  [Information on Past Releases](#information-on-past-releases).
* Add a row for the new release to the tables in
  [External requirements](../features/requirements.md).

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
