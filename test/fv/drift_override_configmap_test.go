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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	// driftDetectionOverrideAnnotation, set on the cluster, references the ConfigMap with the patches
	// to apply to the drift-detection-manager Deployment of that cluster
	driftDetectionOverrideAnnotation = "driftdetection.projectsveltos.io/config-override-ref"

	driftDetectionManagerName      = "drift-detection-manager"
	driftDetectionManagerContainer = "manager"

	// driftDetectionManagerOverridePatch changes the memory limit of the drift-detection-manager container
	driftDetectionManagerOverridePatch = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: drift-detection-manager
  namespace: %s
spec:
  template:
    spec:
      containers:
      - name: ` + driftDetectionManagerContainer + `
        resources:
          limits:
            memory: %s`
)

// This test changes an annotation of the cluster and the drift-detection-manager Deployment of that
// cluster: it must not run in parallel with any other test.
var _ = Describe("Drift detection manager per-cluster override", Serial, func() {
	const namePrefix = "ddm-override-"

	It("Redeploys drift-detection-manager when the content of the override ConfigMap changes",
		Label("FV", "EXTENDED"), func() {
			agentless := isAgentLessMode()
			if agentless && getAgentClustersPerInstance() > 1 {
				Skip("drift-detection-manager serves a group of clusters: the per-cluster override is ignored")
			}

			workloadClient, err := getKindWorkloadClusterKubeconfig()
			Expect(err).To(BeNil())

			const (
				initialMemoryLimit = "600Mi"
				updatedMemoryLimit = "900Mi"
			)

			overrideConfigMap := createConfigMapWithPolicy(kindWorkloadCluster.GetNamespace(), namePrefix+randomString())
			overrideConfigMap.Data = map[string]string{
				"patch": fmt.Sprintf(driftDetectionManagerOverridePatch, sveltosNamespace, initialMemoryLimit),
			}
			Byf("Creating ConfigMap %s/%s overriding the drift-detection-manager memory limit to %s",
				overrideConfigMap.Namespace, overrideConfigMap.Name, initialMemoryLimit)
			Expect(k8sClient.Create(context.TODO(), overrideConfigMap)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(context.TODO(), overrideConfigMap))).To(Succeed())
			})

			Byf("Setting annotation %s: %s on cluster %s/%s", driftDetectionOverrideAnnotation,
				overrideConfigMap.Name, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
			setAnnotationOnCluster(driftDetectionOverrideAnnotation, overrideConfigMap.Name)
			DeferCleanup(func() {
				removeAnnotationFromWorkloadCluster(driftDetectionOverrideAnnotation)
			})

			Byf("Create a ClusterProfile matching Cluster %s/%s",
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
			clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
			clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuousWithDriftDetection

			// A ClusterRole is the quickest thing to deploy: the profile only needs to start
			// drift-detection-manager
			clusterRoleName := randomString()
			policyNamespace := randomString()
			Expect(k8sClient.Create(context.TODO(), &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: policyNamespace}})).To(Succeed())
			policyConfigMap := createConfigMapWithPolicy(policyNamespace, namePrefix+randomString(),
				fmt.Sprintf(updateClusterRole, clusterRoleName))
			Expect(k8sClient.Create(context.TODO(), policyConfigMap)).To(Succeed())
			clusterProfile.Spec.PolicyRefs = []configv1beta1.PolicyRef{
				{
					Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					Namespace: policyConfigMap.Namespace,
					Name:      policyConfigMap.Name,
				},
			}
			Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

			verifyClusterProfileMatches(clusterProfile)

			clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName, clusterProfile.Name,
				&clusterProfile.Spec, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

			Byf("Verifying ClusterRole %s is created in the workload cluster", clusterRoleName)
			Eventually(func() error {
				return workloadClient.Get(context.TODO(), types.NamespacedName{Name: clusterRoleName}, &rbacv1.ClusterRole{})
			}, timeout, pollingInterval).Should(Succeed())

			verifyFeatureStatusIsProvisioned(kindWorkloadCluster.GetNamespace(), clusterSummary.Name,
				libsveltosv1beta1.FeatureResources)

			verifyDriftDetectionManagerDeployment(workloadClient)
			verifyDriftDetectionManagerMemoryLimit(workloadClient, agentless, initialMemoryLimit)

			Byf("Changing only the content of ConfigMap %s/%s: memory limit %s",
				overrideConfigMap.Namespace, overrideConfigMap.Name, updatedMemoryLimit)
			updateOverrideConfigMap(overrideConfigMap, updatedMemoryLimit)
			verifyDriftDetectionManagerMemoryLimit(workloadClient, agentless, updatedMemoryLimit)

			Byf("Reverting the content of ConfigMap %s/%s: memory limit %s",
				overrideConfigMap.Namespace, overrideConfigMap.Name, initialMemoryLimit)
			updateOverrideConfigMap(overrideConfigMap, initialMemoryLimit)
			verifyDriftDetectionManagerMemoryLimit(workloadClient, agentless, initialMemoryLimit)

			deleteClusterProfile(clusterProfile)
		})
})

func updateOverrideConfigMap(overrideConfigMap *corev1.ConfigMap, memoryLimit string) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &corev1.ConfigMap{}
		if err := k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: overrideConfigMap.Namespace, Name: overrideConfigMap.Name}, current); err != nil {
			return err
		}
		current.Data["patch"] = fmt.Sprintf(driftDetectionManagerOverridePatch, sveltosNamespace, memoryLimit)
		return k8sClient.Update(context.TODO(), current)
	})
	Expect(err).To(BeNil())
}

func removeAnnotationFromWorkloadCluster(annotationKey string) {
	var currentCluster client.Object
	if kindWorkloadCluster.GetKind() == libsveltosv1beta1.SveltosClusterKind {
		currentCluster = &libsveltosv1beta1.SveltosCluster{}
	} else {
		currentCluster = &clusterv1.Cluster{}
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: kindWorkloadCluster.GetNamespace(), Name: kindWorkloadCluster.GetName()},
			currentCluster); err != nil {
			return err
		}
		annotations := currentCluster.GetAnnotations()
		delete(annotations, annotationKey)
		currentCluster.SetAnnotations(annotations)
		return k8sClient.Update(context.TODO(), currentCluster)
	})
	Expect(err).To(BeNil())
}

// getDriftDetectionManagerDeployment returns the drift-detection-manager Deployment of the workload cluster
// and the client to use to reach it and its pods: the management cluster in agentless mode,
// the workload cluster otherwise.
func getDriftDetectionManagerDeployment(workloadClient client.Client, agentless bool) (*appsv1.Deployment, client.Client, error) {
	if !agentless {
		depl := &appsv1.Deployment{}
		err := workloadClient.Get(context.TODO(),
			types.NamespacedName{Namespace: sveltosNamespace, Name: driftDetectionManagerName}, depl)
		return depl, workloadClient, err
	}

	depls := &appsv1.DeploymentList{}
	err := k8sClient.List(context.TODO(), depls, client.MatchingLabels{
		clusterNameKey:           kindWorkloadCluster.GetName(),
		clusterNamespaceLabelKey: kindWorkloadCluster.GetNamespace(),
	})
	if err != nil {
		return nil, nil, err
	}
	if len(depls.Items) != 1 {
		return nil, nil, fmt.Errorf("expected 1 drift-detection-manager deployment, got %d", len(depls.Items))
	}
	return &depls.Items[0], k8sClient, nil
}

// verifyDriftDetectionManagerMemoryLimit verifies the Deployment has been rolled out with the memory limit and
// the only running pod has it: drift-detection-manager is not just reconfigured on paper.
func verifyDriftDetectionManagerMemoryLimit(workloadClient client.Client, agentless bool, memoryLimit string) {
	Byf("Verifying drift-detection-manager memory limit is %s", memoryLimit)
	Eventually(func() error {
		depl, c, err := getDriftDetectionManagerDeployment(workloadClient, agentless)
		if err != nil {
			return err
		}

		if limit := getManagerMemoryLimit(depl.Spec.Template.Spec.Containers); limit != memoryLimit {
			return fmt.Errorf("deployment %s/%s memory limit is %q, expected %q",
				depl.Namespace, depl.Name, limit, memoryLimit)
		}

		if depl.Spec.Replicas == nil || depl.Status.ObservedGeneration < depl.Generation ||
			depl.Status.Replicas != *depl.Spec.Replicas || depl.Status.ReadyReplicas != *depl.Spec.Replicas {

			return fmt.Errorf("deployment %s/%s rollout not complete: %#v", depl.Namespace, depl.Name, depl.Status)
		}

		pods := &corev1.PodList{}
		if err := c.List(context.TODO(), pods, client.InNamespace(depl.Namespace),
			client.MatchingLabels(depl.Spec.Selector.MatchLabels)); err != nil {
			return err
		}
		if len(pods.Items) != 1 {
			return fmt.Errorf("expected 1 drift-detection-manager pod, got %d", len(pods.Items))
		}
		if limit := getManagerMemoryLimit(pods.Items[0].Spec.Containers); limit != memoryLimit {
			return fmt.Errorf("pod %s memory limit is %q, expected %q", pods.Items[0].Name, limit, memoryLimit)
		}
		return nil
	}, timeout, pollingInterval).Should(Succeed())
}

func getManagerMemoryLimit(containers []corev1.Container) string {
	for i := range containers {
		if containers[i].Name == driftDetectionManagerContainer {
			return containers[i].Resources.Limits.Memory().String()
		}
	}
	return ""
}
