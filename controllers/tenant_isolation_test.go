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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// foreignFluxRepositoryURL references a Flux source in a namespace a tenant does not own.
const foreignFluxRepositoryURL = "gitrepository://flux-system/charts/path"

// newTypedPolicy builds an unstructured resource stamped with the given group/kind, as
// deployUnstructured sees a referenced policy right before deploying it.
func newTypedPolicy(group, kind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	apiVersion := testV1APIVersion
	if group != "" {
		apiVersion = group + "/v1beta1"
	}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

var _ = Describe("isResourceKindAllowedForLocalProfileDeploy", func() {
	var (
		profile        *configv1beta1.Profile
		clusterProfile *configv1beta1.ClusterProfile
	)

	BeforeEach(func() {
		profile = &configv1beta1.Profile{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
		}
		Expect(addTypeInformationToObject(scheme, profile)).To(Succeed())

		clusterProfile = &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		Expect(addTypeInformationToObject(scheme, clusterProfile)).To(Succeed())
	})

	DescribeTable("denies addon-controller's own internal kinds when a Profile deploys locally",
		func(group, kind string, allowed bool) {
			policy := newTypedPolicy(group, kind, profile.Namespace, randomString())
			Expect(controllers.IsResourceKindAllowedForLocalProfileDeploy(profile, policy, true)).To(Equal(allowed))
		},
		Entry("ClusterSummary is denied", configv1beta1.GroupVersion.Group, configv1beta1.ClusterSummaryKind, false),
		Entry("ClusterConfiguration is denied", configv1beta1.GroupVersion.Group, configv1beta1.ClusterConfigurationKind, false),
		Entry("ClusterReport is denied", configv1beta1.GroupVersion.Group, configv1beta1.ClusterReportKind, false),
		Entry("ConfigurationGroup is denied", libsveltosv1beta1.GroupVersion.Group, libsveltosv1beta1.ConfigurationGroupKind, false),
		Entry("ConfigurationBundle is denied", libsveltosv1beta1.GroupVersion.Group, libsveltosv1beta1.ConfigurationBundleKind, false),
		Entry("an ordinary ConfigMap is allowed", "", "ConfigMap", true),
	)

	It("does not restrict a Profile deploying remotely to the managed cluster", func() {
		policy := newTypedPolicy(configv1beta1.GroupVersion.Group, configv1beta1.ClusterSummaryKind,
			profile.Namespace, randomString())
		Expect(controllers.IsResourceKindAllowedForLocalProfileDeploy(profile, policy, false)).To(BeTrue())
	})

	It("does not restrict a ClusterProfile deploying locally", func() {
		policy := newTypedPolicy(configv1beta1.GroupVersion.Group, configv1beta1.ClusterSummaryKind,
			randomString(), randomString())
		Expect(controllers.IsResourceKindAllowedForLocalProfileDeploy(clusterProfile, policy, true)).To(BeTrue())
	})
})

var _ = Describe("isProfileClusterSummaryValid", func() {
	var namespace string

	BeforeEach(func() {
		namespace = randomString()
	})

	newClusterSummary := func() *configv1beta1.ClusterSummary {
		return &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: namespace,
				ClusterName:      randomString(),
			},
		}
	}

	It("accepts a ClusterSummary with no cross-namespace references", func() {
		clusterSummary := newClusterSummary()
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind), Namespace: namespace, Name: randomString()},
		}
		clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{
			{
				Resource: corev1.ObjectReference{
					Kind: testKindSecret, APIVersion: testV1APIVersion,
					Namespace: namespace, Name: randomString(),
				},
				Identifier: randomString(),
			},
		}

		Expect(controllers.IsProfileClusterSummaryValid(clusterSummary)).To(BeTrue())
	})

	It("rejects a ClusterSummary whose ClusterNamespace does not match its own namespace", func() {
		clusterSummary := newClusterSummary()
		clusterSummary.Spec.ClusterNamespace = randomString()

		Expect(controllers.IsProfileClusterSummaryValid(clusterSummary)).To(BeFalse())
	})

	It("rejects a ClusterSummary whose templateResourceRefs point at a foreign namespace", func() {
		clusterSummary := newClusterSummary()
		clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{
			{
				Resource: corev1.ObjectReference{
					Kind: testKindSecret, APIVersion: testV1APIVersion,
					Namespace: randomString(), // a different tenant's namespace
					Name:      randomString(),
				},
				Identifier: randomString(),
			},
		}

		Expect(controllers.IsProfileClusterSummaryValid(clusterSummary)).To(BeFalse())
	})

	It("rejects a ClusterSummary whose helm chart repositoryURL references a Flux source in a foreign namespace", func() {
		clusterSummary := newClusterSummary()
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{RepositoryURL: foreignFluxRepositoryURL, ChartName: randomString()},
		}

		Expect(controllers.IsProfileClusterSummaryValid(clusterSummary)).To(BeFalse())
	})

	It("accepts a ClusterSummary whose helm chart repositoryURL references a Flux source in its own namespace", func() {
		clusterSummary := newClusterSummary()
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{RepositoryURL: "gitrepository://" + namespace + "/charts/path", ChartName: randomString()},
		}

		Expect(controllers.IsProfileClusterSummaryValid(clusterSummary)).To(BeTrue())
	})

	It("rejects a ClusterSummary whose policyRefs point at a foreign namespace", func() {
		clusterSummary := newClusterSummary()
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: randomString(), // a different tenant's namespace
				Name:      randomString(),
			},
		}

		Expect(controllers.IsProfileClusterSummaryValid(clusterSummary)).To(BeFalse())
	})
})
