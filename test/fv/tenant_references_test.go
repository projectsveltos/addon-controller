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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	tenantDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: %s
  namespace: %s
spec:
  selector:
    matchLabels:
      app: nginx
  replicas: 1
  template:
    metadata:
      labels:
        app: nginx
    spec:
      containers:
      - name: nginx
        image: nginx:1.14.2
`
)

// A tenant is a ClusterProfile/Profile with the ServiceAccount labels. The resources it references
// are read as that ServiceAccount.
var _ = Describe("Tenant references", func() {
	const (
		namePrefix = "tenant-references-"
	)

	// createTenantServiceAccount creates a ServiceAccount in the namespace. It is given permission to
	// create Deployments (the resource the tests deploy in the management cluster) but not to read ConfigMaps.
	// Returns the Role, so a test can add the permission to read ConfigMaps.
	createTenantServiceAccount := func(namespace string) (*corev1.ServiceAccount, *rbacv1.Role) {
		tenantServiceAccount := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: namespace},
		}
		Expect(k8sClient.Create(context.TODO(), tenantServiceAccount)).To(Succeed())

		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: namespace},
			Rules: []rbacv1.PolicyRule{
				{
					APIGroups: []string{appsGroupName},
					Resources: []string{deploymentsResource},
					Verbs:     []string{"*"},
				},
			},
		}
		Expect(k8sClient.Create(context.TODO(), role)).To(Succeed())

		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: namespace},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacAuthGroup, Kind: "Role", Name: role.Name},
			Subjects: []rbacv1.Subject{
				{Kind: kindServiceAccount, Namespace: namespace, Name: tenantServiceAccount.Name},
			},
		}
		Expect(k8sClient.Create(context.TODO(), roleBinding)).To(Succeed())

		return tenantServiceAccount, role
	}

	allowReadingConfigMaps := func(role *rbacv1.Role) {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			currentRole := &rbacv1.Role{}
			Expect(k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: role.Namespace, Name: role.Name}, currentRole)).To(Succeed())
			currentRole.Rules = append(currentRole.Rules, rbacv1.PolicyRule{
				APIGroups: []string{""},
				Resources: []string{configMapsResource},
				Verbs:     []string{getVerb},
			})
			return k8sClient.Update(context.TODO(), currentRole)
		})
		Expect(err).To(BeNil())
	}

	verifyDeploymentNotCreated := func(namespace, name string) {
		Consistently(func() bool {
			err := k8sClient.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: name}, &appsv1.Deployment{})
			return err != nil && apierrors.IsNotFound(err)
		}, "20s", pollingInterval).Should(BeTrue())
	}

	verifyDeploymentCreated := func(namespace, name string) {
		Eventually(func() error {
			return k8sClient.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: name}, &appsv1.Deployment{})
		}, timeout, pollingInterval).Should(BeNil())
	}

	// The ConfigMap content is read as the tenant ServiceAccount: while the ServiceAccount cannot read
	// ConfigMaps nothing is deployed, once it can the Deployment is created.
	It("ClusterProfile: referenced ConfigMap is read as the ServiceAccount", Label("FV", "PULLMODE", "EXTENDED"), func() {
		tenantNamespace := defaultNamespace
		tenantServiceAccount, role := createTenantServiceAccount(tenantNamespace)

		deploymentName := randomString()
		configMapName := namePrefix + randomString()
		Byf("Create a ConfigMap %s/%s with a Deployment", defaultNamespace, configMapName)
		configMap := createConfigMapWithPolicy(defaultNamespace, configMapName,
			fmt.Sprintf(tenantDeployment, deploymentName, defaultNamespace))
		Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())

		Byf("Create a ClusterProfile for tenant %s/%s referencing the ConfigMap", tenantServiceAccount.Namespace,
			tenantServiceAccount.Name)
		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Labels = map[string]string{
			libsveltosv1beta1.ServiceAccountNameLabel:      tenantServiceAccount.Name,
			libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantServiceAccount.Namespace,
		}
		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		clusterProfile.Spec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Kind:           string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace:      configMap.Namespace,
				Name:           configMap.Name,
				DeploymentType: configv1beta1.DeploymentTypeLocal,
			},
		}
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

		verifyClusterProfileMatches(clusterProfile)
		clusterSummary := verifyClusterSummary(clusterops.ClusterProfileLabelName,
			clusterProfile.Name, &clusterProfile.Spec,
			kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())

		Byf("Verifying ClusterSummary reports the ServiceAccount cannot read the ConfigMap")
		verifyFeatureFailureContains(clusterSummary, libsveltosv1beta1.FeatureResources,
			"is forbidden", "configmaps", tenantServiceAccount.Name)
		verifyDeploymentNotCreated(defaultNamespace, deploymentName)

		Byf("Allow ServiceAccount %s/%s to read ConfigMaps", tenantServiceAccount.Namespace, tenantServiceAccount.Name)
		allowReadingConfigMaps(role)

		Byf("Verifying the Deployment is created once the ServiceAccount can read the ConfigMap")
		verifyDeploymentCreated(defaultNamespace, deploymentName)
		verifyFeatureStatusIsProvisioned(clusterSummary.Namespace, clusterSummary.Name, libsveltosv1beta1.FeatureResources)

		deleteClusterProfile(clusterProfile)
		Expect(k8sClient.Delete(context.TODO(), configMap)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), tenantServiceAccount)).To(Succeed())
	})

	// A Profile is namespaced: its ServiceAccount must be in the Profile namespace
	It("Profile: ServiceAccount of another namespace is rejected", Label("FV", "PULLMODE", "EXTENDED"), func() {
		tenantServiceAccount, role := createTenantServiceAccount(defaultNamespace)
		allowReadingConfigMaps(role)

		deploymentName := randomString()
		configMapName := namePrefix + randomString()
		Byf("Create a ConfigMap %s/%s with a Deployment", defaultNamespace, configMapName)
		configMap := createConfigMapWithPolicy(defaultNamespace, configMapName,
			fmt.Sprintf(tenantDeployment, deploymentName, defaultNamespace))
		Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())

		otherNamespace := randomString()
		Byf("Create a Profile in namespace %s with ServiceAccount %s/%s", defaultNamespace, otherNamespace,
			tenantServiceAccount.Name)
		profile := getProfile(defaultNamespace, namePrefix, map[string]string{key: value})
		profile.Labels = map[string]string{
			libsveltosv1beta1.ServiceAccountNameLabel:      tenantServiceAccount.Name,
			libsveltosv1beta1.ServiceAccountNamespaceLabel: otherNamespace,
		}
		profile.Spec.SyncMode = configv1beta1.SyncModeContinuous
		profile.Spec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Kind:           string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace:      configMap.Namespace,
				Name:           configMap.Name,
				DeploymentType: configv1beta1.DeploymentTypeLocal,
			},
		}
		Expect(k8sClient.Create(context.TODO(), profile)).To(Succeed())

		verifyProfileMatches(profile)

		Byf("Verifying ClusterSummary is blocked: ServiceAccount must be in the Profile namespace")
		Eventually(func() bool {
			clusterSummary, err := getClusterSummary(context.TODO(), clusterops.ProfileLabelName,
				profile.Name, kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName(), getClusterType())
			if err != nil || clusterSummary == nil || clusterSummary.Status.FailureMessage == nil {
				return false
			}
			return strings.Contains(*clusterSummary.Status.FailureMessage, "must reference a ServiceAccount in its own namespace")
		}, timeout, pollingInterval).Should(BeTrue())
		verifyDeploymentNotCreated(defaultNamespace, deploymentName)

		Byf("Fix the namespace label of Profile %s/%s", profile.Namespace, profile.Name)
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			currentProfile := &configv1beta1.Profile{}
			Expect(k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: profile.Namespace, Name: profile.Name}, currentProfile)).To(Succeed())
			currentProfile.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel] = tenantServiceAccount.Namespace
			return k8sClient.Update(context.TODO(), currentProfile)
		})
		Expect(err).To(BeNil())

		Byf("Verifying the Deployment is created once the ServiceAccount is in the Profile namespace")
		verifyDeploymentCreated(defaultNamespace, deploymentName)

		deleteProfile(profile)
		Expect(k8sClient.Delete(context.TODO(), configMap)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), tenantServiceAccount)).To(Succeed())
	})
})

// verifyFeatureFailureContains waits for the feature to report a failure message containing all of substrings
func verifyFeatureFailureContains(clusterSummary *configv1beta1.ClusterSummary, featureID libsveltosv1beta1.FeatureID,
	substrings ...string) {

	Eventually(func() bool {
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		err := k8sClient.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)
		if err != nil {
			return false
		}
		for i := range currentClusterSummary.Status.FeatureSummaries {
			fs := &currentClusterSummary.Status.FeatureSummaries[i]
			if fs.FeatureID != featureID || fs.FailureMessage == nil {
				continue
			}
			for _, substring := range substrings {
				if !strings.Contains(*fs.FailureMessage, substring) {
					return false
				}
			}
			return true
		}
		return false
	}, timeout, pollingInterval).Should(BeTrue())
}
