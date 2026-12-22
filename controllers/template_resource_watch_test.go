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
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	testTemplateRoleIdentifier = "Role"
	testTemplateClusterRole    = "ClusterRole"
)

var _ = Describe("Cluster-scoped TemplateResourceRef watch", func() {
	It("resolves empty namespace for cluster-scoped kinds and cluster namespace for namespaced kinds", func() {
		cs := &configv1beta1.ClusterSummary{
			Spec: configv1beta1.ClusterSummarySpec{ClusterNamespace: "projectsveltos", ClusterName: "c"},
		}

		clusterScopedRef := &configv1beta1.TemplateResourceRef{
			Identifier: testTemplateRoleIdentifier,
			Resource:   corev1.ObjectReference{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: testTemplateClusterRole, Name: "x"},
		}
		ns, err := controllers.TemplateResourceWatchNamespace(context.TODO(), cs, clusterScopedRef)
		Expect(err).To(BeNil())
		Expect(ns).To(BeEmpty())

		namespacedRef := &configv1beta1.TemplateResourceRef{
			Identifier: "Config",
			Resource:   corev1.ObjectReference{APIVersion: testV1APIVersion, Kind: testKindConfigMap, Name: "x"},
		}
		ns, err = controllers.TemplateResourceWatchNamespace(context.TODO(), cs, namespacedRef)
		Expect(err).To(BeNil())
		Expect(ns).To(Equal("projectsveltos"))
	})

	DescribeTable("retriggers ClusterSummary when an optional cluster-scoped TemplateResourceRef is created later",
		func(ignoreStatusChanges bool) {
			nsName := randomString()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
			Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

			clusterName := "workload-" + randomString()
			cluster := &libsveltosv1beta1.SveltosCluster{ObjectMeta: metav1.ObjectMeta{Namespace: nsName, Name: clusterName}}
			Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

			clusterRoleName := "optional-role-" + randomString()
			cs := &configv1beta1.ClusterSummary{
				ObjectMeta: metav1.ObjectMeta{Namespace: nsName, Name: "cs-" + randomString()},
				Spec: configv1beta1.ClusterSummarySpec{
					ClusterNamespace: nsName,
					ClusterName:      clusterName,
					ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
					ClusterProfileSpec: configv1beta1.Spec{
						SyncMode: configv1beta1.SyncModeContinuous,
						TemplateResourceRefs: []configv1beta1.TemplateResourceRef{
							{
								Identifier:          testTemplateRoleIdentifier,
								Optional:            true,
								IgnoreStatusChanges: ignoreStatusChanges,
								Resource: corev1.ObjectReference{
									APIVersion: rbacv1.SchemeGroupVersion.String(),
									Kind:       testTemplateClusterRole,
									Name:       clusterRoleName,
								},
							},
						},
					},
				},
			}
			Expect(testEnv.Create(context.TODO(), cs)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, cs)).To(Succeed())
			DeferCleanup(func() { _ = testEnv.Delete(context.TODO(), cs) })

			reconciler := getClusterSummaryReconciler(testEnv.Client, nil)
			Expect(controllers.StartWatcherForTemplateResourceRefs(reconciler, ctx, cs)).To(Succeed())
			DeferCleanup(func() {
				cs.Spec.ClusterProfileSpec.TemplateResourceRefs = nil
				Expect(controllers.StartWatcherForTemplateResourceRefs(reconciler, ctx, cs)).To(Succeed())
			})
			Expect(cs.Spec.ClusterProfileSpec.TemplateResourceRefs[0].Resource.Namespace).To(BeEmpty())

			cr := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: clusterRoleName}}
			Expect(testEnv.Create(ctx, cr)).To(Succeed())
			DeferCleanup(func() { _ = testEnv.Delete(ctx, cr) })

			Eventually(func() bool {
				current := &configv1beta1.ClusterSummary{}
				if getErr := testEnv.Get(ctx, types.NamespacedName{Namespace: nsName, Name: cs.Name}, current); getErr != nil {
					return false
				}
				return len(current.Annotations) > 0
			}, timeout, pollingInterval).Should(BeTrue())
		},
		Entry("watching all changes", false),
		Entry("ignoring status changes", true),
	)
})
