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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const promotionNameLabel = "config.projectsveltos.io/promotionname"

var _ = Describe("ClusterPromotion Predicates: ClusterSummaryDeploymentChangedPredicate", func() {
	var predicate controllers.ClusterSummaryDeploymentChangedPredicate
	var clusterSummary *configv1beta1.ClusterSummary

	BeforeEach(func() {
		predicate = controllers.ClusterSummaryDeploymentChangedPredicate{}
		clusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{Namespace: randomString(), Name: randomString(), Generation: 1},
			Status: configv1beta1.ClusterSummaryStatus{
				FeatureSummaries: []configv1beta1.FeatureSummary{
					{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusProvisioning},
				},
			},
		}
	})

	It("reconciles when a ClusterSummary is created or deleted", func() {
		Expect(predicate.Create(event.CreateEvent{Object: clusterSummary})).To(BeTrue())
		Expect(predicate.Delete(event.DeleteEvent{Object: clusterSummary})).To(BeTrue())
	})

	It("does not reconcile on a generic event", func() {
		Expect(predicate.Generic(event.GenericEvent{Object: clusterSummary})).To(BeFalse())
	})

	It("ignores what is not a ClusterSummary", func() {
		configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: randomString()}}

		Expect(predicate.Create(event.CreateEvent{Object: configMap})).To(BeFalse())
		Expect(predicate.Delete(event.DeleteEvent{Object: configMap})).To(BeFalse())
		Expect(predicate.Update(event.UpdateEvent{ObjectOld: configMap, ObjectNew: configMap})).To(BeFalse())
	})

	It("reconciles when the status of a feature changes", func() {
		newClusterSummary := clusterSummary.DeepCopy()
		newClusterSummary.Status.FeatureSummaries[0].Status = libsveltosv1beta1.FeatureStatusProvisioned

		Expect(predicate.Update(event.UpdateEvent{ObjectOld: clusterSummary, ObjectNew: newClusterSummary})).To(BeTrue())
	})

	It("reconciles when a feature fails with a different message", func() {
		failed := clusterSummary.DeepCopy()
		failed.Status.FeatureSummaries[0].Status = libsveltosv1beta1.FeatureStatusFailed
		failed.Status.FeatureSummaries[0].FailureMessage = ptr.To("timeout")
		newFailed := failed.DeepCopy()
		newFailed.Status.FeatureSummaries[0].FailureMessage = ptr.To("chart not found")

		Expect(predicate.Update(event.UpdateEvent{ObjectOld: failed, ObjectNew: newFailed})).To(BeTrue())
	})

	It("reconciles when the ClusterSummary reports it handled a request", func() {
		newClusterSummary := clusterSummary.DeepCopy()
		newClusterSummary.Status.LastHandledRequest = randomString()

		Expect(predicate.Update(event.UpdateEvent{ObjectOld: clusterSummary, ObjectNew: newClusterSummary})).To(BeTrue())
	})

	It("reconciles when a feature is added", func() {
		newClusterSummary := clusterSummary.DeepCopy()
		newClusterSummary.Status.FeatureSummaries = append(newClusterSummary.Status.FeatureSummaries,
			configv1beta1.FeatureSummary{FeatureID: libsveltosv1beta1.FeatureResources})

		Expect(predicate.Update(event.UpdateEvent{ObjectOld: clusterSummary, ObjectNew: newClusterSummary})).To(BeTrue())
	})

	It("does not reconcile when only the spec changes: the status still describes the previous spec", func() {
		newClusterSummary := clusterSummary.DeepCopy()
		newClusterSummary.Generation++

		Expect(predicate.Update(event.UpdateEvent{ObjectOld: clusterSummary, ObjectNew: newClusterSummary})).To(BeFalse())
	})

	It("does not reconcile when only what the ClusterPromotion does not look at changes", func() {
		newClusterSummary := clusterSummary.DeepCopy()
		newClusterSummary.Status.FeatureSummaries[0].Hash = []byte("new hash")
		newClusterSummary.Status.FeatureSummaries[0].ConsecutiveFailures = 3
		newClusterSummary.Status.FeatureSummaries[0].LastAppliedTime = &metav1.Time{Time: metav1.Now().Time}
		newClusterSummary.Annotations = map[string]string{"a": "b"}

		Expect(predicate.Update(event.UpdateEvent{ObjectOld: clusterSummary, ObjectNew: newClusterSummary})).To(BeFalse())
	})
})

var _ = Describe("ClusterPromotionReconciler: requeueClusterPromotionForClusterSummary", func() {
	const promotionName = "rollout"

	newClusterProfile := func(name string, labels map[string]string) *configv1beta1.ClusterProfile {
		return &configv1beta1.ClusterProfile{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}

	newClusterSummary := func(labels map[string]string) *configv1beta1.ClusterSummary {
		return &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{Namespace: randomString(), Name: randomString(), Labels: labels},
		}
	}

	newReconciler := func(objects ...client.Object) *controllers.ClusterPromotionReconciler {
		return &controllers.ClusterPromotionReconciler{
			Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
		}
	}

	It("enqueues the ClusterPromotion which owns the ClusterProfile of the ClusterSummary", func() {
		stageProfile := newClusterProfile(promotionName+"-staging", map[string]string{promotionNameLabel: promotionName})
		reconciler := newReconciler(stageProfile)

		clusterSummary := newClusterSummary(map[string]string{clusterops.ClusterProfileLabelName: stageProfile.Name})
		requests := controllers.RequeueClusterPromotionForClusterSummary(reconciler, context.TODO(), clusterSummary)

		Expect(requests).To(HaveLen(1))
		Expect(requests[0].Name).To(Equal(promotionName))
		Expect(requests[0].Namespace).To(BeEmpty())
	})

	It("ignores a ClusterSummary of a ClusterProfile which is not created by a ClusterPromotion", func() {
		clusterProfile := newClusterProfile(randomString(), nil)
		reconciler := newReconciler(clusterProfile)

		clusterSummary := newClusterSummary(map[string]string{clusterops.ClusterProfileLabelName: clusterProfile.Name})
		Expect(controllers.RequeueClusterPromotionForClusterSummary(reconciler, context.TODO(), clusterSummary)).To(BeEmpty())
	})

	It("ignores a ClusterSummary created for a Profile", func() {
		reconciler := newReconciler()

		clusterSummary := newClusterSummary(map[string]string{clusterops.ProfileLabelName: randomString()})
		Expect(controllers.RequeueClusterPromotionForClusterSummary(reconciler, context.TODO(), clusterSummary)).To(BeEmpty())
	})

	It("ignores a ClusterSummary whose ClusterProfile does not exist anymore", func() {
		reconciler := newReconciler()

		clusterSummary := newClusterSummary(map[string]string{clusterops.ClusterProfileLabelName: randomString()})
		Expect(controllers.RequeueClusterPromotionForClusterSummary(reconciler, context.TODO(), clusterSummary)).To(BeEmpty())
	})
})
