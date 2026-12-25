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
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// This test runs in Serial because it makes the only workload cluster unreachable. The cluster is
// a CAPD cluster: the connection is cut by pausing the docker container of its load balancer, which
// is what Cluster API reports through the RemoteConnectionProbe condition.
var _ = Describe("CAPI Cluster connection down", Serial, func() {
	const (
		namePrefix                = "capi-connection-down-"
		clusterNotReadyMessage    = "cluster is not ready"
		loadBalancerContainerName = "%s-lb"
	)

	It("ClusterSet drops the cluster and ClusterSummary waits while RemoteConnectionProbe is false",
		Label("NEW-FV", "EXTENDED"), func() {
			if kindWorkloadCluster.GetKind() != "Cluster" {
				Skip("test requires a CAPI Cluster")
			}

			lbContainer := fmt.Sprintf(loadBalancerContainerName, kindWorkloadCluster.GetName())

			firstNamespaceName := randomString()
			Byf("Create a ConfigMap with Namespace %s", firstNamespaceName)
			configMap := createConfigMapWithPolicy(defaultNamespace, namePrefix+randomString(),
				fmt.Sprintf(devNamespace, firstNamespaceName))
			Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())

			Byf("Create a ClusterProfile matching Cluster %s/%s deploying ConfigMap %s/%s",
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), configMap.Namespace, configMap.Name)
			clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
			clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
			clusterProfile.Spec.PolicyRefs = []configv1beta1.PolicyRef{
				{
					Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					Namespace: configMap.Namespace,
					Name:      configMap.Name,
				},
			}
			Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())
			verifyClusterProfileMatches(clusterProfile)

			clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
				&clusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

			Byf("Verifying ClusterSummary %s/%s reports Resources as provisioned", clusterSummary.Namespace, clusterSummary.Name)
			verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureResources)

			Byf("Create a ClusterSet matching Cluster %s/%s, not referenced by any ClusterProfile",
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
			clusterSet := getClusterSet(namePrefix, map[string]string{key: value})
			clusterSet.Spec.MaxReplicas = 1
			Expect(k8sClient.Create(context.TODO(), clusterSet)).To(Succeed())
			verifyClusterSetMatches(clusterSet)

			Byf("Verifying ClusterSet %s selects the cluster", clusterSet.Name)
			Eventually(func() bool {
				return isClusterSelectedByClusterSet(clusterSet.Name)
			}, timeout, pollingInterval).Should(BeTrue())

			// Whatever happens next, the load balancer must not be left paused
			DeferCleanup(func() {
				_ = runDocker("unpause", lbContainer)
			})

			Byf("Pausing docker container %s to cut the connection to the cluster", lbContainer)
			Expect(runDocker("pause", lbContainer)).To(Succeed())

			Byf("Verifying Cluster %s/%s has RemoteConnectionProbe set to false",
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
			Eventually(isRemoteConnectionProbeFalse, timeout, pollingInterval).Should(BeTrue())

			Byf("Verifying ClusterSet %s does not select the cluster anymore", clusterSet.Name)
			Eventually(func() bool {
				return isClusterSelectedByClusterSet(clusterSet.Name)
			}, timeout, pollingInterval).Should(BeFalse())

			secondNamespaceName := randomString()
			Byf("Changing ConfigMap %s/%s to deploy Namespace %s", configMap.Namespace, configMap.Name, secondNamespaceName)
			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				currentConfigMap := &corev1.ConfigMap{}
				if err := k8sClient.Get(context.TODO(),
					types.NamespacedName{Namespace: configMap.Namespace, Name: configMap.Name}, currentConfigMap); err != nil {

					return err
				}
				currentConfigMap = updateConfigMapWithPolicy(currentConfigMap, fmt.Sprintf(devNamespace, secondNamespaceName))
				return k8sClient.Update(context.TODO(), currentConfigMap)
			})
			Expect(err).To(BeNil())

			Byf("Verifying ClusterSummary %s/%s reports it is waiting for the cluster", clusterSummary.Namespace, clusterSummary.Name)
			Eventually(func() bool {
				featureSummary := getResourcesFeatureSummary(clusterSummary.Namespace, clusterSummary.Name)
				return featureSummary != nil &&
					featureSummary.Status == libsveltosv1beta1.FeatureStatusFailed &&
					featureSummary.FailureMessage != nil &&
					strings.Contains(*featureSummary.FailureMessage, clusterNotReadyMessage)
			}, timeout, pollingInterval).Should(BeTrue())

			Byf("Unpausing docker container %s to restore the connection to the cluster", lbContainer)
			Expect(runDocker("unpause", lbContainer)).To(Succeed())

			Byf("Verifying Cluster %s/%s has RemoteConnectionProbe not false anymore",
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
			Eventually(func() bool {
				// Cluster API reconciles the Cluster (and refreshes RemoteConnectionProbe) when the probe fails,
				// not when it succeeds again: without another event the condition stays false until the next
				// resync (10 minutes by default). Touch the control plane Machine, which enqueues the Cluster.
				// The Cluster itself is not modified, so Sveltos can only react to the condition change.
				touchControlPlaneMachine()
				return !isRemoteConnectionProbeFalse()
			}, timeout, pollingInterval).Should(BeTrue())

			Byf("Verifying ClusterSummary %s/%s reports Resources as provisioned again", clusterSummary.Namespace, clusterSummary.Name)
			verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureResources)

			Byf("Verifying Namespace %s is created in the workload cluster", secondNamespaceName)
			workloadClient, err := getKindWorkloadClusterKubeconfig()
			Expect(err).To(BeNil())
			Eventually(func() error {
				currentNamespace := &corev1.Namespace{}
				return workloadClient.Get(context.TODO(), types.NamespacedName{Name: secondNamespaceName}, currentNamespace)
			}, timeout, pollingInterval).Should(BeNil())

			Byf("Verifying ClusterSet %s selects the cluster again", clusterSet.Name)
			Eventually(func() bool {
				return isClusterSelectedByClusterSet(clusterSet.Name)
			}, timeout, pollingInterval).Should(BeTrue())

			Byf("Delete ClusterSet %s", clusterSet.Name)
			currentClusterSet := &libsveltosv1beta1.ClusterSet{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSet.Name}, currentClusterSet)).To(Succeed())
			Expect(k8sClient.Delete(context.TODO(), currentClusterSet)).To(Succeed())

			deleteClusterProfile(clusterProfile)
		})
})

// runDocker runs the docker command with passed in arguments.
func runDocker(args ...string) error {
	output, err := exec.CommandContext(context.TODO(), "docker", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker %s failed: %w: %s", strings.Join(args, " "), err, string(output))
	}
	return nil
}

// touchControlPlaneMachine sets an annotation on the control plane Machines of the workload cluster.
// It is used to have Cluster API reconcile the Cluster.
func touchControlPlaneMachine() {
	machineList := &clusterv1.MachineList{}
	err := k8sClient.List(context.TODO(), machineList,
		client.InNamespace(kindWorkloadCluster.GetNamespace()),
		client.MatchingLabels{
			clusterv1.ClusterNameLabel:         kindWorkloadCluster.GetName(),
			clusterv1.MachineControlPlaneLabel: "",
		})
	Expect(err).To(BeNil())

	for i := range machineList.Items {
		machine := &machineList.Items[i]
		patch := client.MergeFrom(machine.DeepCopy())
		if machine.Annotations == nil {
			machine.Annotations = map[string]string{}
		}
		machine.Annotations["fv.projectsveltos.io/touched"] = time.Now().Format(time.RFC3339Nano)
		Expect(k8sClient.Patch(context.TODO(), machine, patch)).To(Succeed())
	}
}

// isRemoteConnectionProbeFalse returns true if the RemoteConnectionProbe condition of the CAPI Cluster is false.
func isRemoteConnectionProbeFalse() bool {
	currentCluster := &clusterv1.Cluster{}
	err := k8sClient.Get(context.TODO(),
		types.NamespacedName{Namespace: kindWorkloadCluster.GetNamespace(), Name: kindWorkloadCluster.GetName()},
		currentCluster)
	if err != nil {
		return false
	}
	return meta.IsStatusConditionFalse(currentCluster.Status.Conditions, clusterv1.ClusterRemoteConnectionProbeCondition)
}

// isClusterSelectedByClusterSet returns true if the workload cluster is in the ClusterSet Status.SelectedClusterRefs.
func isClusterSelectedByClusterSet(clusterSetName string) bool {
	currentClusterSet := &libsveltosv1beta1.ClusterSet{}
	err := k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSetName}, currentClusterSet)
	if err != nil {
		return false
	}

	for i := range currentClusterSet.Status.SelectedClusterRefs {
		ref := &currentClusterSet.Status.SelectedClusterRefs[i]
		if ref.Namespace == kindWorkloadCluster.GetNamespace() &&
			ref.Name == kindWorkloadCluster.GetName() &&
			ref.Kind == kindWorkloadCluster.GetKind() {

			return true
		}
	}
	return false
}

// getResourcesFeatureSummary returns the Resources FeatureSummary of the ClusterSummary, nil if not found.
func getResourcesFeatureSummary(clusterSummaryNamespace, clusterSummaryName string) *configv1beta1.FeatureSummary {
	currentClusterSummary := &configv1beta1.ClusterSummary{}
	err := k8sClient.Get(context.TODO(),
		types.NamespacedName{Namespace: clusterSummaryNamespace, Name: clusterSummaryName}, currentClusterSummary)
	if err != nil {
		return nil
	}

	for i := range currentClusterSummary.Status.FeatureSummaries {
		if currentClusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureResources {
			return &currentClusterSummary.Status.FeatureSummaries[i]
		}
	}
	return nil
}
