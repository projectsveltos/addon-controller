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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// A ClusterProfile/ClusterSet with restrictToAccessibleClusters and the ServiceAccount labels only
// matches the clusters the ServiceAccount can get: Kubernetes RBAC in the management cluster decides.
var _ = Describe("Restrict to accessible clusters", func() {
	const (
		namePrefix              = "restrict-accessible-"
		reevaluateAnnotation    = "fv.projectsveltos.io/reevaluate"
		clusterProfileFinalizer = configv1beta1.ClusterProfileFinalizer
	)

	// getClusterGroupAndResource returns the API group and resource of the workload cluster
	getClusterGroupAndResource := func() (group, resource string) {
		if kindWorkloadCluster.GetKind() == libsveltosv1beta1.SveltosClusterKind {
			return libsveltosv1beta1.GroupVersion.Group, "sveltosclusters"
		}
		return "cluster.x-k8s.io", "clusters"
	}

	// touch changes an annotation so the object is reconciled right away: permissions are otherwise only
	// re-evaluated periodically
	touch := func(obj client.Object) {
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			Expect(k8sClient.Get(context.TODO(), client.ObjectKeyFromObject(obj), obj)).To(Succeed())
			annotations := obj.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations[reevaluateAnnotation] = randomString()
			obj.SetAnnotations(annotations)
			return k8sClient.Update(context.TODO(), obj)
		})
		Expect(err).To(BeNil())
	}

	// isMatching returns true if the workload cluster is in refs
	isMatching := func(refs []corev1.ObjectReference) bool {
		for i := range refs {
			if refs[i].Namespace == kindWorkloadCluster.GetNamespace() &&
				refs[i].Name == kindWorkloadCluster.GetName() &&
				refs[i].Kind == kindWorkloadCluster.GetKind() {

				return true
			}
		}
		return false
	}

	It("matches and selects only the cluster the ServiceAccount can get", Label("FV", "PULLMODE", "EXTENDED"), func() {
		serviceAccount := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: defaultNamespace},
		}
		Expect(k8sClient.Create(context.TODO(), serviceAccount)).To(Succeed())

		serviceAccountLabels := map[string]string{
			libsveltosv1beta1.ServiceAccountNameLabel:      serviceAccount.Name,
			libsveltosv1beta1.ServiceAccountNamespaceLabel: serviceAccount.Namespace,
		}

		Byf("Create a ClusterProfile matching Cluster %s/%s, restricted to what the ServiceAccount can get",
			kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
		clusterProfile := getClusterProfile(namePrefix, map[string]string{key: value})
		clusterProfile.Labels = serviceAccountLabels
		clusterProfile.Spec.RestrictToAccessibleClusters = true
		Expect(k8sClient.Create(context.TODO(), clusterProfile)).To(Succeed())

		Byf("Create a ClusterSet matching Cluster %s/%s, restricted to what the ServiceAccount can get",
			kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
		clusterSet := getClusterSet(namePrefix, map[string]string{key: value})
		clusterSet.Labels = serviceAccountLabels
		clusterSet.Spec.MaxReplicas = 1
		clusterSet.Spec.RestrictToAccessibleClusters = true
		Expect(k8sClient.Create(context.TODO(), clusterSet)).To(Succeed())

		By("Verify the ServiceAccount cannot get the cluster: nothing is matched or selected")
		Eventually(func() bool {
			currentClusterProfile := &configv1beta1.ClusterProfile{}
			err := k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterProfile.Name}, currentClusterProfile)
			return err == nil && controllerutil.ContainsFinalizer(currentClusterProfile, clusterProfileFinalizer)
		}, timeout, pollingInterval).Should(BeTrue())
		Consistently(func() bool {
			currentClusterProfile := &configv1beta1.ClusterProfile{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterProfile.Name},
				currentClusterProfile)).To(Succeed())
			currentClusterSet := &libsveltosv1beta1.ClusterSet{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSet.Name},
				currentClusterSet)).To(Succeed())
			return len(currentClusterProfile.Status.MatchingClusterRefs) == 0 &&
				len(currentClusterSet.Status.MatchingClusterRefs) == 0 &&
				len(currentClusterSet.Status.SelectedClusterRefs) == 0
		}, "15s", pollingInterval).Should(BeTrue())

		group, resource := getClusterGroupAndResource()
		Byf("Grant the ServiceAccount permission to get %s %s/%s", resource,
			kindWorkloadCluster.GetNamespace(), kindWorkloadCluster.GetName())
		clusterRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{group}, Resources: []string{resource},
				ResourceNames: []string{kindWorkloadCluster.GetName()}, Verbs: []string{getVerb},
			}},
		}
		Expect(k8sClient.Create(context.TODO(), clusterRole)).To(Succeed())
		clusterRoleBinding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacAuthGroup, Kind: kindClusterRole, Name: clusterRole.Name},
			Subjects: []rbacv1.Subject{
				{Kind: kindServiceAccount, Namespace: serviceAccount.Namespace, Name: serviceAccount.Name},
			},
		}
		Expect(k8sClient.Create(context.TODO(), clusterRoleBinding)).To(Succeed())

		By("Verify the ClusterProfile matches the cluster and the ClusterSet selects it")
		Eventually(func() bool {
			touch(clusterProfile)
			touch(clusterSet)
			currentClusterProfile := &configv1beta1.ClusterProfile{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterProfile.Name},
				currentClusterProfile)).To(Succeed())
			currentClusterSet := &libsveltosv1beta1.ClusterSet{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSet.Name},
				currentClusterSet)).To(Succeed())
			return isMatching(currentClusterProfile.Status.MatchingClusterRefs) &&
				isMatching(currentClusterSet.Status.MatchingClusterRefs) &&
				isMatching(currentClusterSet.Status.SelectedClusterRefs)
		}, timeout, pollingInterval).Should(BeTrue())

		By("Remove the permission")
		Expect(k8sClient.Delete(context.TODO(), clusterRoleBinding)).To(Succeed())

		By("Verify the cluster is not matched nor selected anymore")
		Eventually(func() bool {
			touch(clusterProfile)
			touch(clusterSet)
			currentClusterProfile := &configv1beta1.ClusterProfile{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterProfile.Name},
				currentClusterProfile)).To(Succeed())
			currentClusterSet := &libsveltosv1beta1.ClusterSet{}
			Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSet.Name},
				currentClusterSet)).To(Succeed())
			return !isMatching(currentClusterProfile.Status.MatchingClusterRefs) &&
				!isMatching(currentClusterSet.Status.MatchingClusterRefs) &&
				!isMatching(currentClusterSet.Status.SelectedClusterRefs)
		}, timeout, pollingInterval).Should(BeTrue())

		deleteClusterProfile(clusterProfile)

		Byf("Deleting the ClusterSet %s", clusterSet.Name)
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: clusterSet.Name}, clusterSet)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), clusterSet)).To(Succeed())

		Expect(k8sClient.Delete(context.TODO(), clusterRole)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), serviceAccount)).To(Succeed())
	})
})
