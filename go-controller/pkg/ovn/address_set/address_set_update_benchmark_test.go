// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package addressset

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"testing"
	"time"

	"k8s.io/klog/v2"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
)

// BenchmarkAddressSetUpdate measures what one small change to a large address
// set costs, end to end against the in-memory NB server: building the ops,
// the transaction over the unix socket and the client cache update.
//
// "incremental" uses AddAddresses/DeleteAddresses, the path taken by callers
// that know their diff. "set" uses SetAddresses with the full desired list,
// the path taken by the AddressSetManager (namespace and network policy pod
// selector address sets) and others that reconcile the whole set.
//
// Each iteration adds `delta` new IPs and then removes them again, so the set
// size stays constant. Besides time it reports transactions per iteration and
// the JSON size of each transaction.
//
// ns/op includes the in-memory libovsdb test server, whose mutate applies each
// inserted or deleted value with a reflection scan of the whole column. That
// cost is O(set size) per value and does not exist in the C ovsdb-server, so
// clientns/op reports the time spent outside Transact: what ovnkube itself
// spends building the transaction.
//
// Since SetAddresses sends only the difference, the "set" cases cost the same
// on the wire as "incremental" ones. JSON per transaction (txnbytes/txn),
// before -> after the change:
//
//	set size   whole set resent   1 IP changed   100 IPs changed
//	1k         ~12.7 KB           163 B          1.6 KB
//	10k        ~133 KB            163 B          1.6 KB
//	50k        ~700 KB            163 B          1.6 KB
//
// For one IP changed, ns/op also dropped (50k: 78 ms -> 23 ms). For 100 IPs it
// rose (50k: 79 ms -> 305 ms), only because of the test server's mutate cost
// described above; clientns/op stayed about the same (~11 ms at 50k).
func BenchmarkAddressSetUpdate(b *testing.B) {
	for _, size := range []int{1000, 10000, 50000} {
		for _, delta := range []int{1, 100} {
			b.Run(fmt.Sprintf("incremental/size-%d/delta-%d", size, delta), func(b *testing.B) {
				runAddressSetUpdateBenchmark(b, size, delta, func(as AddressSet, base, extra []string) error {
					if err := as.AddAddresses(extra); err != nil {
						return err
					}
					return as.DeleteAddresses(extra)
				})
			})
			b.Run(fmt.Sprintf("set/size-%d/delta-%d", size, delta), func(b *testing.B) {
				grown := []string(nil)
				runAddressSetUpdateBenchmark(b, size, delta, func(as AddressSet, base, extra []string) error {
					if grown == nil {
						grown = append(append([]string{}, base...), extra...)
					}
					if err := as.SetAddresses(grown); err != nil {
						return err
					}
					return as.SetAddresses(base)
				})
			})
		}
	}
}

func runAddressSetUpdateBenchmark(b *testing.B, size, delta int,
	update func(as AddressSet, base, extra []string) error) {
	b.Helper()
	if err := config.PrepareTestConfig(); err != nil {
		b.Fatalf("failed to prepare test config: %v", err)
	}
	config.IPv4Mode = true
	config.IPv6Mode = false
	// Production runs below V(5); at V(5) every op is formatted into the log
	// and that would dominate the timings.
	klogFlags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(klogFlags)
	if err := klogFlags.Set("v", "0"); err != nil {
		b.Fatalf("failed to set klog verbosity: %v", err)
	}

	nbClient, testCtx, err := libovsdbtest.NewNBTestHarness(libovsdbtest.TestSetup{}, nil)
	if err != nil {
		b.Fatalf("failed to start NB test harness: %v", err)
	}
	defer testCtx.Cleanup()
	recorder := &timingClient{RecordingClient: libovsdbtest.NewRecordingClient(nbClient)}

	base := buildBenchmarkIPs(size)
	extra := make([]string, delta)
	for i := range extra {
		extra[i] = fmt.Sprintf("192.168.%d.%d", i>>8, i&0xff)
	}

	factory := NewOvnAddressSetFactory(recorder, true, false)
	as, err := factory.NewAddressSet(getEgressServiceAddrSetDbIDs("bench", "bench-controller"), base)
	if err != nil {
		b.Fatalf("failed to create address set with %d addresses: %v", size, err)
	}
	recorder.Transactions = nil

	var txns, bytes int
	var clientTime time.Duration
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		recorder.inTransact = 0
		start := time.Now()
		if err := update(as, base, extra); err != nil {
			b.Fatalf("failed to update address set: %v", err)
		}
		clientTime += time.Since(start) - recorder.inTransact
		b.StopTimer()
		for _, txn := range recorder.Transactions {
			txns++
			raw, err := json.Marshal(txn)
			if err != nil {
				b.Fatalf("failed to marshal transaction ops: %v", err)
			}
			bytes += len(raw)
		}
		recorder.Transactions = recorder.Transactions[:0]
		b.StartTimer()
	}
	b.StopTimer()

	b.ReportMetric(float64(txns)/float64(b.N), "txns/op")
	b.ReportMetric(float64(bytes)/float64(txns), "txnbytes/txn")
	b.ReportMetric(float64(clientTime.Nanoseconds())/float64(b.N), "clientns/op")
}

// timingClient adds up the time spent inside Transact, so that the benchmark
// can separate ovnkube's own work from the test server's.
type timingClient struct {
	*libovsdbtest.RecordingClient
	inTransact time.Duration
}

func (c *timingClient) Transact(ctx context.Context, ops ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	start := time.Now()
	defer func() { c.inTransact += time.Since(start) }()
	return c.RecordingClient.Transact(ctx, ops...)
}
