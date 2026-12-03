// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package persistentips

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	ipamclaimsapi "github.com/k8snetworkplumbingwg/ipamclaims/pkg/crd/ipamclaims/v1alpha1"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	ipam "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/ip"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/allocator/mac"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/kube"
	ovnktypes "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/types"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	ipamclaimslister "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/ipamclaims/v1alpha1/apis/listers/ipamclaims/v1alpha1"
)

var (
	ErrIgnoredIPAMClaim                   = errors.New("ignored IPAMClaim: it belongs to other network")
	ErrPersistentIPsNotAvailableOnNetwork = errors.New("ipam claims not supported on this network")
)

type IPReleaser interface {
	ReleaseIPs(name, owner string, ips []*net.IPNet) error
}

type IPAllocator interface {
	AllocateIPs(name, owner string, ips []*net.IPNet) error
}

// IPAMClaimOwner identifies a reservation that survives the pod using it.
func IPAMClaimOwner(claim *ipamclaimsapi.IPAMClaim) string {
	return "ipamclaim/" + string(claim.UID)
}

type PersistentAllocations interface {
	FindIPAMClaim(claimName string, podNamespace string) (*ipamclaimsapi.IPAMClaim, error)

	Reconcile(ctx context.Context, oldIPAMClaim *ipamclaimsapi.IPAMClaim, newIPAMClaim *ipamclaimsapi.IPAMClaim, ipReleaser IPReleaser) error

	UpdateIPAMClaimStatus(ipamClaim *ipamclaimsapi.IPAMClaim, podAnnotation *util.PodAnnotation, podName string, allocationErr error) *ipamclaimsapi.IPAMClaim
}

// IPAMClaimReconciler acts on IPAMClaim events handed off by the cluster network
// controller and allocates or releases IPs for IPAMClaims.
type IPAMClaimReconciler struct {
	kube kube.InterfaceOVN

	// netInfo is used to filter relevant IPAMClaim events when syncing
	// i.e. each NetworkController has a PersistentIPs.IPAMClaimReconciler, which syncs
	// and deletes IPAM claims for a *single* network
	// we need this to know if the network supports IPAM
	netInfo util.NetInfo

	lister ipamclaimslister.IPAMClaimLister
}

// NewIPAMClaimReconciler builds a new PersistentIPsAllocator
func NewIPAMClaimReconciler(kube kube.InterfaceOVN, netConfig util.NetInfo, lister ipamclaimslister.IPAMClaimLister) *IPAMClaimReconciler {
	pipsAllocator := &IPAMClaimReconciler{
		kube:    kube,
		netInfo: netConfig,
		lister:  lister,
	}
	return pipsAllocator
}

// Reconcile updates an IPAMClaim with the IP addresses allocated to the pod's
// interface
func (icr *IPAMClaimReconciler) Reconcile(
	ctx context.Context,
	oldIPAMClaim *ipamclaimsapi.IPAMClaim,
	newIPAMClaim *ipamclaimsapi.IPAMClaim,
	ipReleaser IPReleaser,
) error {
	var ipamClaim *ipamclaimsapi.IPAMClaim
	if oldIPAMClaim != nil {
		ipamClaim = oldIPAMClaim
	}
	if newIPAMClaim != nil {
		ipamClaim = newIPAMClaim
	}

	if ipamClaim == nil {
		return nil
	}

	if newIPAMClaim == nil {
		if err := icr.releaseIPs(oldIPAMClaim, ipReleaser); err != nil {
			return fmt.Errorf("error releasing IPs %q from IPAM claim: %w", oldIPAMClaim.Status.IPs, err)
		}
		return nil
	}

	mustUpdateIPAMClaim := (oldIPAMClaim == nil ||
		len(oldIPAMClaim.Status.IPs) == 0) &&
		newIPAMClaim != nil

	if mustUpdateIPAMClaim {
		if err := icr.kube.UpdateIPAMClaimIPs(ctx, newIPAMClaim); err != nil {
			return fmt.Errorf(
				"failed to update the allocation %q with allocations %q: %w",
				newIPAMClaim.Name,
				newIPAMClaim.Status.IPs,
				err,
			)
		}
		return nil
	}

	var originalIPs []string
	if len(oldIPAMClaim.Status.IPs) > 0 {
		originalIPs = oldIPAMClaim.Status.IPs
	}

	var newIPs []string
	if len(newIPAMClaim.Status.IPs) > 0 {
		newIPs = newIPAMClaim.Status.IPs
	}

	areClaimsEqual := cmp.Equal(
		originalIPs,
		newIPs,
		cmpopts.SortSlices(func(a, b string) bool { return a < b }),
	)

	if !areClaimsEqual {
		ipamClaimKey := fmt.Sprintf("%s/%s", ipamClaim.Namespace, ipamClaim.Name)
		return fmt.Errorf(
			"failed to update IPAMClaim %q - overwriting existing IPs %q with newer IPs %q",
			ipamClaimKey,
			originalIPs,
			newIPs,
		)
	}

	return nil
}

// FindIPAMClaim returns the IPAMClaim named claimName, provided it belongs to
// the network this reconciler acts upon. It returns
// ErrPersistentIPsNotAvailableOnNetwork if the network does not honor
// IPAMClaims, and ErrIgnoredIPAMClaim if the claim belongs to another network.
//
// podNamespace must be the namespace of the pod referencing the claim, never a
// namespace taken from the pod's network selection elements: those are
// attacker-controlled and would let a pod claim the persistent IPs of a
// workload in another namespace.
func (icr *IPAMClaimReconciler) FindIPAMClaim(claimName string, podNamespace string) (*ipamclaimsapi.IPAMClaim, error) {
	if icr.lister == nil ||
		!util.DoesNetworkRequireIPAM(icr.netInfo) ||
		icr.netInfo.TopologyType() == ovnktypes.Layer3Topology ||
		claimName == "" {
		return nil, ErrPersistentIPsNotAvailableOnNetwork
	}
	claim, err := icr.lister.IPAMClaims(podNamespace).Get(claimName)
	if err != nil {
		return nil, fmt.Errorf("failed to get IPAMClaim %q: %w", claimName, err)
	}
	if claim.Spec.Network != icr.netInfo.GetNetworkName() {
		klog.Errorf(
			"IPAMClaim %s/%s belongs to network %q but was referenced on network %q",
			claim.Namespace,
			claim.Name,
			claim.Spec.Network,
			icr.netInfo.GetNetworkName(),
		)
		// avoid leaking the network names, this error may surface as a pod
		// event, which is visible to non-admins.
		return nil, fmt.Errorf("IPAMClaim %s/%s: %w", claim.Namespace, claim.Name, ErrIgnoredIPAMClaim)
	}
	return claim, nil
}

// Sync initializes the IPs allocator with the IPAMClaims already existing on
// the cluster. Replaying a claim's own reservations succeeds; conflicts with
// another owner are returned to the caller.
func (icr *IPAMClaimReconciler) Sync(objs []interface{}, ipAllocator IPAllocator) error {
	for _, obj := range objs {
		ipamClaim, ok := obj.(*ipamclaimsapi.IPAMClaim)
		if !ok {
			klog.Errorf("Could not cast %T object to *ipamclaimsapi.IPAMClaim", obj)
			continue
		}
		if ipamClaim.Spec.Network != icr.netInfo.GetNetworkName() {
			klog.V(5).Infof(
				"Ignoring IPAMClaim for network %q in controller: %s",
				ipamClaim.Spec.Network,
				icr.netInfo.GetNetworkName(),
			)
			continue
		}
		ipnets, err := util.ParseIPNets(ipamClaim.Status.IPs)
		if err != nil {
			return fmt.Errorf("failed at parsing IP when allocating persistent IPs: %w", err)
		}

		if len(ipnets) != 0 {
			if err := ipAllocator.AllocateIPs(icr.netInfo.GetNetworkName(), IPAMClaimOwner(ipamClaim), ipnets); err != nil &&
				(!ipam.IsErrAllocated(err) || errors.Is(err, ipam.ErrAllocatedByOther)) {
				return fmt.Errorf("failed syncing persistent ips: %w", err)
			}
		}
	}
	return nil
}

func (icr *IPAMClaimReconciler) releaseIPs(ipamClaim *ipamclaimsapi.IPAMClaim, ipReleaser IPReleaser) error {
	if ipamClaim.Spec.Network != icr.netInfo.GetNetworkName() {
		return ErrIgnoredIPAMClaim
	}
	ips, err := util.ParseIPNets(ipamClaim.Status.IPs)
	if err != nil {
		klog.Errorf(
			"Failed parsing ipnets while trying to release persistent IPs %q: %v",
			ipamClaim.Status.IPs,
			err,
		)
		return nil
	}
	if err := ipReleaser.ReleaseIPs(icr.netInfo.GetNetworkName(), IPAMClaimOwner(ipamClaim), ips); err != nil {
		return fmt.Errorf("failed releasing persistent IPs: %v", err)
	}
	klog.V(5).Infof("Released IPs: %+v", ips)
	return nil
}

// UpdateIPAMClaimStatus updates the IPAM claim status.
// This method handles status updates and error logging internally.
func (icr *IPAMClaimReconciler) UpdateIPAMClaimStatus(
	ipamClaim *ipamclaimsapi.IPAMClaim,
	podAnnotation *util.PodAnnotation,
	podName string,
	allocationErr error,
) *ipamclaimsapi.IPAMClaim {
	updatedClaim := ipamClaim.DeepCopy()
	updatedClaim.Status.OwnerPod = &ipamclaimsapi.OwnerPod{Name: podName}
	if allocationErr != nil {
		updateIPAMClaimAllocationErrorStatus(updatedClaim, allocationErr)
	} else {
		updateIPAMClaimAllocationSuccessStatus(updatedClaim, podAnnotation)
	}
	return updatedClaim
}

func updateIPAMClaimAllocationSuccessStatus(
	updatedClaim *ipamclaimsapi.IPAMClaim,
	podAnnotation *util.PodAnnotation,
) {
	if podAnnotation != nil && len(podAnnotation.IPs) > 0 {
		updatedClaim.Status.IPs = util.StringSlice(podAnnotation.IPs)
	}

	setIPClaimIPsAllocatedStatusCondition(updatedClaim, metav1.ConditionTrue, "SuccessfulAllocation", "IP addresses successfully allocated")
}

func updateIPAMClaimAllocationErrorStatus(
	updatedClaim *ipamclaimsapi.IPAMClaim,
	allocationErr error,
) {
	updatedClaim.Status.IPs = []string{}
	var reason string

	if ipam.IsErrFull(allocationErr) {
		reason = "SubnetExhausted"
	} else if ipam.IsErrAllocated(allocationErr) {
		reason = "IPAddressConflict"
	} else if errors.Is(allocationErr, mac.ErrReserveMACConflict) {
		reason = "MACAddressConflict"
	} else {
		reason = "InternalError"
	}

	setIPClaimIPsAllocatedStatusCondition(updatedClaim, metav1.ConditionFalse, reason, allocationErr.Error())
}

func setIPClaimIPsAllocatedStatusCondition(updatedClaim *ipamclaimsapi.IPAMClaim, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&updatedClaim.Status.Conditions, metav1.Condition{
		Type:               "IPsAllocated",
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: updatedClaim.Generation,
		LastTransitionTime: metav1.Now(),
	})
}
