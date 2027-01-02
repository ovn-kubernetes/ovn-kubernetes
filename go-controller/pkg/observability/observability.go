// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package observability

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	libovsdbclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	observabilityconfigv1alpha1 "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/crd/observabilityconfig/v1alpha1"
	libovsdbops "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/libovsdb/ops"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/nbdb"
)

// OVN SamplingApp IDs; must be < 255. Add new apps at the end.
const (
	DropSamplingID = iota + 1
	ACLNewTrafficSamplingID
	ACLEstTrafficSamplingID
)

// maxCollectorID is the OVN Sample_Collector row id limit (table column id).
const maxCollectorID = 255

const collectorFeaturesExternalID = "sample-features"

// maxSyncRetries bounds how many times the sampling sync is retried before giving up.
// Combined with retryInterval (default 1 minute) this allows roughly one hour to converge.
const maxSyncRetries = 60

// minConsecutiveNoOps is how many no-op passes in a row must confirm convergence before the
// retry loop stops: a write built from an older resolution can still land after the first
// no-op, and converged passes are cache-only, so the extra confirmation is cheap.
const minConsecutiveNoOps = 2

// collectorConfig holds the configuration for a collector.
// It is allowed to set different probabilities for every feature.
// collectorSetID is used to set up sampling via OVSDB.
type collectorConfig struct {
	collectorSetID int
	// probability in percent, 0 to 100
	featuresProbability map[libovsdbops.SampleFeature]int
}

// featureResolution captures, for a single feature, the collectors that apply cluster-wide
// (from configs with no Filter.Namespaces) and the per-namespace collectors (from
// namespace-scoped configs). Collector identity is a UUID; storing sets deduplicates
// automatically, since the same collector may be declared by several configs.
type featureResolution struct {
	cluster sets.Set[string]            // collectors applied to every namespace
	perNS   map[string]sets.Set[string] // namespace -> collectors applied only there
}

type Manager struct {
	nbClient libovsdbclient.Client
	// controllerName owns the ACLs this Manager may sample. Controllers without a Manager
	// create their ACLs unsampled on purpose, and would strip any Sample attached behind
	// their back.
	controllerName string
	// resolution is the published per-feature collector assignment for this node, rebuilt
	// on every applyConfigs/clearConfig. It is both what SamplingConfigForContext resolves
	// against and the basis for computing resync deltas. nil means nothing applies.
	resolution     map[libovsdbops.SampleFeature]*featureResolution
	collectorsLock sync.RWMutex
	// nbdb Collectors have probability. To allow different probabilities for different features,
	// multiple nbdb Collectors will be created, one per probability.
	// getCollectorKey() => collector.UUID
	dbCollectors map[string]string
	// A collector cannot be deleted while a Sample still references it, so deletion may need
	// retrying. getCollectorKey() => collector.SetID
	unusedCollectors map[string]int
	retryInterval    time.Duration
	// Only maxCollectorID collectors are allowed, each should have unique ID.
	// this set is tracking already assigned IDs.
	takenCollectorIDs sets.Set[int]

	// Retry state for the sampling sync. A single timer is armed at a time; retryLock guards
	// all of these fields. retryLock and collectorsLock are never held simultaneously.
	retryLock  sync.Mutex
	retryTimer *time.Timer
	retries    int
	// noOps counts consecutive no-op passes; see minConsecutiveNoOps.
	noOps   int
	stopped bool
	// retryWG tracks the armed pass, so shutdown can wait for a callback already running.
	retryWG sync.WaitGroup
	// generation counts resolution changes, so a retry reporting for a superseded resolution
	// can be discarded. Guarded by retryLock, keeping the two locks disjoint rather than nested.
	generation uint64
}

// NewManager returns a Manager governing the sampling of the ACLs owned by controllerName.
func NewManager(nbClient libovsdbclient.Client, controllerName string) *Manager {
	return &Manager{
		nbClient:          nbClient,
		controllerName:    controllerName,
		collectorsLock:    sync.RWMutex{},
		dbCollectors:      make(map[string]string),
		unusedCollectors:  make(map[string]int),
		retryInterval:     time.Minute,
		takenCollectorIDs: sets.New[int](),
	}
}

// SamplingConfigForContext returns the sampling config to use for an ACL in the given
// namespace and feature. All configs that apply are merged: both namespace-scoped
// configs (Filter.Namespaces containing namespace) and cluster-scoped configs (no
// Filter.Namespaces), so the ACL's Sample references every matching collector and
// each receives samples at its configured probability. Returns nil if no config
// applies for that context.
func (m *Manager) SamplingConfigForContext(namespace string, feature libovsdbops.SampleFeature) *libovsdbops.SamplingConfig {
	m.collectorsLock.RLock()
	defer m.collectorsLock.RUnlock()
	collectors := m.collectorsForLocked(namespace, feature)
	if len(collectors) == 0 {
		return nil
	}
	return libovsdbops.NewSamplingConfig(map[libovsdbops.SampleFeature][]string{feature: collectors})
}

// collectorsForLocked returns the collectors that apply to (namespace, feature): the feature's
// cluster-wide collectors (from configs with no Filter.Namespaces) merged with the collectors
// scoped to this namespace. Collector UUIDs land in the Sample.Collectors OVSDB set column, so
// storing them as sets deduplicates naturally; the result is sorted for a deterministic
// Sample.Collectors. Returns nil if nothing applies.
// Caller must hold m.collectorsLock (at least RLock).
func (m *Manager) collectorsForLocked(namespace string, feature libovsdbops.SampleFeature) []string {
	fr := m.resolution[feature]
	if fr == nil {
		return nil
	}
	merged := fr.cluster.Union(fr.perNS[namespace])
	if merged.Len() == 0 {
		return nil
	}
	return sets.List(merged)
}

// Init sets up sampling app IDs and loads existing collector state from the DB.
// It does not apply any ObservabilityConfig; config is applied when StartWatching
// receives an ObservabilityConfig that applies to this node.
func (m *Manager) Init() error {
	if err := m.setSamplingAppIDs(); err != nil {
		return err
	}
	m.collectorsLock.Lock()
	defer m.collectorsLock.Unlock()
	return m.retrieveDbCollectorsLocked()
}

// StartWatching watches ObservabilityConfig CRs and applies all that apply to this node.
// In details: configs whose Filter.NodeSelector matches the local node labels apply;
// configs with no Filter.NodeSelector always apply. nodeWatcher is required (non-nil): a change
// to the local node's labels re-triggers reconciliation so a NodeSelector that starts or stops
// matching is honored. If the local node cannot be resolved, reconciliation is requeued.
// Multiple configs can apply (e.g. one cluster-wide, one namespace-scoped); use SamplingConfigForContext
// when creating ACLs so the correct config is chosen per (namespace, feature). Call after Init().
//
// The k8s watching and reconcile loop live in configReconciler (config_reconciler.go); this
// Manager provides the apply/clear engine it drives. ACLs that already exist when a config
// changes are re-pointed by syncSamplingLocked, so no other controller has to take part.
func (m *Manager) StartWatching(informer ObservabilityConfigInformer, nodeWatcher NodeWatcher, nodeName string, stopChan <-chan struct{}) {
	if informer == nil {
		return
	}
	if nodeWatcher == nil || nodeWatcher.NodeInformer() == nil {
		klog.Errorf("Observability: cannot start ObservabilityConfig reconciler: node watcher/informer is nil")
		return
	}
	r := newConfigReconciler(m, informer, nodeWatcher, nodeName)
	if err := r.start(); err != nil {
		klog.Errorf("Observability: failed to start ObservabilityConfig reconciler: %v", err)
		return
	}
	// Tear everything down when the stop channel closes: the reconciler (event handler +
	// worker) and this Manager's stale-collector cleanup timer.
	go func() {
		<-stopChan
		r.stop()
		m.stopRetryTimer()
	}()
}

// clearConfig unpublishes the resolution, detaches sampling from every ACL and deletes the
// collectors. SamplingConfigForContext returns nil until configs are applied again.
// The detach error is returned so the reconciler retries an unfinished clear once the retry
// timer's budget expires. Stale-collector errors are not: a collector still referenced by
// another controller's Sample would requeue an already-deleted config forever.
func (m *Manager) clearConfig() error {
	m.collectorsLock.Lock()
	m.resolution = nil
	// Detach the Samples first: a referenced collector cannot be deleted.
	_, syncErr := m.syncSamplingLocked()
	// The resolution is nil by now, so every collector counts as unused.
	staleErr := m.refreshCollectorsSnapshotLocked()
	if staleErr == nil {
		staleErr = m.deleteStaleCollectorsLocked()
	}
	m.collectorsLock.Unlock()
	m.scheduleVerification(errors.Join(syncErr, staleErr))
	return syncErr
}

// addToResolution folds one config's resolved feature->collectors into res, routing collectors
// to the cluster-wide set (no namespaces) or to each listed namespace's set. Sets deduplicate
// collectors declared by several configs.
func addToResolution(res map[libovsdbops.SampleFeature]*featureResolution, namespaces []string, featureCollectors map[libovsdbops.SampleFeature][]string) {
	for feature, collectors := range featureCollectors {
		if len(collectors) == 0 {
			continue
		}
		fr := res[feature]
		if fr == nil {
			fr = &featureResolution{cluster: sets.New[string](), perNS: map[string]sets.Set[string]{}}
			res[feature] = fr
		}
		if len(namespaces) == 0 {
			fr.cluster.Insert(collectors...)
			continue
		}
		for _, ns := range namespaces {
			s := fr.perNS[ns]
			if s == nil {
				s = sets.New[string]()
				fr.perNS[ns] = s
			}
			s.Insert(collectors...)
		}
	}
}

func collectorConfigFromCR(cr *observabilityconfigv1alpha1.ObservabilityConfig) *collectorConfig {
	c := &collectorConfig{
		collectorSetID:      int(cr.Spec.CollectorID),
		featuresProbability: make(map[libovsdbops.SampleFeature]int),
	}
	for _, f := range cr.Spec.Features {
		sf := observabilityFeatureToSampleFeature(f.Feature)
		if sf != "" {
			c.featuresProbability[sf] = int(f.Probability)
		} else {
			klog.Warningf("Observability: unknown feature in %s: %s", cr.Name, f.Feature)
		}
	}
	return c
}

func observabilityFeatureToSampleFeature(f observabilityconfigv1alpha1.ObservabilityFeature) libovsdbops.SampleFeature {
	switch f {
	case observabilityconfigv1alpha1.NetworkPolicy:
		return libovsdbops.NetworkPolicySample
	case observabilityconfigv1alpha1.AdminNetworkPolicy:
		return libovsdbops.AdminNetworkPolicySample
	case observabilityconfigv1alpha1.EgressFirewall:
		return libovsdbops.EgressFirewallSample
	case observabilityconfigv1alpha1.UDNIsolation:
		return libovsdbops.UDNIsolationSample
	case observabilityconfigv1alpha1.MulticastIsolation:
		return libovsdbops.MulticastSample
	default:
		return ""
	}
}

// namespacedObservabilityFeatures are the only features that support Filter.Namespaces (per-namespace filtering).
var namespacedObservabilityFeatures = map[observabilityconfigv1alpha1.ObservabilityFeature]struct{}{
	observabilityconfigv1alpha1.NetworkPolicy:  {},
	observabilityconfigv1alpha1.EgressFirewall: {},
}

// validateObservabilityConfig returns an error if the CR fails validation (e.g. collectorID/set_id out of range or probability not 0..100).
// API server CRD validation should enforce these too; this is defense in depth.
func validateObservabilityConfig(cr *observabilityconfigv1alpha1.ObservabilityConfig) error {
	if cr.Spec.CollectorID < 1 || cr.Spec.CollectorID > math.MaxUint32 {
		return fmt.Errorf("ObservabilityConfig %s: collectorID (set_id) must be between 1 and %d, got %d", cr.Name, int64(math.MaxUint32), cr.Spec.CollectorID)
	}
	for _, f := range cr.Spec.Features {
		if f.Probability < 0 || f.Probability > 100 {
			return fmt.Errorf("ObservabilityConfig %s: feature %s probability must be 0..100, got %d", cr.Name, f.Feature, f.Probability)
		}
	}
	// Namespace filter only applies to namespaced features (NetworkPolicy, EgressFirewall). Reject if any feature is cluster-scoped.
	if cr.Spec.Filter != nil && len(cr.Spec.Filter.Namespaces) > 0 {
		for _, f := range cr.Spec.Features {
			if _, ok := namespacedObservabilityFeatures[f.Feature]; !ok {
				return fmt.Errorf("ObservabilityConfig %s: Filter.Namespaces can only be used with namespaced features (NetworkPolicy, EgressFirewall); feature %s is cluster-scoped", cr.Name, f.Feature)
			}
		}
	}
	return nil
}

// applyConfigs ensures collectors exist for every given config and publishes the resolved set.
// Retrieval, selection and cleanup all happen under one hold of collectorsLock, so a
// concurrent cleanup cannot delete a collector between retrieval and reuse.
//
// One bad config does not abort the others. Invalid ones are skipped with a warning rather
// than failing the reconcile, since only a user edit can fix them; transient failures are
// returned so the reconcile requeues with backoff, with the collectors that resolved still
// published.
func (m *Manager) applyConfigs(configs []*observabilityconfigv1alpha1.ObservabilityConfig) error {
	m.collectorsLock.Lock()

	// Retrieve current active collectors to rebuild the unused list. A failure here is
	// retriable and leaves the previously published set untouched.
	if err := m.retrieveDbCollectorsLocked(); err != nil {
		m.collectorsLock.Unlock()
		return err
	}

	var applyErrs []error
	newResolution := make(map[libovsdbops.SampleFeature]*featureResolution)
	for _, cr := range configs {
		if err := validateObservabilityConfig(cr); err != nil {
			// Non-convergent: skip and log, but don't fail the reconcile.
			klog.Warningf("Observability: skipping invalid ObservabilityConfig %s: %v", cr.Name, err)
			continue
		}
		conf := collectorConfigFromCR(cr)
		featureCollectors, err := m.addCollectorLocked(conf)
		if err != nil {
			// Transient: collect so the reconcile requeues. The resolved collectors are
			// still published below, or syncSamplingLocked would detach their samples and
			// the cleanup sweep delete them.
			applyErrs = append(applyErrs, fmt.Errorf("ObservabilityConfig %s: %w", cr.Name, err))
		}
		var namespaces []string
		if cr.Spec.Filter != nil {
			namespaces = cr.Spec.Filter.Namespaces
		}
		addToResolution(newResolution, namespaces, featureCollectors)
	}
	// Publish atomically, so readers never see a partially applied state and anything built
	// from here on picks up the new collectors.
	m.resolution = newResolution
	// Re-point the ACLs built before the change, before cleanup: a referenced collector cannot
	// be deleted.
	_, syncErr := m.syncSamplingLocked()
	staleErr := m.deleteStaleCollectorsLocked()
	m.collectorsLock.Unlock()

	m.scheduleVerification(errors.Join(syncErr, staleErr))
	// syncErr is also returned so the reconciler requeues it with backoff. staleErr is not: a
	// collector that cannot be deleted yet is expected, and the timer covers it.
	return errors.Join(append(applyErrs, syncErr)...)
}

// retrieveDbCollectorsLocked rebuilds the collector snapshot, marking every observability-owned
// collector unused until the caller claims the active ones. All three maps are rebuilt from
// scratch, so a failed retrieval leaves them consistently empty rather than mismatched.
// Caller must hold m.collectorsLock.
func (m *Manager) retrieveDbCollectorsLocked() error {
	clear(m.dbCollectors)
	clear(m.unusedCollectors)
	m.takenCollectorIDs.Clear()
	collectors, err := libovsdbops.ListSampleCollectors(m.nbClient)
	if err != nil {
		return fmt.Errorf("error getting sample collectors: %w", err)
	}
	for _, collector := range collectors {
		// Sample_Collector.id is a table-wide index and collectors are created by index lookup,
		// so reusing another component's id would overwrite its row. Reserve every id, but only
		// track our own rows for reuse and cleanup.
		m.takenCollectorIDs.Insert(collector.ID)
		if _, owned := collector.ExternalIDs[collectorFeaturesExternalID]; !owned {
			continue
		}
		collectorKey := getCollectorKey(collector.SetID, collector.Probability)
		m.dbCollectors[collectorKey] = collector.UUID
		// all collectors are unused, until we update existing configs
		m.unusedCollectors[collectorKey] = collector.ID
	}
	return nil
}

// refreshCollectorsSnapshotLocked rebuilds the snapshot and re-claims the collectors the
// resolution still refers to. applyConfigs claims them while walking the configs; the retry
// path has none to walk, and without this would delete the collectors currently in use.
// Caller must hold m.collectorsLock.
func (m *Manager) refreshCollectorsSnapshotLocked() error {
	if err := m.retrieveDbCollectorsLocked(); err != nil {
		return err
	}
	active := sets.New[string]()
	for _, fr := range m.resolution {
		active = active.Union(fr.cluster)
		for _, nsCollectors := range fr.perNS {
			active = active.Union(nsCollectors)
		}
	}
	for collectorKey, collectorUUID := range m.dbCollectors {
		if active.Has(collectorUUID) {
			delete(m.unusedCollectors, collectorKey)
		}
	}
	return nil
}

// currentGeneration must be read before a retry pass starts: a resolution published while it
// runs makes its result say nothing about the current state.
func (m *Manager) currentGeneration() uint64 {
	m.retryLock.Lock()
	defer m.retryLock.Unlock()
	return m.generation
}

// scheduleVerification is called on every resolution change, advancing the generation and
// always arming a pass. A pass is needed even when the sync found nothing to do: a controller
// resolves the config while assembling its ops and transacts afterwards, so a write in flight
// during the change lands with the old collectors, invisible to that sync. Nothing else
// repairs it, as the informers run with resyncInterval 0.
// Must be called without holding collectorsLock.
func (m *Manager) scheduleVerification(err error) {
	m.retryLock.Lock()
	defer m.retryLock.Unlock()
	m.generation++
	// A new resolution gets a fresh budget, or a run of changes would exhaust it.
	m.retries = 0
	m.noOps = 0
	m.armRetryLocked(true, err)
}

// scheduleRetry records the outcome of the pass that ran for generation gen, arming another
// while the pass keeps changing something, and stopping only once minConsecutiveNoOps passes
// in a row find nothing to do. A superseded result is discarded: a config change may have
// landed while the pass ran, and acting on the older result would cancel the verification
// it armed.
// Must be called without holding collectorsLock.
func (m *Manager) scheduleRetry(gen uint64, rearm bool, err error) {
	m.retryLock.Lock()
	defer m.retryLock.Unlock()
	if gen != m.generation {
		klog.V(5).Infof("Observability: discarding sampling sync result from generation %d, current is %d",
			gen, m.generation)
		return
	}
	if rearm || err != nil {
		m.noOps = 0
	} else {
		m.noOps++
		if m.noOps < minConsecutiveNoOps {
			rearm = true
		}
	}
	m.armRetryLocked(rearm, err)
}

// stopTimerLocked cancels a pending timer. Stop reporting true means the callback never runs,
// so its slot must be released here. Caller must hold retryLock.
func (m *Manager) stopTimerLocked() {
	if m.retryTimer == nil {
		return
	}
	if m.retryTimer.Stop() {
		m.retryWG.Done()
	}
	m.retryTimer = nil
}

// armRetryLocked (re)arms at most one retry timer. Caller must hold retryLock.
func (m *Manager) armRetryLocked(rearm bool, err error) {
	// Only one pending retry timer at a time.
	m.stopTimerLocked()
	if err == nil && !rearm {
		if m.retries > 0 {
			klog.Infof("Observability: sampling sync converged after %d retries", m.retries)
		}
		m.retries = 0
		return
	}
	m.retries++
	// allow retries for ~1 hour, hopefully enough for all controllers to settle
	if m.retries > maxSyncRetries {
		m.retries = 0
		if err != nil {
			klog.Errorf("Observability: giving up on sampling sync after %d retries, last error: %v", maxSyncRetries, err)
		} else {
			klog.Errorf("Observability: sampling sync still not converged after %d retries, giving up; "+
				"some ACLs may reference stale collectors until their object is reconciled again", maxSyncRetries)
		}
		return
	}
	if m.stopped {
		return
	}
	m.retryWG.Add(1)
	// Bind the generation at arm time: reading it in the callback instead would let a
	// delayed callback mistake a newer generation for its own and cancel that pass.
	gen := m.generation
	m.retryTimer = time.AfterFunc(m.retryInterval, func() { m.runScheduledRetry(gen) })
}

// runScheduledRetry is the timer callback, releasing the slot stopRetryTimer waits on.
// retrySync may also be called directly, so the accounting cannot live there.
func (m *Manager) runScheduledRetry(gen uint64) {
	defer m.retryWG.Done()
	m.retrySync(gen)
}

// retrySync runs one sampling sync plus cleanup pass and reschedules on its outcome. The
// snapshot is refreshed first, since the pass that armed this retry may have failed to.
func (m *Manager) retrySync(gen uint64) {
	m.collectorsLock.Lock()
	changed, syncErr := m.syncSamplingLocked()
	staleErr := m.refreshCollectorsSnapshotLocked()
	if staleErr == nil {
		staleErr = m.deleteStaleCollectorsLocked()
	}
	m.collectorsLock.Unlock()
	m.scheduleRetry(gen, changed, errors.Join(syncErr, staleErr))
}

// stopRetryTimer cancels any pending retry and waits for a callback already running, which
// Timer.Stop does not do: callers tear the nbClient down right afterwards. The wait is outside
// both locks, since retrySync takes them.
func (m *Manager) stopRetryTimer() {
	m.retryLock.Lock()
	m.stopped = true
	m.stopTimerLocked()
	m.retryLock.Unlock()
	m.retryWG.Wait()
}

// syncSamplingLocked re-points every sampled ACL at the collectors the resolution gives it,
// reporting whether it changed anything. Only SampleNew/SampleEst are written, so no owning
// controller is involved and no Kubernetes object is re-reconciled. The ACL's external IDs
// carry its feature and namespace, so even ACLs with no Kubernetes object behind them (node
// management-port, UDN open ports) are covered.
//
// It is a full pass over the ACL table, hence driven only by config changes and their retries.
// Listing and comparison come from the libovsdb cache and only differing ACLs reach the
// transaction, so a converged pass does no round-trip.
// Caller must hold m.collectorsLock for writing.
func (m *Manager) syncSamplingLocked() (bool, error) {
	acls, err := libovsdbops.FindACLsWithPredicate(m.nbClient, m.isSampledACL)
	if err != nil {
		return false, fmt.Errorf("error listing sampled ACLs: %w", err)
	}
	samples, err := libovsdbops.ListSamples(m.nbClient)
	if err != nil {
		return false, fmt.Errorf("error listing samples: %w", err)
	}
	samplesByUUID := make(map[string]*nbdb.Sample, len(samples))
	for _, sample := range samples {
		samplesByUUID[sample.UUID] = sample
	}

	var updates []libovsdbops.ACLSampling
	for _, acl := range acls {
		feature := libovsdbops.GetACLSampleFeature(acl)
		collectors := m.collectorsForLocked(libovsdbops.GetACLSampleNamespace(acl), feature)
		if aclSamplingUpToDate(acl, collectors, samplesByUUID) {
			continue
		}
		updates = append(updates, libovsdbops.ACLSampling{ACL: acl, Collectors: collectors})
	}
	if len(updates) == 0 {
		return false, nil
	}

	ops, err := libovsdbops.UpdateACLsSamplingOps(m.nbClient, nil, updates...)
	if err != nil {
		return true, fmt.Errorf("error building sampling update ops for %d ACLs: %w", len(updates), err)
	}
	if _, err := libovsdbops.TransactAndCheck(m.nbClient, ops); err != nil {
		return true, fmt.Errorf("error updating sampling on %d ACLs: %w", len(updates), err)
	}
	klog.V(5).Infof("Observability: updated sampling on %d ACLs", len(updates))
	return true, nil
}

// isSampledACL reports whether an ACL belongs to a sampled feature and to the controller this
// Manager governs. EgressFirewall and ANP/BANP stamp that controller on their ACLs too, UDN
// namespaces included.
func (m *Manager) isSampledACL(acl *nbdb.ACL) bool {
	if acl.ExternalIDs[libovsdbops.OwnerControllerKey.String()] != m.controllerName {
		return false
	}
	return libovsdbops.GetACLSampleFeature(acl) != ""
}

// aclSamplingUpToDate reports whether the ACL already references exactly these collectors; an
// empty slice means it must not be sampled at all.
func aclSamplingUpToDate(acl *nbdb.ACL, collectors []string, samplesByUUID map[string]*nbdb.Sample) bool {
	if len(collectors) == 0 {
		return acl.SampleNew == nil && acl.SampleEst == nil
	}
	if acl.SampleNew == nil || acl.SampleEst == nil || *acl.SampleNew != *acl.SampleEst {
		return false
	}
	sample, found := samplesByUUID[*acl.SampleNew]
	if !found {
		return false
	}
	// The sample ID covers the ACL's match and action, so either changing needs a new Sample.
	if sample.Metadata != int(libovsdbops.GetACLSampleID(acl)) {
		return false
	}
	// Collectors is an OVSDB set, so order carries no meaning.
	return sets.New(sample.Collectors...).Equal(sets.New(collectors...))
}

// deleteStaleCollectorsLocked deletes every collector currently marked unused, continuing
// past individual failures and returning them all joined. Caller must hold m.collectorsLock.
func (m *Manager) deleteStaleCollectorsLocked() error {
	var errs []error
	for collectorKey, collectorSetID := range m.unusedCollectors {
		collectorUUID := m.dbCollectors[collectorKey]
		err := libovsdbops.DeleteSampleCollector(m.nbClient, &nbdb.SampleCollector{
			UUID: collectorUUID,
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("collector with ID=%d: %w", collectorSetID, err))
			continue
		}
		delete(m.unusedCollectors, collectorKey)
		delete(m.dbCollectors, collectorKey)
		delete(m.takenCollectorIDs, collectorSetID)
	}
	return errors.Join(errs...)
}

// Cleanup must be called when observability is no longer needed.
// It will return an error if some samples still exist in the db.
// This is expected, and Cleanup may be retried on the next restart.
func Cleanup(nbClient libovsdbclient.Client) error {
	// Do the opposite of init
	err := libovsdbops.DeleteSamplingAppsWithPredicate(nbClient, func(_ *nbdb.SamplingApp) bool {
		return true
	})
	if err != nil {
		return fmt.Errorf("error deleting sampling apps: %w", err)
	}

	err = libovsdbops.DeleteSampleCollectorWithPredicate(nbClient, func(_ *nbdb.SampleCollector) bool {
		return true
	})
	if err != nil {
		return fmt.Errorf("error deleting sample collectors: %w", err)
	}
	return nil
}

func (m *Manager) setSamplingAppIDs() error {
	var ops []ovsdb.Operation
	var err error
	for _, appConfig := range []struct {
		id      int
		appType nbdb.SamplingAppType
	}{
		{
			id:      DropSamplingID,
			appType: nbdb.SamplingAppTypeDrop,
		},
		{
			id:      ACLNewTrafficSamplingID,
			appType: nbdb.SamplingAppTypeACLNew,
		},
		{
			id:      ACLEstTrafficSamplingID,
			appType: nbdb.SamplingAppTypeACLEst,
		},
	} {
		samplingApp := &nbdb.SamplingApp{
			ID:   appConfig.id,
			Type: appConfig.appType,
		}
		ops, err = libovsdbops.CreateOrUpdateSamplingAppsOps(m.nbClient, ops, samplingApp)
		if err != nil {
			return fmt.Errorf("error creating or updating sampling app %s: %w", appConfig.appType, err)
		}
	}
	_, err = libovsdbops.TransactAndCheck(m.nbClient, ops)
	return err
}

func groupByProbability(c *collectorConfig) map[int][]libovsdbops.SampleFeature {
	probabilities := make(map[int][]libovsdbops.SampleFeature)
	for feature, percentProbability := range c.featuresProbability {
		probability := percentToProbability(percentProbability)
		probabilities[probability] = append(probabilities[probability], feature)
	}
	return probabilities
}

func getCollectorKey(collectorID int, probability int) string {
	return fmt.Sprintf("%d-%d", collectorID, probability)
}

func (m *Manager) getFreeCollectorID() (int, error) {
	for i := 1; i <= maxCollectorID; i++ {
		if !m.takenCollectorIDs.Has(i) {
			return i, nil
		}
	}
	return 0, fmt.Errorf("no free collector IDs")
}

// addCollectorLocked ensures collectors exist in the DB for the config and returns feature->collector UUIDs.
// A failed write of one collector does not abort the remaining ones: the error is collected
// and returned so the reconcile requeues, while the collectors that did resolve are still
// published. A failed feature-list update of an existing collector keeps that collector in
// the result: the row is still usable, and excluding it would detach working samples.
// Caller must hold m.collectorsLock.
func (m *Manager) addCollectorLocked(conf *collectorConfig) (map[libovsdbops.SampleFeature][]string, error) {
	sampleFeaturesConfig := make(map[libovsdbops.SampleFeature][]string)
	probabilityConfig := groupByProbability(conf)
	var metadataErrs []error
	var allocErrs []error

	for probability, features := range probabilityConfig {
		collectorKey := getCollectorKey(conf.collectorSetID, probability)
		var collectorUUID string
		var ok bool
		// ensure predictable externalID
		slices.Sort(features)
		collectorFeatures := strings.Join(features, ",")
		if collectorUUID, ok = m.dbCollectors[collectorKey]; !ok {
			collectorID, err := m.getFreeCollectorID()
			if err != nil {
				allocErrs = append(allocErrs, fmt.Errorf("collector setID=%d probability=%d: %w",
					conf.collectorSetID, probability, err))
				continue
			}
			collector := &nbdb.SampleCollector{
				ID:          collectorID,
				SetID:       conf.collectorSetID,
				Probability: probability,
				ExternalIDs: map[string]string{
					collectorFeaturesExternalID: collectorFeatures,
				},
			}
			err = libovsdbops.CreateOrUpdateSampleCollector(m.nbClient, collector)
			if err != nil {
				allocErrs = append(allocErrs, fmt.Errorf("collector setID=%d probability=%d: %w",
					conf.collectorSetID, probability, err))
				continue
			}
			collectorUUID = collector.UUID
			m.dbCollectors[collectorKey] = collectorUUID
			m.takenCollectorIDs.Insert(collectorID)
		} else {
			// The collector already exists, so it is used regardless of what follows: mark it
			// used up front. Otherwise a later failure (e.g. the metadata update below) would
			// leave it flagged unused and the stale-cleanup sweep at the end of applyConfigs
			// would delete a collector we still want (only to recreate it on the next retry).
			delete(m.unusedCollectors, collectorKey)
			// update collector's features
			collector := &nbdb.SampleCollector{
				UUID: collectorUUID,
				ExternalIDs: map[string]string{
					collectorFeaturesExternalID: collectorFeatures,
				},
			}
			if err := libovsdbops.UpdateSampleCollectorExternalIDs(m.nbClient, collector); err != nil {
				// Only the feature-list annotation is stale, the row is still usable: keep
				// it in the result and let the reconcile retry the update.
				metadataErrs = append(metadataErrs, fmt.Errorf("collector setID=%d probability=%d: %w",
					conf.collectorSetID, probability, err))
			}
		}
		for _, feature := range features {
			sampleFeaturesConfig[feature] = append(sampleFeaturesConfig[feature], collectorUUID)
		}
	}
	return sampleFeaturesConfig, errors.Join(append(allocErrs, metadataErrs...)...)
}

func percentToProbability(percent int) int {
	return 65535 * percent / 100
}
