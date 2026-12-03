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
	"encoding/hex"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// The hash of the configuration of a feature is stored in the status of every ClusterSummary.
// If a new version computes a different hash for an unchanged configuration, every ClusterSummary is
// redeployed after an upgrade. Those specs pin the hash, so such a change cannot go unnoticed.
// If a spec fails because the hash was changed on purpose, accept that all ClusterSummaries will be
// redeployed on upgrade and update the expected value.
const kustomizePath = "./overlay"

var _ = Describe("Hash of the configuration of a feature", func() {
	const (
		pinnedResourcesHash     = "ee94eff728853199d0b80e049a522e114c95e560b865ccb0d28812e0323efe08"
		pinnedKustomizationHash = "b1cad9e6212912efd69fc9da4b16eadd7fbe77490b6d31f3fd0adf153d8467fd"
	)

	var logger logr.Logger
	var clusterSummary *configv1beta1.ClusterSummary
	var configMap *corev1.ConfigMap
	var cluster *clusterv1.Cluster

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig())

		clusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{Name: "pinned-clustersummary", Namespace: randomString()},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: randomString(),
				ClusterName:      randomString(),
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}
		cluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterSummary.Spec.ClusterName,
				Namespace: clusterSummary.Spec.ClusterNamespace,
			},
		}
		configMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "pinned-configmap", Namespace: "pinned-namespace"},
			Data: map[string]string{
				"policy0.yaml": "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: pinned\n",
			},
		}
		reference := configv1beta1.PolicyRef{
			Namespace: configMap.Namespace,
			Name:      configMap.Name,
			Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			Tier:      7,
		}
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{reference}
		clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs = []configv1beta1.KustomizationRef{
			{
				Namespace: reference.Namespace,
				Name:      reference.Name,
				Kind:      reference.Kind,
				Tier:      reference.Tier,
				Path:      kustomizePath,
			},
		}
		clusterSummary.Spec.ClusterProfileSpec.Tier = 3
	})

	It("is the one computed by previous versions for Resources", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()

		hash, err := controllers.ResourcesHash(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(hex.EncodeToString(hash)).To(Equal(pinnedResourcesHash))
	})

	It("is the one computed by previous versions for Kustomize", func() {
		// kustomizationHash fetches the Cluster through the management cluster client
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterSummary.Spec.ClusterNamespace}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())
		mgmtCluster := cluster.DeepCopy()
		Expect(testEnv.Create(context.TODO(), mgmtCluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, mgmtCluster)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()

		hash, err := controllers.KustomizationHash(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(hex.EncodeToString(hash)).To(Equal(pinnedKustomizationHash))
	})
})

var _ = Describe("References of the configuration of a feature", func() {
	var logger logr.Logger
	var clusterSummary *configv1beta1.ClusterSummary
	var configMap *corev1.ConfigMap
	var cluster *clusterv1.Cluster

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig())

		clusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: randomString()},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: randomString(),
				ClusterName:      randomString(),
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}
		cluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterSummary.Spec.ClusterName,
				Namespace: clusterSummary.Spec.ClusterNamespace,
			},
		}
		configMap = createConfigMapWithPolicy(randomString(), randomString(), randomString())
	})

	It("Resources: has the hash of each referenced ConfigMap, and changes when its content changes", func() {
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Namespace: configMap.Namespace, Name: configMap.Name,
				Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()

		hash, references, err := controllers.ResourcesConfiguration(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(references).To(HaveLen(1))
		Expect(references[0].Source).To(Equal(configv1beta1.ReferenceSourcePolicyRef))
		Expect(references[0].Kind).To(Equal(string(libsveltosv1beta1.ConfigMapReferencedResourceKind)))
		Expect(references[0].Namespace).To(Equal(configMap.Namespace))
		Expect(references[0].Name).To(Equal(configMap.Name))
		Expect(references[0].Hash).To(HaveLen(8))

		// Same hash as the one computed without the references
		onlyHash, err := controllers.ResourcesHash(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(onlyHash).To(Equal(hash))

		currentConfigMap := &corev1.ConfigMap{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(configMap), currentConfigMap)).To(Succeed())
		currentConfigMap.Data["policy0.yaml"] = randomString()
		Expect(c.Update(context.TODO(), currentConfigMap)).To(Succeed())

		newHash, newReferences, err := controllers.ResourcesConfiguration(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(newHash).ToNot(Equal(hash))
		Expect(newReferences).To(HaveLen(1))
		Expect(newReferences[0].Hash).ToNot(Equal(references[0].Hash))
	})

	It("Resources: does not change the references when a setting of the profile changes", func() {
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Namespace: configMap.Namespace, Name: configMap.Name,
				Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()

		hash, references, err := controllers.ResourcesConfiguration(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())

		clusterSummary.Spec.ClusterProfileSpec.Tier = 50

		newHash, newReferences, err := controllers.ResourcesConfiguration(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(newHash).ToNot(Equal(hash))
		Expect(newReferences).To(Equal(references))
	})

	It("Resources: does not have a reference for a ConfigMap that does not exist", func() {
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Namespace: configMap.Namespace, Name: configMap.Name,
				Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()

		_, references, err := controllers.ResourcesConfiguration(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(references).To(BeEmpty())
	})

	It("Kustomize: has the hash of each referenced ConfigMap, and changes when its content changes", func() {
		clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs = []configv1beta1.KustomizationRef{
			{
				Namespace: configMap.Namespace, Name: configMap.Name,
				Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind), Path: kustomizePath,
			},
		}
		// kustomizationHash fetches the Cluster through the management cluster client
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterSummary.Spec.ClusterNamespace}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())
		mgmtCluster := cluster.DeepCopy()
		Expect(testEnv.Create(context.TODO(), mgmtCluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, mgmtCluster)).To(Succeed())

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()

		hash, references, err := controllers.KustomizationConfiguration(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(references).To(HaveLen(1))
		Expect(references[0].Source).To(Equal(configv1beta1.ReferenceSourceKustomizationRef))
		Expect(references[0].Namespace).To(Equal(configMap.Namespace))
		Expect(references[0].Name).To(Equal(configMap.Name))

		onlyHash, err := controllers.KustomizationHash(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(onlyHash).To(Equal(hash))

		currentConfigMap := &corev1.ConfigMap{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(configMap), currentConfigMap)).To(Succeed())
		currentConfigMap.Data["policy0.yaml"] = randomString()
		Expect(c.Update(context.TODO(), currentConfigMap)).To(Succeed())

		newHash, newReferences, err := controllers.KustomizationConfiguration(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		Expect(newHash).ToNot(Equal(hash))
		Expect(newReferences).To(HaveLen(1))
		Expect(newReferences[0].Hash).ToNot(Equal(references[0].Hash))
	})
})
