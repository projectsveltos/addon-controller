/*
Copyright 2022. projectsveltos.io. All rights reserved.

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
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

var _ = Describe("ClusterSummaryTransformations map functions", func() {
	var namespace string

	BeforeEach(func() {
		namespace = randomString()
	})

	It("RequeueClusterSummaryForReference returns matching ClusterSummary", func() {
		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
		}

		Expect(addTypeInformationToObject(scheme, configMap)).To(Succeed())

		clusterSummary0 := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: namespace,
				ClusterName:      upstreamClusterNamePrefix + randomString(),
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					PolicyRefs: []configv1beta1.PolicyRef{
						{
							Namespace: configMap.Namespace,
							Name:      configMap.Name,
							Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						},
					},
				},
			},
		}

		clusterSummary1 := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: namespace,
				ClusterName:      upstreamClusterNamePrefix + randomString(),
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					PolicyRefs: []configv1beta1.PolicyRef{
						{
							Namespace: configMap.Namespace,
							Name:      randomString(),
							Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						},
					},
				},
			},
		}

		initObjects := []client.Object{
			configMap,
			clusterSummary0,
			clusterSummary1,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		set := libsveltosset.Set{}
		key := corev1.ObjectReference{APIVersion: configMap.APIVersion,
			Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind), Namespace: configMap.Namespace, Name: configMap.Name}

		set.Insert(&corev1.ObjectReference{APIVersion: configv1beta1.GroupVersion.String(),
			Kind: configv1beta1.ClusterSummaryKind, Namespace: clusterSummary0.Namespace, Name: clusterSummary0.Name})
		reconciler.ReferenceMap[key] = &set

		requests := controllers.RequeueClusterSummaryForReference(reconciler, context.TODO(), configMap)
		Expect(requests).To(HaveLen(1))
		Expect(requests[0].Name).To(Equal(clusterSummary0.Name))

		set.Insert(&corev1.ObjectReference{APIVersion: configv1beta1.GroupVersion.String(),
			Kind: configv1beta1.ClusterSummaryKind, Namespace: clusterSummary1.Namespace, Name: clusterSummary1.Name})
		reconciler.ReferenceMap[key] = &set

		requests = controllers.RequeueClusterSummaryForReference(reconciler, context.TODO(), configMap)
		Expect(requests).To(HaveLen(2))
		Expect(requests).To(ContainElement(reconcile.Request{NamespacedName: types.NamespacedName{Name: clusterSummary0.Name}}))
		Expect(requests).To(ContainElement(reconcile.Request{NamespacedName: types.NamespacedName{Name: clusterSummary1.Name}}))
	})

	It("RequeueClusterSummaryForProfile returns the ClusterSummaries created by a ClusterProfile", func() {
		clusterProfile := &configv1beta1.ClusterProfile{ObjectMeta: metav1.ObjectMeta{Name: randomString()}}

		owned := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
				Labels:    map[string]string{clusterops.ClusterProfileLabelName: clusterProfile.Name},
			},
		}
		// Same name, but created by a Profile: must not be returned
		createdByProfile := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
				Labels:    map[string]string{clusterops.ProfileLabelName: clusterProfile.Name},
			},
		}
		other := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
				Labels:    map[string]string{clusterops.ClusterProfileLabelName: randomString()},
			},
		}

		initObjects := []client.Object{owned, createdByProfile, other}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()
		reconciler := &controllers.ClusterSummaryReconciler{Client: c, Scheme: scheme}

		requests := controllers.RequeueClusterSummaryForProfile(reconciler, context.TODO(), clusterProfile)
		Expect(requests).To(HaveLen(1))
		Expect(requests[0].NamespacedName).To(Equal(types.NamespacedName{Namespace: owned.Namespace, Name: owned.Name}))
	})

	It("RequeueClusterSummaryForProfile returns the ClusterSummaries created by a Profile in its namespace", func() {
		profile := &configv1beta1.Profile{ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: namespace}}

		owned := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
				Labels:    map[string]string{clusterops.ProfileLabelName: profile.Name},
			},
		}
		// Same Profile name, different namespace: must not be returned
		otherNamespace := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
				Labels:    map[string]string{clusterops.ProfileLabelName: profile.Name},
			},
		}

		initObjects := []client.Object{owned, otherNamespace}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()
		reconciler := &controllers.ClusterSummaryReconciler{Client: c, Scheme: scheme}

		requests := controllers.RequeueClusterSummaryForProfile(reconciler, context.TODO(), profile)
		Expect(requests).To(HaveLen(1))
		Expect(requests[0].NamespacedName).To(Equal(types.NamespacedName{Namespace: owned.Namespace, Name: owned.Name}))
	})

	It("RefreshInternalState registers SveltosCluster and ClusterSummary kinds so shard requeue and cleanMaps match", func() {
		clusterName := randomString()
		sveltosCluster := &libsveltosv1beta1.SveltosCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      clusterName,
			},
		}
		cs := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: namespace,
				ClusterName:      clusterName,
				ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sveltosCluster, cs).Build()
		logger := textlogger.NewLogger(textlogger.NewConfig())
		reconciler := &controllers.ClusterSummaryReconciler{
			Client:           c,
			Scheme:           scheme,
			Logger:           logger,
			PolicyMux:        sync.Mutex{},
			ClusterMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap:     make(map[corev1.ObjectReference]*libsveltosset.Set),
			DeletedInstances: make(map[types.NamespacedName]time.Time),
		}

		csScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         logger,
			ClusterSummary: cs,
			ControllerName: "clustersummary",
		})
		Expect(err).To(BeNil())

		Expect(controllers.RefreshInternalState(reconciler, context.TODO(), csScope, logger)).To(Succeed())

		requests := controllers.RequeueClusterSummaryForSveltosCluster(reconciler, context.TODO(), sveltosCluster)
		Expect(requests).To(Equal([]reconcile.Request{
			{NamespacedName: types.NamespacedName{Namespace: cs.Namespace, Name: cs.Name}},
		}))

		controllers.ClusterSummaryCleanMaps(reconciler, csScope)

		requests = controllers.RequeueClusterSummaryForSveltosCluster(reconciler, context.TODO(), sveltosCluster)
		Expect(requests).To(BeEmpty())
	})
})
