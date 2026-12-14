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
	"errors"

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

// A referenced resource (ConfigMap, Secret or Flux source) that does not exist must be handled the same way
// whichever section references it: NonRetriableError, unless the reference is optional.
var _ = Describe("Missing referenced resources", func() {
	var clusterSummary *configv1beta1.ClusterSummary
	var c client.Client
	var oldClient client.Client

	BeforeEach(func() {
		clusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: randomString(),
				ClusterName:      randomString(),
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterSummary.Spec.ClusterName,
				Namespace: clusterSummary.Spec.ClusterNamespace,
			},
		}

		scheme, err := setupScheme()
		Expect(err).To(BeNil())

		c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
		oldClient = controllers.SetManagementClusterClientForTest(c)
	})

	AfterEach(func() {
		controllers.SetManagementClusterClientForTest(oldClient)
	})

	kinds := []TableEntry{
		Entry("ConfigMap", string(libsveltosv1beta1.ConfigMapReferencedResourceKind)),
		Entry("Secret", string(libsveltosv1beta1.SecretReferencedResourceKind)),
		Entry("GitRepository", "GitRepository"),
		Entry("OCIRepository", "OCIRepository"),
		Entry("Bucket", "Bucket"),
	}

	DescribeTable("kustomizationRefs",
		func(kind string) {
			kustomizationRef := &configv1beta1.KustomizationRef{
				Namespace: randomString(),
				Name:      randomString(),
				Kind:      kind,
			}
			logger := textlogger.NewLogger(textlogger.NewConfig())

			tmpDir, err := controllers.PrepareFileSystem(context.TODO(), c, kustomizationRef, clusterSummary, logger)
			Expect(err).ToNot(BeNil())
			var nonRetriableError *configv1beta1.NonRetriableError
			Expect(errors.As(err, &nonRetriableError)).To(BeTrue(), err.Error())
			Expect(tmpDir).To(BeEmpty())

			kustomizationRef.Optional = true
			tmpDir, err = controllers.PrepareFileSystem(context.TODO(), c, kustomizationRef, clusterSummary, logger)
			Expect(err).To(BeNil())
			Expect(tmpDir).To(BeEmpty())
		},
		kinds)

	DescribeTable("policyRefs",
		func(kind string) {
			reference := &controllers.ReferencedObject{
				ObjectReference: corev1.ObjectReference{
					Namespace: randomString(),
					Name:      randomString(),
					Kind:      kind,
				},
			}
			logger := textlogger.NewLogger(textlogger.NewConfig())

			object, err := controllers.GetReferencedObject(context.TODO(), c, clusterSummary, reference, logger)
			Expect(err).ToNot(BeNil())
			var nonRetriableError *configv1beta1.NonRetriableError
			Expect(errors.As(err, &nonRetriableError)).To(BeTrue(), err.Error())
			Expect(object).To(BeNil())

			reference.Optional = true
			object, err = controllers.GetReferencedObject(context.TODO(), c, clusterSummary, reference, logger)
			Expect(err).To(BeNil())
			Expect(object).To(BeNil())
		},
		kinds)
})
