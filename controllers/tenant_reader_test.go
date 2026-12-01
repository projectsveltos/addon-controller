/*
Copyright 2026. projectsveltos.io. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// A tenant is a ClusterProfile/Profile with the ServiceAccount labels set. Every resource it
// references is read as that ServiceAccount: RBAC decides what a tenant can reference.
var _ = Describe("Reading the resources referenced by a tenant", func() {
	var (
		clusterSummary *configv1beta1.ClusterSummary
		// namespace is where the referenced resources are
		namespace string
		// tenantName is the ServiceAccount of the tenant. It has no RBAC unless a test grants it
		tenantName, tenantNamespace string
		configMap                   *corev1.ConfigMap
		secret                      *corev1.Secret
	)

	BeforeEach(func() {
		namespace = randomString()
		tenantNamespace = randomString()
		tenantName = randomString()

		for _, name := range []string{namespace, tenantNamespace} {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
			Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())
		}

		configMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: randomString()},
			Data:       map[string]string{randomString(): randomString()},
		}
		Expect(testEnv.Create(context.TODO(), configMap)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, configMap)).To(Succeed())

		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: randomString()},
			Type:       libsveltosv1beta1.ClusterProfileSecretType,
			Data:       map[string][]byte{randomString(): []byte(randomString())},
		}
		Expect(testEnv.Create(context.TODO(), secret)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, secret)).To(Succeed())

		// Names and namespaces of the references are instantiated using the Cluster
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: upstreamClusterNamePrefix + randomString()},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		clusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
				Labels: map[string]string{
					libsveltosv1beta1.ServiceAccountNameLabel:      tenantName,
					libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantNamespace,
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}
	})

	// grantRead lets the tenant ServiceAccount read ConfigMaps and Secrets in namespace
	grantRead := func() {
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: randomString()},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{""},
				Resources: []string{"configmaps", "secrets"},
				Verbs:     []string{testGetVerb},
			}},
		}
		Expect(testEnv.Create(context.TODO(), role)).To(Succeed())

		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Name: tenantName, Namespace: tenantNamespace},
			},
		}
		Expect(testEnv.Create(context.TODO(), roleBinding)).To(Succeed())
	}

	It("getReferenceClient returns the client it is given when there is no tenant", func() {
		clusterSummary.Labels = map[string]string{}

		referenceClient, err := controllers.GetReferenceClient(testEnv.Client, clusterSummary)
		Expect(err).ToNot(HaveOccurred())
		Expect(referenceClient).To(BeIdenticalTo(testEnv.Client))
	})

	It("getReferenceClient reads ConfigMaps and Secrets as the ServiceAccount", func() {
		referenceClient, err := controllers.GetReferenceClient(testEnv.Client, clusterSummary)
		Expect(err).ToNot(HaveOccurred())

		err = referenceClient.Get(context.TODO(), client.ObjectKeyFromObject(configMap), &corev1.ConfigMap{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)
		err = referenceClient.Get(context.TODO(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)

		grantRead()

		Eventually(func() error {
			return referenceClient.Get(context.TODO(), client.ObjectKeyFromObject(configMap), &corev1.ConfigMap{})
		}, timeout, pollingInterval).Should(Succeed())
		Eventually(func() error {
			return referenceClient.Get(context.TODO(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
		}, timeout, pollingInterval).Should(Succeed())
	})

	It("getReferenceClient reads anything else with the controller own permissions", func() {
		referenceClient, err := controllers.GetReferenceClient(testEnv.Client, clusterSummary)
		Expect(err).ToNot(HaveOccurred())

		// The tenant has no RBAC at all, yet the Cluster must be readable to instantiate names and namespaces
		cluster := &clusterv1.Cluster{}
		Expect(referenceClient.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Spec.ClusterNamespace, Name: clusterSummary.Spec.ClusterName},
			cluster)).To(Succeed())
	})

	It("getReferencedObject reads policyRefs as the ServiceAccount", func() {
		reference := &controllers.ReferencedObject{
			ObjectReference: corev1.ObjectReference{
				Kind: testKindConfigMap, Namespace: configMap.Namespace, Name: configMap.Name,
			},
		}
		logger := textlogger.NewLogger(textlogger.NewConfig())

		_, err := controllers.GetReferencedObject(context.TODO(), testEnv.Client, clusterSummary, reference, logger)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)

		grantRead()

		Eventually(func() error {
			object, getErr := controllers.GetReferencedObject(context.TODO(), testEnv.Client, clusterSummary,
				reference, logger)
			if getErr == nil {
				Expect(object.GetName()).To(Equal(configMap.Name))
			}
			return getErr
		}, timeout, pollingInterval).Should(Succeed())
	})

	It("getReferencedObject reads policyRefs with the controller own permissions when there is no tenant", func() {
		clusterSummary.Labels = map[string]string{}
		reference := &controllers.ReferencedObject{
			ObjectReference: corev1.ObjectReference{
				Kind: testKindConfigMap, Namespace: configMap.Namespace, Name: configMap.Name,
			},
		}

		object, err := controllers.GetReferencedObject(context.TODO(), testEnv.Client, clusterSummary, reference,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).ToNot(HaveOccurred())
		Expect(object.GetName()).To(Equal(configMap.Name))
	})

	It("getValuesFrom (valuesFrom, patchesFrom) reads ConfigMaps and Secrets as the ServiceAccount", func() {
		valuesFrom := []configv1beta1.ValueFrom{
			{Kind: testKindConfigMap, Namespace: configMap.Namespace, Name: configMap.Name},
			{Kind: testKindSecret, Namespace: secret.Namespace, Name: secret.Name},
		}
		logger := textlogger.NewLogger(textlogger.NewConfig())

		_, _, err := controllers.GetValuesFrom(context.TODO(), testEnv.Client, clusterSummary, valuesFrom, logger)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)

		grantRead()

		Eventually(func() error {
			toInstantiate, toUse, getErr := controllers.GetValuesFrom(context.TODO(), testEnv.Client,
				clusterSummary, valuesFrom, logger)
			if getErr == nil {
				Expect(len(toInstantiate) + len(toUse)).To(Equal(2))
			}
			return getErr
		}, timeout, pollingInterval).Should(Succeed())
	})

	It("templateResourceRefs are read as the ServiceAccount", func() {
		clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{
			{
				Resource: corev1.ObjectReference{
					Kind: testKindConfigMap, APIVersion: testV1APIVersion,
					Namespace: configMap.Namespace, Name: configMap.Name,
				},
				Identifier: randomString(),
			},
		}

		_, err := controllers.CollectTemplateResourceRefs(context.TODO(), clusterSummary)
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "got %v", err)

		grantRead()

		Eventually(func() error {
			result, collectErr := controllers.CollectTemplateResourceRefs(context.TODO(), clusterSummary)
			if collectErr == nil {
				Expect(result).To(HaveLen(1))
			}
			return collectErr
		}, timeout, pollingInterval).Should(Succeed())
	})
})
