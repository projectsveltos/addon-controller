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
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// This test runs in the environment created by "make create-cluster-agentless-grouping": two kind
// clusters registered as SveltosClusters in the same namespace, both labeled with groupingClusterLabelKey.
// It is skipped when the second cluster is not registered.
const (
	spreadProfileCount = 4

	// How long the assignments are observed to verify nothing is moved
	assignmentObservationTime = 30 * time.Second
)

// spreadCluster is one of the two managed clusters
type spreadCluster struct {
	ref    types.NamespacedName
	client client.Client
}

// spreadProfile is a ClusterProfile referencing the ClusterSet. It deploys a Namespace.
type spreadProfile struct {
	clusterProfile *configv1beta1.ClusterProfile
	configMap      *corev1.ConfigMap
	namespaceName  string
}

var _ = Describe("ClusterSet with the Spread selection policy", Serial, func() {
	const namePrefix = "spread-"

	It("Spreads ClusterProfiles over the clusters of the set and reassigns them when a cluster is lost",
		Label("AGENTLESS-GROUPING", "SPREAD"), func() {
			first, second := getSpreadClusters()

			Byf("Create a ClusterSet with the Spread policy matching clusters %s and %s", first.ref.Name, second.ref.Name)
			clusterSet := getClusterSet(namePrefix, map[string]string{groupingClusterLabelKey: groupingClusterLabelValue})
			clusterSet.Spec.MaxReplicas = 1
			clusterSet.Spec.SelectionPolicy = libsveltosv1beta1.SelectionPolicySpread
			Expect(k8sClient.Create(context.TODO(), clusterSet)).To(Succeed())

			Byf("Verifying ClusterSet %s matches both clusters", clusterSet.Name)
			Eventually(func() bool {
				return len(getClusterSetStatus(clusterSet.Name).MatchingClusterRefs) == 2
			}, timeout, pollingInterval).Should(BeTrue())

			profiles := make([]*spreadProfile, 0, spreadProfileCount)
			for i := 0; i < spreadProfileCount; i++ {
				profiles = append(profiles, createSpreadProfile(namePrefix, clusterSet.Name))
			}

			Byf("Verifying the ClusterSet assigns one cluster to each of the %d ClusterProfiles, evenly", spreadProfileCount)
			verifyProfilesAssignedEvenly(clusterSet.Name, profiles, first, second, spreadProfileCount/2)
			Expect(getClusterSetStatus(clusterSet.Name).SelectedClusterRefs).To(BeEmpty())
			verifyProfilesDeployedToAssignedClusters(clusterSet.Name, profiles, first, second)

			// Whatever happens next, the label must be put back
			DeferCleanup(func() {
				setClusterGroupingLabel(second.ref, true)
			})

			Byf("Removing label from cluster %s so it is not selected by the ClusterSet anymore", second.ref.Name)
			setClusterGroupingLabel(second.ref, false)

			Byf("Verifying all ClusterProfiles are now assigned to cluster %s", first.ref.Name)
			Eventually(func() bool {
				return countProfilesPerCluster(clusterSet.Name, profiles)[first.ref.Name] == spreadProfileCount
			}, timeout, pollingInterval).Should(BeTrue())
			verifyProfilesDeployedToAssignedClusters(clusterSet.Name, profiles, first, second)

			Byf("Adding label back to cluster %s", second.ref.Name)
			setClusterGroupingLabel(second.ref, true)
			Eventually(func() bool {
				return len(getClusterSetStatus(clusterSet.Name).MatchingClusterRefs) == 2
			}, timeout, pollingInterval).Should(BeTrue())

			Byf("Verifying no ClusterProfile is moved back when the cluster is available again")
			Consistently(func() bool {
				return countProfilesPerCluster(clusterSet.Name, profiles)[first.ref.Name] == spreadProfileCount
			}, assignmentObservationTime, pollingInterval).Should(BeTrue())

			By("Updating ClusterSet maxReplicas to 2")
			updateClusterSetMaxReplicas(clusterSet.Name, 2)

			Byf("Verifying each ClusterProfile is now deployed to both clusters")
			verifyProfilesAssignedEvenly(clusterSet.Name, profiles, first, second, spreadProfileCount)
			verifyProfilesDeployedToAssignedClusters(clusterSet.Name, profiles, first, second)

			Byf("Deleting ClusterProfile %s releases its assignment", profiles[0].clusterProfile.Name)
			deleteSpreadProfile(profiles[0])
			Eventually(func() bool {
				_, found := getClusterSetStatusAssignments(clusterSet.Name)[profiles[0].clusterProfile.Name]
				return !found
			}, timeout, pollingInterval).Should(BeTrue())

			for i := 1; i < len(profiles); i++ {
				deleteSpreadProfile(profiles[i])
			}

			Byf("Deleting ClusterSet %s", clusterSet.Name)
			currentClusterSet := &libsveltosv1beta1.ClusterSet{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSet.Name}, currentClusterSet)).To(Succeed())
			Expect(k8sClient.Delete(context.TODO(), currentClusterSet)).To(Succeed())
		})
})

// getSpreadClusters returns the two managed clusters. The test is skipped when the second one is not registered.
func getSpreadClusters() (first, second *spreadCluster) {
	firstRef := types.NamespacedName{Namespace: kindWorkloadCluster.GetNamespace(), Name: kindWorkloadCluster.GetName()}
	secondRef := types.NamespacedName{Namespace: firstRef.Namespace, Name: groupingSecondClusterName}

	err := k8sClient.Get(context.TODO(), secondRef, &libsveltosv1beta1.SveltosCluster{})
	if apierrors.IsNotFound(err) {
		Skip(fmt.Sprintf("cluster %s is not registered", secondRef))
	}
	Expect(err).To(BeNil())

	firstClient, err := getKindWorkloadClusterKubeconfig()
	Expect(err).To(BeNil())
	secondClient, err := getClientFromKubeconfigFile(groupingSecondClusterKubeconfig)
	Expect(err).To(BeNil())

	return &spreadCluster{ref: firstRef, client: firstClient}, &spreadCluster{ref: secondRef, client: secondClient}
}

// createSpreadProfile creates a ClusterProfile referencing the ClusterSet (and not matching any cluster on its own)
// deploying a Namespace
func createSpreadProfile(namePrefix, clusterSetName string) *spreadProfile {
	namespaceName := randomString()
	configMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
		fmt.Sprintf(devNamespace, namespaceName))
	Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())

	clusterProfile := getClusterProfile(namePrefix, map[string]string{randomString(): randomString()})
	clusterProfile.Spec.SetRefs = []string{clusterSetName}
	clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
	clusterProfile.Spec.PolicyRefs = []configv1beta1.PolicyRef{
		{
			Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			Namespace: configMap.Namespace,
			Name:      configMap.Name,
		},
	}
	Byf("Create ClusterProfile %s deploying Namespace %s", clusterProfile.Name, namespaceName)
	Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

	return &spreadProfile{clusterProfile: clusterProfile, configMap: configMap, namespaceName: namespaceName}
}

func deleteSpreadProfile(profile *spreadProfile) {
	deleteClusterProfile(profile.clusterProfile)
	Expect(k8sClient.Delete(context.TODO(), profile.configMap)).To(Succeed())
}

func getClusterSetStatus(clusterSetName string) *libsveltosv1beta1.Status {
	clusterSet := &libsveltosv1beta1.ClusterSet{}
	Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSetName}, clusterSet)).To(Succeed())

	return &clusterSet.Status
}

// getClusterSetStatusAssignments returns, for each ClusterProfile with an entry in the ClusterSet status,
// the names of the clusters assigned to it
func getClusterSetStatusAssignments(clusterSetName string) map[string][]string {
	assignments := make(map[string][]string)

	status := getClusterSetStatus(clusterSetName)
	for i := range status.ConsumerAssignments {
		entry := &status.ConsumerAssignments[i]
		if entry.Kind != configv1beta1.ClusterProfileKind {
			continue
		}
		clusterNames := make([]string, 0, len(entry.ClusterRefs))
		for j := range entry.ClusterRefs {
			clusterNames = append(clusterNames, entry.ClusterRefs[j].Name)
		}
		slices.Sort(clusterNames)
		assignments[entry.Name] = clusterNames
	}

	return assignments
}

// countProfilesPerCluster returns, for each cluster, the number of profiles assigned to it
func countProfilesPerCluster(clusterSetName string, profiles []*spreadProfile) map[string]int {
	assignments := getClusterSetStatusAssignments(clusterSetName)

	count := make(map[string]int)
	for i := range profiles {
		for _, clusterName := range assignments[profiles[i].clusterProfile.Name] {
			count[clusterName]++
		}
	}

	return count
}

// verifyProfilesAssignedEvenly verifies the profiles are evenly distributed: each cluster is assigned
// to expectedPerCluster profiles
func verifyProfilesAssignedEvenly(clusterSetName string, profiles []*spreadProfile,
	first, second *spreadCluster, expectedPerCluster int) {

	Eventually(func() bool {
		count := countProfilesPerCluster(clusterSetName, profiles)
		return count[first.ref.Name] == expectedPerCluster && count[second.ref.Name] == expectedPerCluster
	}, timeout, pollingInterval).Should(BeTrue())
}

// verifyProfilesDeployedToAssignedClusters verifies each profile has a ClusterSummary, and its Namespace deployed,
// in the clusters assigned to it and only in those
func verifyProfilesDeployedToAssignedClusters(clusterSetName string, profiles []*spreadProfile,
	first, second *spreadCluster) {

	assignments := getClusterSetStatusAssignments(clusterSetName)

	for i := range profiles {
		profileName := profiles[i].clusterProfile.Name
		for _, cluster := range []*spreadCluster{first, second} {
			if slices.Contains(assignments[profileName], cluster.ref.Name) {
				verifyProfileDeployedToCluster(profiles[i], cluster)
			} else {
				verifyProfileNotDeployedToCluster(profiles[i], cluster)
			}
		}
	}
}

func verifyProfileDeployedToCluster(profile *spreadProfile, cluster *spreadCluster) {
	Byf("Verifying ClusterProfile %s is deployed to cluster %s", profile.clusterProfile.Name, cluster.ref.Name)

	var clusterSummary *configv1beta1.ClusterSummary
	Eventually(func() error {
		var err error
		clusterSummary, err = getClusterSummary(context.TODO(), clusterops.ClusterProfileLabelName,
			profile.clusterProfile.Name, cluster.ref.Namespace, cluster.ref.Name, string(libsveltosv1beta1.ClusterTypeSveltos))
		return err
	}, timeout, pollingInterval).Should(Succeed())
	verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureResources)

	Eventually(func() error {
		return cluster.client.Get(context.TODO(), types.NamespacedName{Name: profile.namespaceName}, &corev1.Namespace{})
	}, timeout, pollingInterval).Should(BeNil())
}

func verifyProfileNotDeployedToCluster(profile *spreadProfile, cluster *spreadCluster) {
	Byf("Verifying ClusterProfile %s is not deployed to cluster %s", profile.clusterProfile.Name, cluster.ref.Name)

	Eventually(func() bool {
		_, err := getClusterSummary(context.TODO(), clusterops.ClusterProfileLabelName,
			profile.clusterProfile.Name, cluster.ref.Namespace, cluster.ref.Name, string(libsveltosv1beta1.ClusterTypeSveltos))
		return apierrors.IsNotFound(err)
	}, timeout, pollingInterval).Should(BeTrue())

	Eventually(func() bool {
		err := cluster.client.Get(context.TODO(), types.NamespacedName{Name: profile.namespaceName}, &corev1.Namespace{})
		return apierrors.IsNotFound(err)
	}, timeout, pollingInterval).Should(BeTrue())
}

// setClusterGroupingLabel adds or removes the label matched by the ClusterSet from the SveltosCluster
func setClusterGroupingLabel(clusterRef types.NamespacedName, present bool) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		sveltosCluster := &libsveltosv1beta1.SveltosCluster{}
		if err := k8sClient.Get(context.TODO(), clusterRef, sveltosCluster); err != nil {
			return err
		}

		labels := sveltosCluster.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		if present {
			labels[groupingClusterLabelKey] = groupingClusterLabelValue
		} else {
			delete(labels, groupingClusterLabelKey)
		}
		sveltosCluster.SetLabels(labels)

		return k8sClient.Update(context.TODO(), sveltosCluster)
	})
	Expect(err).To(BeNil())
}

func updateClusterSetMaxReplicas(clusterSetName string, maxReplicas int) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		clusterSet := &libsveltosv1beta1.ClusterSet{}
		if err := k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSetName}, clusterSet); err != nil {
			return err
		}

		clusterSet.Spec.MaxReplicas = maxReplicas
		return k8sClient.Update(context.TODO(), clusterSet)
	})
	Expect(err).To(BeNil())
}
