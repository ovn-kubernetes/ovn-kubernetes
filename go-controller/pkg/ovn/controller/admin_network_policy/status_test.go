// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package adminnetworkpolicy

import (
	"context"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	anpapi "sigs.k8s.io/network-policy-api/apis/v1alpha1"

	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/config"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/factory"
	addressset "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/ovn/address_set"
	libovsdbtest "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/testing/libovsdb"
	"github.com/ovn-kubernetes/ovn-kubernetes/go-controller/pkg/util"
	anpfake "github.com/ovn-kubernetes/ovn-kubernetes/go-controller/thirdparty/crd/network-policy-api/v1alpha1/apis/clientset/versioned/fake"
)

var alwaysReady = func() bool { return true }

var initialANP = anpapi.AdminNetworkPolicy{
	ObjectMeta: metav1.ObjectMeta{
		Name: "harry-potter",
	},
	Spec: anpapi.AdminNetworkPolicySpec{
		Subject:  anpapi.AdminNetworkPolicySubject{},
		Priority: 20,
		Ingress:  []anpapi.AdminNetworkPolicyIngressRule{},
		Egress:   []anpapi.AdminNetworkPolicyEgressRule{},
	},
}

var initialBANP = anpapi.BaselineAdminNetworkPolicy{
	ObjectMeta: metav1.ObjectMeta{
		Name: "jon-snow",
	},
	Spec: anpapi.BaselineAdminNetworkPolicySpec{
		Subject: anpapi.AdminNetworkPolicySubject{},
		Ingress: []anpapi.BaselineAdminNetworkPolicyIngressRule{},
		Egress:  []anpapi.BaselineAdminNetworkPolicyEgressRule{},
	},
}

func newANPController(initANPs anpapi.AdminNetworkPolicyList, initBANPs anpapi.BaselineAdminNetworkPolicyList) (*Controller, error) {
	return newANPControllerWithDBSetup(libovsdbtest.TestSetup{}, initANPs, initBANPs)
}

func newANPControllerWithDBSetup(dbSetup libovsdbtest.TestSetup, initANPs anpapi.AdminNetworkPolicyList, initBANPs anpapi.BaselineAdminNetworkPolicyList) (*Controller, error) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	gomega.Expect(config.PrepareTestConfig()).To(gomega.Succeed())
	config.OVNKubernetesFeature.EnableAdminNetworkPolicy = true
	nbClient, _, err := libovsdbtest.NewNBTestHarness(dbSetup, nil)
	if err != nil {
		return nil, err
	}
	fakeClient := &util.OVNClientset{
		KubeClient: fake.NewSimpleClientset(),
		ANPClient: anpfake.NewSimpleClientset(
			&initANPs,
			&initBANPs,
		),
	}
	watcher, err := factory.NewOVNKubeControllerWatchFactory(fakeClient.GetOVNKubeControllerClientset(), "test-node")
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	err = watcher.Start()
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	addressSetFactory := addressset.NewOvnAddressSetFactory(nbClient, config.IPv4Mode, config.IPv6Mode)
	recorder := record.NewFakeRecorder(10)
	controller, err := NewController(
		"default-network-controller",
		nbClient,
		fakeClient.ANPClient,
		watcher.ANPInformer(),
		watcher.BANPInformer(),
		watcher.NamespaceCoreInformer(),
		watcher.PodCoreInformer(),
		watcher.NodeCoreInformer(),
		addressSetFactory,
		"targaryen",
		recorder,
		nil,
	)
	gomega.Expect(err).ToNot(gomega.HaveOccurred())

	controller.anpCacheSynced = alwaysReady
	controller.banpCacheSynced = alwaysReady
	controller.anpNamespaceSynced = alwaysReady
	controller.anpPodSynced = alwaysReady
	return controller, nil
}

func TestDoesStatusNeedAnUpdate(t *testing.T) {
	tests := []struct {
		name              string
		existingCondition *metav1.Condition
		newCondition      metav1.Condition
		expectedResult    bool
	}{
		{
			name:              "nil existing condition should need update",
			existingCondition: nil,
			newCondition: metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionTrue,
				Reason:  "SetupSucceeded",
				Message: "success",
			},
			expectedResult: true,
		},
		{
			name: "same status, reason, message should not need update",
			existingCondition: &metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionTrue,
				Reason:  "SetupSucceeded",
				Message: "success",
			},
			newCondition: metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionTrue,
				Reason:  "SetupSucceeded",
				Message: "success",
			},
			expectedResult: false,
		},
		{
			name: "different status should need update",
			existingCondition: &metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionFalse,
				Reason:  "SetupFailed",
				Message: "error",
			},
			newCondition: metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionTrue,
				Reason:  "SetupSucceeded",
				Message: "success",
			},
			expectedResult: true,
		},
		{
			name: "different reason should need update",
			existingCondition: &metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionTrue,
				Reason:  "OldReason",
				Message: "success",
			},
			newCondition: metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionTrue,
				Reason:  "NewReason",
				Message: "success",
			},
			expectedResult: true,
		},
		{
			name: "different message should need update",
			existingCondition: &metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionTrue,
				Reason:  "SetupSucceeded",
				Message: "old message",
			},
			newCondition: metav1.Condition{
				Type:    "Ready-In-Zone-test",
				Status:  metav1.ConditionTrue,
				Reason:  "SetupSucceeded",
				Message: "new message",
			},
			expectedResult: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := doesStatusNeedAnUpdate(tt.existingCondition, tt.newCondition)
			if result != tt.expectedResult {
				t.Errorf("doesStatusNeedAnUpdate() = %v, want %v", result, tt.expectedResult)
			}
		})
	}
}

func TestStatusUpdateSkippedWhenUnchanged(t *testing.T) {
	g := gomega.NewGomegaWithT(t)
	controller, err := newANPController(
		anpapi.AdminNetworkPolicyList{
			Items: []anpapi.AdminNetworkPolicy{initialANP},
		},
		anpapi.BaselineAdminNetworkPolicyList{
			Items: []anpapi.BaselineAdminNetworkPolicy{initialBANP},
		},
	)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// First call - should make an API call to set status to Ready
	err = controller.updateANPStatusToReady(context.Background(), initialANP.Name)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// Wait for the status to be reflected in the lister
	g.Eventually(func() int {
		latestANP, err := controller.anpLister.Get(initialANP.Name)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return len(latestANP.Status.Conditions)
	}).Should(gomega.Equal(1))

	// Get the number of actions after first update
	actionsAfterANPFirstUpdate := len(controller.anpClientSet.(*anpfake.Clientset).Actions())

	// Second call with same status - should NOT make an API call
	err = controller.updateANPStatusToReady(context.Background(), initialANP.Name)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// Verify no new actions were added (ApplyStatus was skipped)
	actionsAfterANPSecondUpdate := len(controller.anpClientSet.(*anpfake.Clientset).Actions())
	g.Expect(actionsAfterANPSecondUpdate).To(gomega.Equal(actionsAfterANPFirstUpdate),
		"Expected no new API calls when status is unchanged, but got %d new actions",
		actionsAfterANPSecondUpdate-actionsAfterANPFirstUpdate)

	// Third call with different status (NotReady) - SHOULD make an API call
	err = controller.updateANPStatusToNotReady(context.Background(), initialANP.Name, "something went wrong")
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// Verify a new action WAS added (ApplyStatus was called)
	actionsAfterANPThirdUpdate := len(controller.anpClientSet.(*anpfake.Clientset).Actions())
	g.Expect(actionsAfterANPThirdUpdate).To(gomega.Equal(actionsAfterANPFirstUpdate+1),
		"Expected 1 new API call when status changed to NotReady, but got %d new actions",
		actionsAfterANPThirdUpdate-actionsAfterANPSecondUpdate)

	// Now test BANP
	err = controller.updateBANPStatusToReady(context.Background(), initialBANP.Name)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	g.Eventually(func() int {
		latestBANP, err := controller.banpLister.Get(initialBANP.Name)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return len(latestBANP.Status.Conditions)
	}).Should(gomega.Equal(1))

	actionsAfterBANPFirstUpdate := len(controller.anpClientSet.(*anpfake.Clientset).Actions())

	// Second call with same status - should NOT make an API call
	err = controller.updateBANPStatusToReady(context.Background(), initialBANP.Name)
	g.Expect(err).NotTo(gomega.HaveOccurred())

	actionsAfterBANPSecondUpdate := len(controller.anpClientSet.(*anpfake.Clientset).Actions())
	g.Expect(actionsAfterBANPSecondUpdate).To(gomega.Equal(actionsAfterBANPFirstUpdate),
		"Expected no new API calls when BANP status is unchanged")

	// Third call with different status (NotReady) - SHOULD make an API call
	err = controller.updateBANPStatusToNotReady(context.Background(), initialBANP.Name, "something went wrong")
	g.Expect(err).NotTo(gomega.HaveOccurred())

	// Verify a new action WAS added (ApplyStatus was called)
	actionsAfterBANPThirdUpdate := len(controller.anpClientSet.(*anpfake.Clientset).Actions())
	g.Expect(actionsAfterBANPThirdUpdate).To(gomega.Equal(actionsAfterBANPFirstUpdate+1),
		"Expected 1 new API call when BANP status changed to NotReady, but got %d new actions",
		actionsAfterBANPThirdUpdate-actionsAfterBANPSecondUpdate)
}

func TestAddOrUpdateAdminNetworkPolicyStatus(t *testing.T) {
	anpName := "harry-potter"
	banpName := "jon-snow"
	message := "you know nothing jon snow"
	g := gomega.NewGomegaWithT(t)
	controller, err := newANPController(
		anpapi.AdminNetworkPolicyList{
			Items: []anpapi.AdminNetworkPolicy{initialANP},
		},
		anpapi.BaselineAdminNetworkPolicyList{
			Items: []anpapi.BaselineAdminNetworkPolicy{initialBANP},
		},
	)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	err = controller.updateANPStatusToNotReady(context.Background(), initialANP.Name, message)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() int {
		latestANP, err := controller.anpLister.Get(anpName)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return len(latestANP.Status.Conditions)
	}).Should(gomega.Equal(1))
	anp, err := controller.anpClientSet.PolicyV1alpha1().AdminNetworkPolicies().Get(context.TODO(), anpName, metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(anp.Status.Conditions[0].Type).To(gomega.Equal(policyReadyStatusType + controller.nodeName))
	g.Expect(anp.Status.Conditions[0].Message).To(gomega.Equal(message))
	g.Expect(anp.Status.Conditions[0].Reason).To(gomega.Equal(policyNotReadyReason))
	g.Expect(anp.Status.Conditions[0].Status).To(gomega.Equal(metav1.ConditionFalse))

	err = controller.updateANPStatusToReady(context.Background(), anp.Name)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() int {
		latestANP, err := controller.anpLister.Get(anpName)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return len(latestANP.Status.Conditions)
	}).Should(gomega.Equal(1))
	anp, err = controller.anpClientSet.PolicyV1alpha1().AdminNetworkPolicies().Get(context.TODO(), anpName, metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(anp.Status.Conditions[0].Type).To(gomega.Equal(policyReadyStatusType + controller.nodeName))
	g.Expect(anp.Status.Conditions[0].Message).To(gomega.Equal("Setting up OVN DB plumbing was successful"))
	g.Expect(anp.Status.Conditions[0].Reason).To(gomega.Equal(policyReadyReason))
	g.Expect(anp.Status.Conditions[0].Status).To(gomega.Equal(metav1.ConditionTrue))

	err = controller.updateBANPStatusToNotReady(context.Background(), initialBANP.Name, message)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() int {
		latestBANP, err := controller.banpLister.Get(banpName)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return len(latestBANP.Status.Conditions)
	}).Should(gomega.Equal(1))
	banp, err := controller.anpClientSet.PolicyV1alpha1().BaselineAdminNetworkPolicies().Get(context.TODO(), banpName, metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(banp.Status.Conditions[0].Type).To(gomega.Equal(policyReadyStatusType + controller.nodeName))
	g.Expect(banp.Status.Conditions[0].Message).To(gomega.Equal(message))
	g.Expect(banp.Status.Conditions[0].Reason).To(gomega.Equal(policyNotReadyReason))
	g.Expect(banp.Status.Conditions[0].Status).To(gomega.Equal(metav1.ConditionFalse))

	err = controller.updateBANPStatusToReady(context.Background(), banp.Name)
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Eventually(func() int {
		latestBANP, err := controller.banpLister.Get(banpName)
		g.Expect(err).NotTo(gomega.HaveOccurred())
		return len(latestBANP.Status.Conditions)
	}, "2s").Should(gomega.Equal(1))
	banp, err = controller.anpClientSet.PolicyV1alpha1().BaselineAdminNetworkPolicies().Get(context.TODO(), banpName, metav1.GetOptions{})
	g.Expect(err).NotTo(gomega.HaveOccurred())
	g.Expect(banp.Status.Conditions[0].Type).To(gomega.Equal(policyReadyStatusType + controller.nodeName))
	g.Expect(banp.Status.Conditions[0].Message).To(gomega.Equal("Setting up OVN DB plumbing was successful"))
	g.Expect(banp.Status.Conditions[0].Reason).To(gomega.Equal(policyReadyReason))
	g.Expect(banp.Status.Conditions[0].Status).To(gomega.Equal(metav1.ConditionTrue))
}
