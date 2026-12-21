// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509/pkix"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/cert"
	"k8s.io/kubernetes/test/e2e/framework"
	"k8s.io/utils/ptr"
)

var _ = ginkgo.Describe("Node certificate approval", func() {
	f := wrappedTestFramework("csr-approval")

	ginkgo.BeforeEach(func(ctx ginkgo.SpecContext) {
		// The CSR approver runs in ovnkube-identity, next to the admission webhooks.
		_, err := f.ClientSet.AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, "ovn-kubernetes-admission-webhook-node", metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			ginkgo.Skip("requires ovnkube-identity")
		}
		framework.ExpectNoError(err, "read OVN Node admission webhook configuration")
	}, ginkgo.NodeTimeout(time.Minute))

	ginkgo.DescribeTable("checks the groups of the requesting user",
		func(ctx ginkgo.SpecContext, groups []string, expectedCondition certificatesv1.RequestConditionType, expectedMessage string) {
			// The requester is named after a node that does not exist, so an
			// approved request yields no credential of a real node.
			userName := "system:ovn-node:" + f.Namespace.Name

			ginkgo.By("allowing the requesting user to create CSRs")
			// Without a node group the user has no permission to create CSRs.
			rules := []rbacv1.PolicyRule{{
				APIGroups: []string{certificatesv1.GroupName},
				Resources: []string{"certificatesigningrequests"},
				Verbs:     []string{"create"},
			}}
			role, err := f.ClientSet.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "csr-approval-"},
				Rules:      rules,
			}, metav1.CreateOptions{})
			framework.ExpectNoError(err, "create ClusterRole for CSR creation")
			ginkgo.DeferCleanup(func(ctx ginkgo.SpecContext) {
				err := f.ClientSet.RbacV1().ClusterRoles().Delete(ctx, role.Name, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					framework.ExpectNoError(err, "delete ClusterRole %s", role.Name)
				}
			}, ginkgo.NodeTimeout(time.Minute))
			binding, err := f.ClientSet.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "csr-approval-"},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
				Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: userName}},
			}, metav1.CreateOptions{})
			framework.ExpectNoError(err, "create ClusterRoleBinding for user %s", userName)
			ginkgo.DeferCleanup(func(ctx ginkgo.SpecContext) {
				err := f.ClientSet.RbacV1().ClusterRoleBindings().Delete(ctx, binding.Name, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					framework.ExpectNoError(err, "delete ClusterRoleBinding %s", binding.Name)
				}
			}, ginkgo.NodeTimeout(time.Minute))

			ginkgo.By("requesting an ovnkube-node certificate as that user")
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			framework.ExpectNoError(err, "generate private key")
			request, err := cert.MakeCSR(key, &pkix.Name{CommonName: userName, Organization: []string{"system:ovn-nodes"}}, nil, nil)
			framework.ExpectNoError(err, "encode certificate request")
			config := rest.CopyConfig(f.ClientConfig())
			config.Impersonate = rest.ImpersonationConfig{UserName: userName, Groups: groups}
			userClient, err := kubernetes.NewForConfig(config)
			framework.ExpectNoError(err, "create client for user %s", userName)
			csrs := f.ClientSet.CertificatesV1().CertificateSigningRequests()
			// The name is fixed up front so that the cleanup also covers a CSR
			// that was created by an attempt whose response was lost.
			csr := &certificatesv1.CertificateSigningRequest{
				ObjectMeta: metav1.ObjectMeta{Name: f.Namespace.Name},
				Spec: certificatesv1.CertificateSigningRequestSpec{
					Request:           request,
					SignerName:        certificatesv1.KubeAPIServerClientSignerName,
					ExpirationSeconds: ptr.To[int32](600),
					Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
				},
			}
			ginkgo.DeferCleanup(func(ctx ginkgo.SpecContext) {
				err := csrs.Delete(ctx, csr.Name, metav1.DeleteOptions{})
				if !apierrors.IsNotFound(err) {
					framework.ExpectNoError(err, "delete CSR %s", csr.Name)
				}
			}, ginkgo.NodeTimeout(time.Minute))
			// Creating the CSR can race with the propagation of the new RBAC rules.
			gomega.Eventually(ctx, func(ctx context.Context) error {
				_, err := userClient.CertificatesV1().CertificateSigningRequests().Create(ctx, csr, metav1.CreateOptions{})
				if apierrors.IsAlreadyExists(err) {
					return nil
				}
				return err
			}).WithTimeout(time.Minute).WithPolling(time.Second).Should(gomega.Succeed(), "create CSR as user %s with groups %v", userName, groups)

			ginkgo.By("waiting for the approver's decision")
			gomega.Eventually(ctx, func(ctx context.Context) ([]certificatesv1.CertificateSigningRequestCondition, error) {
				current, err := csrs.Get(ctx, csr.Name, metav1.GetOptions{})
				if err != nil {
					return nil, err
				}
				return current.Status.Conditions, nil
			}).WithTimeout(time.Minute).WithPolling(time.Second).Should(gomega.ConsistOf(gomega.And(
				gomega.HaveField("Type", expectedCondition),
				gomega.HaveField("Status", corev1.ConditionTrue),
				gomega.HaveField("Message", gomega.ContainSubstring(expectedMessage)),
			)), "CSR %s from user %s with groups %v must be %s", csr.Name, userName, groups, expectedCondition)
		},
		ginkgo.Entry("denies a user that is in no node group",
			[]string{"system:authenticated"},
			certificatesv1.CertificateDenied, "created by a user without any of the required groups",
			ginkgo.SpecTimeout(4*time.Minute)),
		ginkgo.Entry("approves a user that is in the ovnkube-node group",
			[]string{"system:ovn-nodes", "system:authenticated"},
			certificatesv1.CertificateApproved, "Auto-approved CSR",
			ginkgo.SpecTimeout(4*time.Minute)),
	)
})
