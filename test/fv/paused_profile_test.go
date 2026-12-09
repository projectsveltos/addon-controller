/*
Copyright 2025. projectsveltos.io. All rights reserved.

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

package fv_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// ownerPausedReason is the reason a ClusterSummary reports when the Profile/ClusterProfile owning it is paused
const ownerPausedReason = "Owning Profile/ClusterProfile is paused"

var _ = Describe("Paused Profile", func() {
	const (
		namePrefix = "paused-"
	)

	It("Paused Profile is not reconciled", Label("FV", "PULLMODE", "EXTENDED"), func() {
		Byf("Create a ClusterProfile with paused annotation matching Cluster %s/%s",
			kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Annotations = map[string]string{
			configv1beta1.ProfilePausedAnnotation: annotationTrueValue,
		}
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

		// ClusterProfile with paused annotation, are not reconciled. So no cluster will be a match
		By("Verify no cluster is match")
		Consistently(func() bool {
			currentclusterProfile := &configv1beta1.ClusterProfile{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Name: clusterProfile.Name},
				currentclusterProfile)
			return err == nil && len(currentclusterProfile.Status.MatchingClusterRefs) == 0
		}, timeout/2, pollingInterval).Should(BeTrue())

		By("Remove the paused annotation from the ClusterProfile")
		currentclusterProfile := &configv1beta1.ClusterProfile{}
		Expect(k8sClient.Get(context.TODO(),
			types.NamespacedName{Name: clusterProfile.Name},
			currentclusterProfile)).To(Succeed())
		currentclusterProfile.Annotations = map[string]string{}
		Expect(k8sClient.Update(context.TODO(), currentclusterProfile)).To(Succeed())

		verifyClusterProfileMatches(clusterProfile)

		verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name, &clusterProfile.Spec,
			kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

		deleteClusterProfile(clusterProfile)
	})

	It("Paused Profile and ClusterProfile report they are paused and can still be deleted",
		Label("FV", "PULLMODE", "EXTENDED"), func() {
			Byf("Create a Profile and a ClusterProfile matching Cluster %s/%s",
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
			profile := getProfile(defaultNamespace, namePrefix, map[string]string{key: value})
			profile.Spec.SyncMode = configv1beta1.SyncModeContinuous
			Expect(k8sClient.Create(context.TODO(), profile)).To(Succeed())

			clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
			clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
			Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

			verifyProfileMatches(profile)
			verifyClusterSummary(clusterops.ProfileLabelName, profile.Name, &profile.Spec,
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

			verifyClusterProfileMatches(clusterProfile)
			verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name, &clusterProfile.Spec,
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

			Byf("Add the paused annotation to Profile %s/%s and ClusterProfile %s",
				profile.Namespace, profile.Name, clusterProfile.Name)
			// The controllers update the status concurrently: retry on conflict
			Eventually(func() error {
				currentProfile := &configv1beta1.Profile{}
				err := k8sClient.Get(context.TODO(),
					types.NamespacedName{Namespace: profile.Namespace, Name: profile.Name}, currentProfile)
				if err != nil {
					return err
				}
				currentProfile.Annotations = map[string]string{
					configv1beta1.ProfilePausedAnnotation: annotationTrueValue,
				}
				return k8sClient.Update(context.TODO(), currentProfile)
			}, timeout, pollingInterval).Should(Succeed())

			Eventually(func() error {
				currentClusterProfile := &configv1beta1.ClusterProfile{}
				err := k8sClient.Get(context.TODO(),
					types.NamespacedName{Name: clusterProfile.Name}, currentClusterProfile)
				if err != nil {
					return err
				}
				currentClusterProfile.Annotations = map[string]string{
					configv1beta1.ProfilePausedAnnotation: annotationTrueValue,
				}
				return k8sClient.Update(context.TODO(), currentClusterProfile)
			}, timeout, pollingInterval).Should(Succeed())

			// A paused Profile must report it, as a paused ClusterProfile does
			Byf("Verify Profile %s/%s and ClusterProfile %s report they are paused",
				profile.Namespace, profile.Name, clusterProfile.Name)
			Eventually(func() bool {
				currentProfile := &configv1beta1.Profile{}
				err := k8sClient.Get(context.TODO(),
					types.NamespacedName{Namespace: profile.Namespace, Name: profile.Name}, currentProfile)
				return err == nil && currentProfile.Status.ReconciliationSuspended &&
					currentProfile.Status.SuspensionReason != nil &&
					*currentProfile.Status.SuspensionReason == "Profile is paused"
			}, timeout, pollingInterval).Should(BeTrue())

			Eventually(func() bool {
				currentClusterProfile := &configv1beta1.ClusterProfile{}
				err := k8sClient.Get(context.TODO(),
					types.NamespacedName{Name: clusterProfile.Name}, currentClusterProfile)
				return err == nil && currentClusterProfile.Status.ReconciliationSuspended &&
					currentClusterProfile.Status.SuspensionReason != nil &&
					*currentClusterProfile.Status.SuspensionReason == "ClusterProfile is paused"
			}, timeout, pollingInterval).Should(BeTrue())

			// Pause must not block deletion. The annotation is still set: both helpers delete the
			// instance and verify its ClusterSummaries and the instance itself are gone. The
			// ClusterSummaries ignore the pause of their owner when they are deleted: otherwise they
			// would keep their finalizer and the Profile/ClusterProfile would never be removed.
			deleteProfile(profile)
			deleteClusterProfile(clusterProfile)
		})

	It("Paused ClusterProfile pauses its ClusterSummaries: a changed referenced ConfigMap is deployed only "+
		"once unpaused", Label("FV", "PULLMODE", "EXTENDED"), func() {

		oldNamespace := randomString()
		configMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
			fmt.Sprintf(devNamespace, oldNamespace))
		Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())

		Byf("Create a ClusterProfile referencing ConfigMap %s/%s matching Cluster %s/%s",
			configMap.Namespace, configMap.Name, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		clusterProfile.Spec.PolicyRefs = getConfigMapPolicyRefs(configMap)
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

		verifyClusterProfileMatches(clusterProfile)
		clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
			&clusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

		setPaused := func(paused bool) {
			updateClusterProfile(clusterProfile.Name, func(cp *configv1beta1.ClusterProfile) {
				cp.Annotations = getPausedAnnotations(paused)
			})
		}

		verifyPausedOwnerFreezesClusterSummary(clusterSummary, configMap, oldNamespace, setPaused)

		deleteClusterProfile(clusterProfile)
	})

	It("Paused Profile pauses its ClusterSummaries: a changed referenced ConfigMap is deployed only "+
		"once unpaused", Label("FV", "PULLMODE", "EXTENDED"), func() {

		oldNamespace := randomString()
		configMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
			fmt.Sprintf(devNamespace, oldNamespace))
		Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())

		Byf("Create a Profile referencing ConfigMap %s/%s matching Cluster %s/%s",
			configMap.Namespace, configMap.Name, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
		profile := getProfile(defaultNamespace, namePrefix, map[string]string{key: value})
		profile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		profile.Spec.PolicyRefs = getConfigMapPolicyRefs(configMap)
		Expect(k8sClient.Create(context.TODO(), profile)).To(Succeed())

		verifyProfileMatches(profile)
		clusterSummary := verifyClusterSummary(clusterops.ProfileLabelName, profile.Name,
			&profile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

		setPaused := func(paused bool) {
			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				currentProfile := &configv1beta1.Profile{}
				if err := k8sClient.Get(context.TODO(),
					types.NamespacedName{Namespace: profile.Namespace, Name: profile.Name}, currentProfile); err != nil {

					return err
				}
				currentProfile.Annotations = getPausedAnnotations(paused)
				return k8sClient.Update(context.TODO(), currentProfile)
			})
			Expect(err).To(BeNil())
		}

		verifyPausedOwnerFreezesClusterSummary(clusterSummary, configMap, oldNamespace, setPaused)

		deleteProfile(profile)
	})
})

// getPausedAnnotations returns the annotations of a Profile/ClusterProfile that is paused or not
func getPausedAnnotations(paused bool) map[string]string {
	if paused {
		return map[string]string{configv1beta1.ProfilePausedAnnotation: annotationTrueValue}
	}
	return map[string]string{}
}

// verifyPausedOwnerFreezesClusterSummary verifies that while the Profile/ClusterProfile owning clusterSummary
// is paused, the ClusterSummary does not act on a change of a referenced ConfigMap, and that it does once
// the owner is unpaused. setPaused pauses (or unpauses) the owner. configMap deploys a Namespace named
// deployedNamespace, and the ClusterSummary is expected to have deployed it already.
func verifyPausedOwnerFreezesClusterSummary(clusterSummary *configv1beta1.ClusterSummary,
	configMap *corev1.ConfigMap, deployedNamespace string, setPaused func(paused bool)) {

	Byf("Verifying ClusterSummary %s/%s deployed the Namespace %s", clusterSummary.Namespace, clusterSummary.Name,
		deployedNamespace)
	verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureResources)
	workloadClient, err := getKindWorkloadClusterKubeconfig()
	Expect(err).To(BeNil())
	Eventually(func() error {
		return workloadClient.Get(context.TODO(), types.NamespacedName{Name: deployedNamespace}, &corev1.Namespace{})
	}, timeout, pollingInterval).Should(BeNil())

	Byf("Pausing the owner of ClusterSummary %s/%s", clusterSummary.Namespace, clusterSummary.Name)
	setPaused(true)

	newNamespace := randomString()
	Byf("Changing ConfigMap %s/%s to deploy Namespace %s", configMap.Namespace, configMap.Name, newNamespace)
	currentConfigMap := &corev1.ConfigMap{}
	Expect(k8sClient.Get(context.TODO(),
		types.NamespacedName{Namespace: configMap.Namespace, Name: configMap.Name}, currentConfigMap)).To(Succeed())
	currentConfigMap = updateConfigMapWithPolicy(currentConfigMap, fmt.Sprintf(devNamespace, newNamespace))
	Expect(k8sClient.Update(context.TODO(), currentConfigMap)).To(Succeed())

	// The ConfigMap change reconciles the ClusterSummary, which must stop because its owner is paused
	Byf("Verifying ClusterSummary %s/%s reports its reconciliation is suspended", clusterSummary.Namespace,
		clusterSummary.Name)
	Eventually(func() bool {
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		err := k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)
		return err == nil && currentClusterSummary.Status.ReconciliationSuspended &&
			currentClusterSummary.Status.SuspensionReason != nil &&
			*currentClusterSummary.Status.SuspensionReason == ownerPausedReason
	}, timeout, pollingInterval).Should(BeTrue())

	Byf("Verifying the change is not deployed while the owner is paused")
	Consistently(func() bool {
		err := workloadClient.Get(context.TODO(), types.NamespacedName{Name: newNamespace}, &corev1.Namespace{})
		if !apierrors.IsNotFound(err) {
			return false
		}
		return workloadClient.Get(context.TODO(),
			types.NamespacedName{Name: deployedNamespace}, &corev1.Namespace{}) == nil
	}, timeout/4, pollingInterval).Should(BeTrue())

	Byf("Unpausing the owner of ClusterSummary %s/%s", clusterSummary.Namespace, clusterSummary.Name)
	setPaused(false)

	Byf("Verifying the change is deployed once the owner is unpaused")
	Eventually(func() error {
		return workloadClient.Get(context.TODO(), types.NamespacedName{Name: newNamespace}, &corev1.Namespace{})
	}, timeout, pollingInterval).Should(BeNil())
	Eventually(func() bool {
		err := workloadClient.Get(context.TODO(), types.NamespacedName{Name: deployedNamespace}, &corev1.Namespace{})
		return apierrors.IsNotFound(err)
	}, timeout, pollingInterval).Should(BeTrue())

	Byf("Verifying ClusterSummary %s/%s is not suspended anymore", clusterSummary.Namespace, clusterSummary.Name)
	Eventually(func() bool {
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		err := k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)
		return err == nil && !currentClusterSummary.Status.ReconciliationSuspended
	}, timeout, pollingInterval).Should(BeTrue())
}
