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

package fv_test

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	// pendingHelmChartKind is the Kind of the PendingItem reported for a Helm chart
	pendingHelmChartKind = "HelmChart"

	// pendingKustomizePath is the path, in the kustomize ConfigMap created by Makefile, of the overlay deployed
	pendingKustomizePath = "./overlays/production/"
)

// While a cluster is paused its ClusterSummary does not deploy anything. Those tests verify the
// ClusterSummary tells what is pending (Status.PendingFeatures), item by item, for each feature.
// Each test deploys with the cluster not paused, pauses it, changes the configuration, verifies what
// is reported and finally either reverts the change or unpauses the cluster.
var _ = Describe("Paused cluster pending items", Serial, func() {
	const (
		namePrefix = "paused-items-"
	)

	BeforeEach(func() {
		// Whatever happens, never leave the cluster paused: it would break the tests running after
		DeferCleanup(func() {
			setClusterPausedField(false)
		})
	})

	It("Resources: reports which ConfigMap changed, was added or was removed", Label("FV", "PULLMODE", "EXTENDED"), func() {
		changedNamespace, removedNamespace, addedNamespace := randomString(), randomString(), randomString()

		Byf("Creating three ConfigMaps, each with a Namespace")
		changedConfigMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
			fmt.Sprintf(devNamespace, changedNamespace))
		unchangedConfigMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
			fmt.Sprintf(devNamespace, randomString()))
		removedConfigMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
			fmt.Sprintf(devNamespace, removedNamespace))
		addedConfigMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
			fmt.Sprintf(devNamespace, addedNamespace))
		for _, cm := range []*corev1.ConfigMap{changedConfigMap, unchangedConfigMap, removedConfigMap, addedConfigMap} {
			Expect(k8sClient.Create(context.TODO(), cm)).To(Succeed())
		}

		Byf("Creating a ClusterProfile referencing the first three ConfigMaps")
		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		clusterProfile.Spec.PolicyRefs = getConfigMapPolicyRefs(changedConfigMap, unchangedConfigMap, removedConfigMap)
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())
		verifyClusterProfileMatches(clusterProfile)
		clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
			&clusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

		Byf("Waiting for Resources to be deployed")
		verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureResources)

		Byf("Verifying the ConfigMaps the deployment depends on are recorded")
		Eventually(func() []string {
			return getRecordedReferenceNames(clusterSummary, libsveltosv1beta1.FeatureResources)
		}, timeout, pollingInterval).Should(ConsistOf(
			changedConfigMap.Name, unchangedConfigMap.Name, removedConfigMap.Name))

		Byf("Setting Cluster as paused")
		setClusterPausedField(true)

		Byf("Changing a ConfigMap, adding one to the references and removing one")
		currentConfigMap := &corev1.ConfigMap{}
		Expect(k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: changedConfigMap.Namespace, Name: changedConfigMap.Name}, currentConfigMap)).To(Succeed())
		currentConfigMap = updateConfigMapWithPolicy(currentConfigMap, fmt.Sprintf(devNamespace, randomString()))
		Expect(k8sClient.Update(context.TODO(), currentConfigMap)).To(Succeed())

		updateClusterProfile(clusterProfile.Name, func(cp *configv1beta1.ClusterProfile) {
			cp.Spec.PolicyRefs = getConfigMapPolicyRefs(changedConfigMap, unchangedConfigMap, addedConfigMap)
		})
		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterProfile.Name}, currentClusterProfile)).To(Succeed())
		verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
			&currentClusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

		Byf("Verifying only the ConfigMaps that changed are reported as pending")
		verifyPendingFeature(clusterSummary, libsveltosv1beta1.FeatureResources,
			configv1beta1.PendingReasonConfigurationChanged,
			configMapItem(changedConfigMap, configv1beta1.PendingChangeChanged),
			configMapItem(addedConfigMap, configv1beta1.PendingChangeAdded),
			configMapItem(removedConfigMap, configv1beta1.PendingChangeRemoved))

		Byf("Verifying nothing was deployed while paused")
		workloadClient, err := getKindWorkloadClusterKubeconfig()
		Expect(err).To(BeNil())
		Consistently(func() bool {
			err := workloadClient.Get(context.TODO(), types.NamespacedName{Name: addedNamespace}, &corev1.Namespace{})
			return apierrors.IsNotFound(err)
		}, timeout/4, pollingInterval).Should(BeTrue())

		Byf("Setting Cluster as unpaused")
		setClusterPausedField(false)

		Byf("Verifying the pending changes are deployed")
		Eventually(func() error {
			return workloadClient.Get(context.TODO(), types.NamespacedName{Name: addedNamespace}, &corev1.Namespace{})
		}, timeout, pollingInterval).Should(BeNil())
		Eventually(func() bool {
			err := workloadClient.Get(context.TODO(), types.NamespacedName{Name: removedNamespace}, &corev1.Namespace{})
			return apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())

		Byf("Verifying nothing is pending anymore and the ConfigMaps now deployed are recorded")
		verifyNoPendingFeature(clusterSummary)
		Eventually(func() []string {
			return getRecordedReferenceNames(clusterSummary, libsveltosv1beta1.FeatureResources)
		}, timeout, pollingInterval).Should(ConsistOf(
			changedConfigMap.Name, unchangedConfigMap.Name, addedConfigMap.Name))

		deleteClusterProfile(clusterProfile)
	})

	It("Resources: reports no item when only a profile setting changed", Label("FV", "PULLMODE", "EXTENDED"), func() {
		configMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
			fmt.Sprintf(devNamespace, randomString()))
		Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())

		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		clusterProfile.Spec.PolicyRefs = getConfigMapPolicyRefs(configMap)
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())
		verifyClusterProfileMatches(clusterProfile)
		clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
			&clusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())
		verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureResources)

		Byf("Setting Cluster as paused")
		setClusterPausedField(true)

		Byf("Changing a setting of the ClusterProfile: no referenced resource changes")
		updateClusterProfile(clusterProfile.Name, func(cp *configv1beta1.ClusterProfile) {
			cp.Spec.ContinueOnConflict = true
		})
		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterProfile.Name}, currentClusterProfile)).To(Succeed())
		verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
			&currentClusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

		Byf("Verifying the feature is pending, with no item but a message saying why")
		Eventually(func() bool {
			pending := getPendingFeature(clusterSummary, libsveltosv1beta1.FeatureResources)
			return pending != nil &&
				pending.Reason == configv1beta1.PendingReasonConfigurationChanged &&
				len(pending.Items) == 0 &&
				pending.Message != nil
		}, timeout, pollingInterval).Should(BeTrue())

		Byf("Reverting the change: nothing is pending anymore")
		updateClusterProfile(clusterProfile.Name, func(cp *configv1beta1.ClusterProfile) {
			cp.Spec.ContinueOnConflict = false
		})
		verifyNoPendingFeature(clusterSummary)

		Byf("Setting Cluster as unpaused")
		setClusterPausedField(false)

		deleteClusterProfile(clusterProfile)
	})

	It("Helm: reports which chart changed (version and values) or was removed", Label("FV", "PULLMODE", "EXTENDED"), func() {
		chart := configv1beta1.HelmChart{
			RepositoryURL:    kyvernoRepoURL,
			RepositoryName:   kyvernoNamespace,
			ChartName:        kyvernoChartName,
			ChartVersion:     kyvernoVersion391,
			ReleaseName:      kyvernoLatestRelease,
			ReleaseNamespace: kyvernoNamespace,
			HelmChartAction:  configv1beta1.HelmChartActionInstall,
		}
		chartItem := func(change configv1beta1.PendingChange) configv1beta1.PendingItem {
			return configv1beta1.PendingItem{
				Kind: pendingHelmChartKind, Namespace: chart.ReleaseNamespace, Name: chart.ReleaseName, Change: change,
			}
		}

		Byf("Creating a ClusterProfile deploying the chart")
		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		clusterProfile.Spec.HelmCharts = []configv1beta1.HelmChart{chart}
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())
		verifyClusterProfileMatches(clusterProfile)
		clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
			&clusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())
		verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureHelm)

		Byf("Setting Cluster as paused")
		setClusterPausedField(true)

		Byf("Changing chart version and values")
		changedChart := chart
		changedChart.ChartVersion = kyvernoVersion390
		changedChart.Values = "replicaCount: 2"
		updateClusterProfile(clusterProfile.Name, func(cp *configv1beta1.ClusterProfile) {
			cp.Spec.HelmCharts = []configv1beta1.HelmChart{changedChart}
		})

		Byf("Verifying the chart is reported with what changed")
		Eventually(func() bool {
			pending := getPendingFeature(clusterSummary, libsveltosv1beta1.FeatureHelm)
			if pending == nil || pending.Reason != configv1beta1.PendingReasonConfigurationChanged ||
				len(pending.Items) != 1 {

				return false
			}
			item := pending.Items[0]
			return item.Kind == pendingHelmChartKind && item.Namespace == chart.ReleaseNamespace &&
				item.Name == chart.ReleaseName && item.Change == configv1beta1.PendingChangeChanged &&
				containsAll(item.Detail, "version: ", kyvernoVersion390, "values changed")
		}, timeout, pollingInterval).Should(BeTrue())

		Byf("Removing the chart from the ClusterProfile")
		updateClusterProfile(clusterProfile.Name, func(cp *configv1beta1.ClusterProfile) {
			cp.Spec.HelmCharts = nil
		})

		Byf("Verifying the chart is reported as to be removed")
		verifyPendingFeature(clusterSummary, libsveltosv1beta1.FeatureHelm,
			configv1beta1.PendingReasonPendingRemoval, chartItem(configv1beta1.PendingChangeRemoved))

		Byf("Putting the chart back as it was deployed: nothing is pending anymore")
		updateClusterProfile(clusterProfile.Name, func(cp *configv1beta1.ClusterProfile) {
			cp.Spec.HelmCharts = []configv1beta1.HelmChart{chart}
		})
		verifyNoPendingFeature(clusterSummary)

		Byf("Setting Cluster as unpaused")
		setClusterPausedField(false)

		deleteClusterProfile(clusterProfile)
	})

	It("Kustomize: reports the kustomization to be redeployed when its values change", Label("FV", "PULLMODE", "EXTENDED"), func() {
		const kustomizeConfigMapName = "kustomize"

		Byf("Verifying ConfigMap kustomize exists. It is created by Makefile")
		kustomizeConfigMap := &corev1.ConfigMap{}
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Namespace: defaultNamespace, Name: kustomizeConfigMapName},
			kustomizeConfigMap)).To(Succeed())

		valuesNamespace := randomString()
		Expect(k8sClient.Create(context.TODO(),
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: valuesNamespace}})).To(Succeed())
		labelsValues := `customLabels:
  %s: "%s"`
		valuesConfigMap := createConfigMapWithPolicy(valuesNamespace, randomString(), fmt.Sprintf(labelsValues, "team", "blue"))
		Expect(k8sClient.Create(context.TODO(), valuesConfigMap)).To(Succeed())

		Byf("Creating a ClusterProfile with a kustomization taking its values from a ConfigMap")
		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		clusterProfile.Spec.KustomizationRefs = []configv1beta1.KustomizationRef{
			{
				Kind:            string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace:       defaultNamespace,
				Name:            kustomizeConfigMapName,
				Path:            pendingKustomizePath,
				TargetNamespace: randomString(),
				ValuesFrom: []configv1beta1.ValueFrom{
					{
						Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						Namespace: valuesConfigMap.Namespace,
						Name:      valuesConfigMap.Name,
					},
				},
			},
		}
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())
		verifyClusterProfileMatches(clusterProfile)
		clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
			&clusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())
		verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureKustomize)

		Byf("Verifying the ConfigMap the deployment depends on is recorded")
		Eventually(func() []string {
			return getRecordedReferenceNames(clusterSummary, libsveltosv1beta1.FeatureKustomize)
		}, timeout, pollingInterval).Should(ConsistOf(kustomizeConfigMapName))

		Byf("Setting Cluster as paused")
		setClusterPausedField(true)

		Byf("Changing the values")
		currentValuesConfigMap := &corev1.ConfigMap{}
		Expect(k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: valuesConfigMap.Namespace, Name: valuesConfigMap.Name}, currentValuesConfigMap)).To(Succeed())
		currentValuesConfigMap = updateConfigMapWithPolicy(currentValuesConfigMap, fmt.Sprintf(labelsValues, "team", "red"))
		Expect(k8sClient.Update(context.TODO(), currentValuesConfigMap)).To(Succeed())

		Byf("Verifying the kustomization is reported as changed")
		verifyPendingFeature(clusterSummary, libsveltosv1beta1.FeatureKustomize,
			configv1beta1.PendingReasonConfigurationChanged,
			configMapItem(kustomizeConfigMap, configv1beta1.PendingChangeChanged))

		Byf("Reverting the values: nothing is pending anymore")
		Expect(k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: valuesConfigMap.Namespace, Name: valuesConfigMap.Name}, currentValuesConfigMap)).To(Succeed())
		currentValuesConfigMap = updateConfigMapWithPolicy(currentValuesConfigMap, fmt.Sprintf(labelsValues, "team", "blue"))
		Expect(k8sClient.Update(context.TODO(), currentValuesConfigMap)).To(Succeed())
		verifyNoPendingFeature(clusterSummary)

		Byf("Setting Cluster as unpaused")
		setClusterPausedField(false)

		deleteClusterProfile(clusterProfile)
	})
})

// getConfigMapPolicyRefs returns a PolicyRef for each ConfigMap
func getConfigMapPolicyRefs(configMaps ...*corev1.ConfigMap) []configv1beta1.PolicyRef {
	policyRefs := make([]configv1beta1.PolicyRef, 0, len(configMaps))
	for _, cm := range configMaps {
		policyRefs = append(policyRefs, configv1beta1.PolicyRef{
			Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			Namespace: cm.Namespace,
			Name:      cm.Name,
		})
	}

	return policyRefs
}

// configMapItem returns the PendingItem expected for configMap
func configMapItem(configMap *corev1.ConfigMap, change configv1beta1.PendingChange) configv1beta1.PendingItem {
	return configv1beta1.PendingItem{
		Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
		Namespace: configMap.Namespace,
		Name:      configMap.Name,
		Change:    change,
	}
}

// updateClusterProfile applies mutate to the ClusterProfile, retrying on conflict
func updateClusterProfile(name string, mutate func(clusterProfile *configv1beta1.ClusterProfile)) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentClusterProfile := &configv1beta1.ClusterProfile{}
		if err := k8sClient.Get(context.TODO(), types.NamespacedName{Name: name}, currentClusterProfile); err != nil {
			return err
		}
		mutate(currentClusterProfile)
		return k8sClient.Update(context.TODO(), currentClusterProfile)
	})
	Expect(err).To(BeNil())
}

// getPendingFeature returns the PendingFeature reported for featureID, nil if there is none
func getPendingFeature(clusterSummary *configv1beta1.ClusterSummary,
	featureID libsveltosv1beta1.FeatureID) *configv1beta1.PendingFeature {

	currentClusterSummary := &configv1beta1.ClusterSummary{}
	err := k8sClient.Get(context.TODO(),
		types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)
	if err != nil {
		return nil
	}

	for i := range currentClusterSummary.Status.PendingFeatures {
		if currentClusterSummary.Status.PendingFeatures[i].FeatureID == featureID {
			return &currentClusterSummary.Status.PendingFeatures[i]
		}
	}

	return nil
}

// verifyPendingFeature verifies featureID is reported as pending, with reason and exactly the items passed in
func verifyPendingFeature(clusterSummary *configv1beta1.ClusterSummary, featureID libsveltosv1beta1.FeatureID,
	reason configv1beta1.PendingFeatureReason, items ...configv1beta1.PendingItem) {

	Eventually(func() *configv1beta1.PendingFeature {
		return getPendingFeature(clusterSummary, featureID)
	}, timeout, pollingInterval).Should(And(
		Not(BeNil()),
		HaveField("Reason", reason),
		HaveField("Items", ConsistOf(items)),
		HaveField("ItemsTruncated", false),
	))
}

// verifyNoPendingFeature verifies the ClusterSummary does not report any pending feature
func verifyNoPendingFeature(clusterSummary *configv1beta1.ClusterSummary) {
	Eventually(func() bool {
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		err := k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)
		return err == nil && len(currentClusterSummary.Status.PendingFeatures) == 0
	}, timeout, pollingInterval).Should(BeTrue())
}

// getRecordedReferenceNames returns the names of the resources the last deployment of featureID depends on.
// Returns nil if they were not recorded.
func getRecordedReferenceNames(clusterSummary *configv1beta1.ClusterSummary,
	featureID libsveltosv1beta1.FeatureID) []string {

	currentClusterSummary := &configv1beta1.ClusterSummary{}
	err := k8sClient.Get(context.TODO(),
		types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)
	if err != nil {
		return nil
	}

	for i := range currentClusterSummary.Status.FeatureSummaries {
		featureSummary := &currentClusterSummary.Status.FeatureSummaries[i]
		if featureSummary.FeatureID != featureID || !featureSummary.ReferencesRecorded {
			continue
		}

		names := make([]string, 0, len(featureSummary.ReferenceHashes))
		for j := range featureSummary.ReferenceHashes {
			names = append(names, featureSummary.ReferenceHashes[j].Name)
		}
		return names
	}

	return nil
}

// containsAll returns true if s contains every one of the substrings
func containsAll(s string, substrings ...string) bool {
	for _, substring := range substrings {
		if !strings.Contains(s, substring) {
			return false
		}
	}

	return true
}
