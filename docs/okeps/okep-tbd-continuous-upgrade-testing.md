# OKEP-TBD: Continuous upgrade testing for OVN-Kubernetes

**Tracking issue** — pending. Local discussion draft.

## Problem Statement

The upgrade jobs run E2Es with fresh workloads after each rollout stage. A connection can reset or a NetworkPolicy can briefly allow forbidden traffic during rollout, and both post-stage suites can still pass. Developers want to contineously check their features status during upgrade.

## Goals

- Let contributors register upgrade scenarios alongside the E2Es and fixtures they already maintain.
- Observe the same workloads before, during and after one shared upgrade. Record when a test failed.
- Start with two sample implementations, Service connectivity and NetworkPolicy enforcement.

## Non-Goals

Changing the rollout order, replacing the existing upgrade stage suites run.

## Introduction

The dual-stack KinD upgrade jobs exercise local and shared gateways. The first stage upgrades most nodes while one worker and the control plane run the base image. The second upgrades the last worker and then the control plane. Both stages end with Kubernetes conformance, SIG Network and selected OVN-Kubernetes E2Es. The proposed scenarios start on the base version and keep observing across both transitions. [Current upgrade job](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/e4f5db30f6b30438e0ab2c9adee00cfc83b3e3e8/.github/workflows/test.yml#L521-L579)

## User-Stories/Use-Cases

- **Service connectivity.** As a Service contributor, I want to know whether my original cross-node TCP connection kept carrying traffic in each direction, whether fresh requests reached the expected backend and whether DNS returned the Service IP for each address family.
- **NetworkPolicy enforcement.** As a NetworkPolicy contributor, I want to know whether a denied client ever completed a handshake. An allowed client dials the same listener during the same sampling window so I can distinguish evidence of enforcement from an unreachable server.

## Proposed Solution

Run selected scenarios in parallel on the same cluster.
A feature can register several scenarios, each with one or more named tests.
The feature author writes the test(s) and interprets its evidence. The runner schedules tests and records their results.

### API Details

The proposed Go API belongs in `test/e2e/upgrade`.

```go
type Scenario[F any] struct {
	// Name selects the scenario and identifies it in reports.
	Name string
	// Feature is the label shared with the ordinary feature E2Es.
	Feature ginkgo.Labels
	// CanRun returns true if the cluster supports the scenario
	CanRun func(run Run) (bool, error)
	// Prepare creates the resources required for test(s) to succeed.
	Prepare func(ctx context.Context, run Run) (F, error)
	// Tests define the invariant rule(s).
	Tests func(fixture F) []Test
}

type Run struct {
	// Client accesses the cluster under test.
	Client kubernetes.Interface
	// ID is a unique ID for this run. It maybe used to generate cluster scoped k8 objects names.
	ID string
}

// DeferCleanup registers cleanup to run with a fresh context after evidence collection.
func (r Run) DeferCleanup(cleanup func(context.Context) error)

// Register records the scenario at package initialization and returns it.
func Register[F any](s Scenario[F]) Scenario[F]

type Test struct {
	// Name identifies the invariant within this scenario.
	Name string
	// Before performs an action required by the Test. Optional. Called before Run.
	Before(ctx context.Context) error
	// Run applies the author's invariant.
	Run func(ctx context.Context) ([]Observation, error)
}

type Observation struct {
	// At is when the probe observed the event.
	At time.Time
	// State records whether the evidence met the expectation.
	State State
	// Reason identifies the outcome, such as "forbidden-connection".
	Reason string
}

type State string

const (
	Met     State = "met"
	Unmet   State = "unmet"
	Unknown State = "unknown"
)
```

Use unique scenario names and unique test names within each scenario.
Put feature registrations in `test/e2e/<feature>_upgrade.go` using `package e2e` so both suites can use the same unexported fixture helpers.

```go
var _ = upgrade.Register(upgrade.Scenario[policyFixture]{
	Name:    "network-policy",
	Feature: feature.NetworkPolicy,
	Prepare: preparePolicy,
	Tests:   policyTests,
})

func policyTests(f policyFixture) []upgrade.Test {
	return []upgrade.Test{
		{Name: "ingress-isolation", Run: f.evaluateIngress},
	}
}
```

### Implementation Details

TBD

### Testing Details
TBD

### Documentation Details
TBD

## Risks, Known Limitations and Mitigations
TBD

## OVN-Kubernetes Version Skew
NA

## Backwards Compatibility


## Alternatives
TBD

## References

- The upstream script implements the two CI rollout stages. [Staged upgrade script](https://github.com/ovn-kubernetes/ovn-kubernetes/blob/e4f5db30f6b30438e0ab2c9adee00cfc83b3e3e8/test/scripts/staged-upgrade-ovn.sh#L249-L317)
- The connection disruption test request relates to the Service use case. [Issue #7220](https://github.com/ovn-kubernetes/ovn-kubernetes/issues/7220)
