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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// A ClusterProfile deploys two Helm charts. The patches are templated with a value read from a ConfigMap
// referenced in templateResourceRefs. The ConfigMap is changed while the first chart is being deployed:
// the second chart must still end up with the new value.
// Previously the second chart was deployed with the old value, but the hash of the new value was stored
// in the status, so the next reconciliation found nothing to upgrade.
var _ = Describe("Helm patches changed during a deployment", func() {
	const (
		namePrefix     = "helm-patch-race-"
		versionsKey    = "Versions"
		versionsTagKey = "tag"
		annotationName = "image-tag"
		firstTag       = "v1"
		secondTag      = "v2"
		helmTimeout    = 10 * time.Minute
	)

	It("Deploys the new patch to the chart installed after the change", Label("NEW-FV"), func() {
		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      namePrefix + randomString(),
			},
			Data: map[string]string{versionsTagKey: firstTag},
		}
		Byf("Creating ConfigMap %s/%s with %s: %s", configMap.Namespace, configMap.Name, versionsTagKey, firstTag)
		Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())

		Byf("Create a ClusterProfile matching Cluster %s/%s", kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		clusterProfile.Spec.TemplateResourceRefs = []configv1beta1.TemplateResourceRef{
			{
				Identifier: versionsKey,
				Resource: corev1.ObjectReference{
					APIVersion: apiVersionV1,
					Kind:       "ConfigMap",
					Namespace:  configMap.Namespace,
					Name:       configMap.Name,
				},
			},
		}
		clusterProfile.Spec.Patches = []libsveltosv1beta1.Patch{
			{
				Target: &libsveltosv1beta1.PatchSelector{
					Kind:    kindDeployment,
					Group:   appsGroupName,
					Version: apiVersionV1,
				},
				Patch: `- op: add
  path: /metadata/annotations/` + annotationName + `
  value: "{{ (getResource "` + versionsKey + `").data.` + versionsTagKey + ` }}"`,
			},
		}
		// The first chart waits until its pods are ready: this keeps the deployment of the
		// first chart running long enough to change the ConfigMap in the middle of it.
		clusterProfile.Spec.HelmCharts = []configv1beta1.HelmChart{
			{
				RepositoryURL:    argocdRepoURL,
				RepositoryName:   argocdRepoName,
				ChartName:        argocdChartName,
				ChartVersion:     argocdChartVersion,
				ReleaseName:      argocdName,
				ReleaseNamespace: argocdName,
				HelmChartAction:  configv1beta1.HelmChartActionInstall,
				Options: &configv1beta1.HelmOptions{
					Wait:    true,
					Timeout: &metav1.Duration{Duration: helmTimeout},
				},
			},
			{
				RepositoryURL:    nginxIngressRepoURL,
				RepositoryName:   nginxIngressRepoName,
				ChartName:        nginxIngressChartName,
				ChartVersion:     nginxVersion292,
				ReleaseName:      nginxLatestRelease,
				ReleaseNamespace: nginxNamespace,
				HelmChartAction:  configv1beta1.HelmChartActionInstall,
				Options: &configv1beta1.HelmOptions{
					SkipSchemaValidation: true,
				},
			},
		}
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

		verifyClusterProfileMatches(clusterProfile)

		Byf("Getting client to access the workload cluster")
		workloadClient, err := getKindWorkloadClusterKubeconfig()
		Expect(err).To(BeNil())
		Expect(workloadClient).ToNot(BeNil())

		Byf("Waiting for the first chart to be installed: the first chart is now being deployed (waiting for its pods)")
		Eventually(func() bool {
			depl := &appsv1.Deployment{}
			err := workloadClient.Get(context.TODO(),
				types.NamespacedName{Namespace: argocdName, Name: argocdServerName}, depl)
			return err == nil
		}, timeout, pollingInterval).Should(BeTrue())

		Byf("Changing ConfigMap %s/%s to %s: %s while the first chart is being deployed",
			configMap.Namespace, configMap.Name, versionsTagKey, secondTag)
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			currentConfigMap := &corev1.ConfigMap{}
			getErr := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: configMap.Namespace, Name: configMap.Name}, currentConfigMap)
			if getErr != nil {
				return getErr
			}
			currentConfigMap.Data[versionsTagKey] = secondTag
			return k8sClient.Update(context.TODO(), currentConfigMap)
		})
		Expect(err).To(BeNil())

		Byf("Verifying the chart installed after the change has the new value in the workload cluster")
		Eventually(func() string {
			depl := getNginxDeployment(workloadClient)
			if depl == nil {
				return ""
			}
			return depl.Annotations[annotationName]
		}, timeout, pollingInterval).Should(Equal(secondTag))

		Byf("Verifying the first chart has the new value in the workload cluster")
		Eventually(func() string {
			depl := &appsv1.Deployment{}
			err := workloadClient.Get(context.TODO(),
				types.NamespacedName{Namespace: argocdName, Name: argocdServerName}, depl)
			if err != nil {
				return ""
			}
			return depl.Annotations[annotationName]
		}, timeout, pollingInterval).Should(Equal(secondTag))

		verifyClusterSummary(clusterops.ClusterProfileLabelName,
			clusterProfile.Name, &clusterProfile.Spec, kindWorkloadCluster.GetNamespace(),
			kindWorkloadCluster.GetName(), getClusterType())

		deleteClusterProfile(clusterProfile)

		Expect(k8sClient.Delete(context.TODO(), configMap)).To(Succeed())
	})
})
