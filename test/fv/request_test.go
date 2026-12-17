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

package fv_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	requestNamespace = `apiVersion: v1
kind: Namespace
metadata:
  name: %s
  labels:
    name: fv`

	requestNamespaceWithEnvLabel = `apiVersion: v1
kind: Namespace
metadata:
  name: %s
  labels:
    name: fv
    env: prod`
)

var _ = Describe("Request", func() {
	const (
		namePrefix = "request-"
	)

	// A client changes what is deployed and then sets a new value for the request annotation. Once the ClusterSummary
	// reports that value in Status.LastHandledRequest, what the client asked is deployed.
	It("ClusterSummary reports the request only once it deployed the latest configuration",
		Label("NEW-FV"), func() {
			firstNamespaceName := randomString()
			secondNamespaceName := randomString()

			configMapNs := randomString()
			Byf("Create configMap's namespace %s", configMapNs)
			Expect(k8sClient.Create(context.TODO(),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: configMapNs}})).To(Succeed())

			Byf("Create a configMap with a Namespace")
			firstConfigMap := createConfigMapWithPolicy(configMapNs, namePrefix+randomString(),
				fmt.Sprintf(requestNamespace, firstNamespaceName))
			Expect(k8sClient.Create(context.TODO(), firstConfigMap)).To(Succeed())

			Byf("Create a second configMap with a Namespace")
			secondConfigMap := createConfigMapWithPolicy(configMapNs, namePrefix+randomString(),
				fmt.Sprintf(requestNamespace, secondNamespaceName))
			Expect(k8sClient.Create(context.TODO(), secondConfigMap)).To(Succeed())

			Byf("Create a ClusterProfile matching Cluster %s/%s referencing the first ConfigMap",
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
			clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
			clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
			clusterProfile.Spec.PolicyRefs = []configv1beta1.PolicyRef{
				{
					Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					Namespace: firstConfigMap.Namespace,
					Name:      firstConfigMap.Name,
				},
			}
			Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

			verifyClusterProfileMatches(clusterProfile)

			clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName,
				clusterProfile.Name, &clusterProfile.Spec,
				kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

			Byf("Verifying ClusterSummary %s status is set to Deployed for Resources feature", clusterSummary.Name)
			verifyFeatureStatusIsProvisioned(kindWorkloadCluster.GetNamespace(), clusterSummary.Name,
				libsveltosv1beta1.FeatureResources)

			Byf("Getting client to access the workload cluster")
			workloadClient, err := getKindWorkloadClusterKubeconfig()
			Expect(err).To(BeNil())
			Expect(workloadClient).ToNot(BeNil())

			By("Changing the content of the referenced ConfigMap, then setting a request on the ClusterProfile")
			currentConfigMap := &corev1.ConfigMap{}
			Expect(k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: firstConfigMap.Namespace, Name: firstConfigMap.Name},
				currentConfigMap)).To(Succeed())
			currentConfigMap = updateConfigMapWithPolicy(currentConfigMap,
				fmt.Sprintf(requestNamespaceWithEnvLabel, firstNamespaceName))
			Expect(k8sClient.Update(context.TODO(), currentConfigMap)).To(Succeed())

			firstRequest := randomString()
			setClusterProfileRequest(clusterProfile.Name, firstRequest, nil)

			Byf("Verifying ClusterSummary %s reports request %s", clusterSummary.Name, firstRequest)
			verifyClusterSummaryHandledRequest(clusterSummary, firstRequest)

			// The ClusterSummary reported the request: the change of the ConfigMap must be deployed already,
			// do not wait for it.
			Byf("Verifying the change of the referenced ConfigMap is already deployed")
			currentNamespace := &corev1.Namespace{}
			Expect(workloadClient.Get(context.TODO(),
				types.NamespacedName{Name: firstNamespaceName}, currentNamespace)).To(Succeed())
			Expect(currentNamespace.Labels).To(HaveKeyWithValue("env", "prod"))

			By("Changing the spec of the ClusterProfile (it references a second ConfigMap) and setting a request")
			secondRequest := randomString()
			setClusterProfileRequest(clusterProfile.Name, secondRequest, func(spec *configv1beta1.Spec) {
				spec.PolicyRefs = append(spec.PolicyRefs, configv1beta1.PolicyRef{
					Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
					Namespace: secondConfigMap.Namespace,
					Name:      secondConfigMap.Name,
				})
			})

			Byf("Verifying ClusterSummary %s reports request %s", clusterSummary.Name, secondRequest)
			verifyClusterSummaryHandledRequest(clusterSummary, secondRequest)

			Byf("Verifying the change of the spec is already deployed")
			Expect(workloadClient.Get(context.TODO(),
				types.NamespacedName{Name: secondNamespaceName}, &corev1.Namespace{})).To(Succeed())

			deleteClusterProfile(clusterProfile)

			Byf("Verifying Namespaces are removed in the workload cluster")
			for _, namespaceName := range []string{firstNamespaceName, secondNamespaceName} {
				Eventually(func() bool {
					ns := &corev1.Namespace{}
					getErr := workloadClient.Get(context.TODO(), types.NamespacedName{Name: namespaceName}, ns)
					if getErr != nil {
						return apierrors.IsNotFound(getErr)
					}
					return !ns.DeletionTimestamp.IsZero()
				}, timeout, pollingInterval).Should(BeTrue())
			}
		})
})

// setClusterProfileRequest sets the request annotation on the ClusterProfile. If modifySpec is not nil, the spec is changed
// in the same update: a client changes what is deployed and then sets the request.
func setClusterProfileRequest(clusterProfileName, request string, modifySpec func(spec *configv1beta1.Spec)) {
	Eventually(func() error {
		currentClusterProfile := &configv1beta1.ClusterProfile{}
		err := k8sClient.Get(context.TODO(), client.ObjectKey{Name: clusterProfileName}, currentClusterProfile)
		if err != nil {
			return err
		}

		if modifySpec != nil {
			modifySpec(&currentClusterProfile.Spec)
		}
		if currentClusterProfile.Annotations == nil {
			currentClusterProfile.Annotations = map[string]string{}
		}
		currentClusterProfile.Annotations[configv1beta1.ProfileRequestAnnotation] = request

		return k8sClient.Update(context.TODO(), currentClusterProfile)
	}, timeout, pollingInterval).Should(Succeed())
}

// verifyClusterSummaryHandledRequest verifies the request is copied to the ClusterSummary and the ClusterSummary reports
// it handled it.
func verifyClusterSummaryHandledRequest(clusterSummary *configv1beta1.ClusterSummary, request string) {
	Eventually(func() error {
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		err := k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)
		if err != nil {
			return err
		}

		if currentClusterSummary.Annotations[configv1beta1.ProfileRequestAnnotation] != request {
			return fmt.Errorf("request annotation not copied yet: %q", currentClusterSummary.Annotations[configv1beta1.ProfileRequestAnnotation])
		}
		if currentClusterSummary.Status.LastHandledRequest != request {
			return fmt.Errorf("request not handled yet: %q", currentClusterSummary.Status.LastHandledRequest)
		}

		return nil
	}, timeout, pollingInterval).Should(Succeed())
}
