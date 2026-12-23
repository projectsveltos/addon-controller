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

package controllers_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
)

const configMapsResource = "configmaps"

var (
	namespaceGroupResource = schema.GroupResource{Resource: "namespaces"}
	configMapGroupResource = schema.GroupResource{Resource: configMapsResource}
)

var _ = Describe("isNamespaceNotFound", func() {
	const namespace = "team-a"

	DescribeTable("tells a missing namespace from any other error",
		func(err error, expected bool) {
			Expect(controllers.IsNamespaceNotFound(err, namespace)).To(Equal(expected))
		},
		Entry("the namespace does not exist",
			apierrors.NewNotFound(namespaceGroupResource, namespace), true),
		Entry("the namespace does not exist, error is wrapped",
			fmt.Errorf("deploying resource failed: %w", apierrors.NewNotFound(namespaceGroupResource, namespace)), true),
		Entry("another namespace does not exist",
			apierrors.NewNotFound(namespaceGroupResource, "team-b"), false),
		Entry("the object does not exist, the namespace does",
			apierrors.NewNotFound(configMapGroupResource, "cm"), false),
		Entry("the namespace is being terminated",
			apierrors.NewForbidden(configMapGroupResource, "cm",
				errors.New("unable to create new content in namespace team-a because it is being terminated")), false),
		Entry("not an API error", errors.New("connection refused"), false),
		Entry("no error", nil, false),
	)

	It("does not match when the resource is cluster scoped", func() {
		Expect(controllers.IsNamespaceNotFound(apierrors.NewNotFound(namespaceGroupResource, ""), "")).To(BeFalse())
	})
})

var _ = Describe("updateResourceCreatingNamespace", func() {
	var (
		namespace      string
		policy         *unstructured.Unstructured
		clusterSummary *configv1beta1.ClusterSummary
		destClient     client.Client
		patchCalls     int
	)

	// newResourceInterface returns a ResourceInterface whose n-th apply fails with errs[n] (nil means success).
	// Every apply after the last one in errs succeeds.
	newResourceInterface := func(errs ...error) dynamic.ResourceInterface {
		dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		dynamicClient.PrependReactor("patch", configMapsResource,
			func(action clienttesting.Action) (bool, runtime.Object, error) {
				call := patchCalls
				patchCalls++
				if call < len(errs) && errs[call] != nil {
					return true, nil, errs[call]
				}
				applied := &unstructured.Unstructured{}
				Expect(applied.UnmarshalJSON(action.(clienttesting.PatchAction).GetPatch())).To(Succeed())
				return true, applied, nil
			})
		return dynamicClient.Resource(schema.GroupVersionResource{Version: testV1APIVersion, Resource: configMapsResource}).Namespace(namespace)
	}

	namespaceExists := func() bool {
		err := destClient.Get(context.TODO(), types.NamespacedName{Name: namespace}, &corev1.Namespace{})
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			return false
		}
		return true
	}

	update := func(dr dynamic.ResourceInterface, skipNamespaceCreation bool) (*unstructured.Unstructured, error) {
		return controllers.UpdateResourceCreatingNamespace(context.TODO(), destClient, dr, clusterSummary,
			false, skipNamespaceCreation, policy, nil, funcr.New(func(_, _ string) {}, funcr.Options{}))
	}

	BeforeEach(func() {
		namespace = randomString()
		patchCalls = 0

		policy = &unstructured.Unstructured{}
		policy.SetAPIVersion(testV1APIVersion)
		policy.SetKind("ConfigMap")
		policy.SetNamespace(namespace)
		policy.SetName(randomString())

		clusterSummary = &configv1beta1.ClusterSummary{}
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuous

		destClient = fake.NewClientBuilder().WithScheme(scheme).Build()
	})

	It("applies once and does not touch the namespace when it exists", func() {
		updated, err := update(newResourceInterface(), false)
		Expect(err).To(BeNil())
		Expect(updated).ToNot(BeNil())

		Expect(patchCalls).To(Equal(1))
		Expect(namespaceExists()).To(BeFalse())
	})

	It("creates the namespace and applies again when the namespace does not exist", func() {
		updated, err := update(newResourceInterface(apierrors.NewNotFound(namespaceGroupResource, namespace)), false)
		Expect(err).To(BeNil())
		Expect(updated).ToNot(BeNil())

		Expect(patchCalls).To(Equal(2))
		Expect(namespaceExists()).To(BeTrue())
	})

	It("does not fail when the namespace was created in the meantime", func() {
		Expect(destClient.Create(context.TODO(),
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())

		_, err := update(newResourceInterface(apierrors.NewNotFound(namespaceGroupResource, namespace)), false)
		Expect(err).To(BeNil())
		Expect(patchCalls).To(Equal(2))
	})

	It("returns the error and creates nothing when skipNamespaceCreation is set", func() {
		_, err := update(newResourceInterface(apierrors.NewNotFound(namespaceGroupResource, namespace)), true)
		Expect(err).ToNot(BeNil())
		Expect(err.Error()).To(ContainSubstring(fmt.Sprintf("namespaces %q not found", namespace)))

		Expect(patchCalls).To(Equal(1))
		Expect(namespaceExists()).To(BeFalse())
	})

	It("does not create the namespace in DryRun mode", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeDryRun

		// In DryRun mode a resource in a missing namespace is reported as one that would be created
		_, err := update(newResourceInterface(apierrors.NewNotFound(namespaceGroupResource, namespace)), false)
		Expect(err).To(BeNil())

		Expect(patchCalls).To(Equal(1))
		Expect(namespaceExists()).To(BeFalse())
	})

	It("does not create the namespace when it is the object that does not exist", func() {
		_, err := update(newResourceInterface(apierrors.NewNotFound(configMapGroupResource, policy.GetName())), false)
		Expect(err).ToNot(BeNil())
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		Expect(patchCalls).To(Equal(1))
		Expect(namespaceExists()).To(BeFalse())
	})

	It("does not create the namespace when it is being terminated", func() {
		terminating := apierrors.NewForbidden(configMapGroupResource, policy.GetName(),
			fmt.Errorf("unable to create new content in namespace %s because it is being terminated", namespace))
		_, err := update(newResourceInterface(terminating), false)
		Expect(err).ToNot(BeNil())
		Expect(apierrors.IsForbidden(err)).To(BeTrue())

		Expect(patchCalls).To(Equal(1))
		Expect(namespaceExists()).To(BeFalse())
	})

	It("applies at most twice", func() {
		missing := apierrors.NewNotFound(namespaceGroupResource, namespace)
		_, err := update(newResourceInterface(missing, missing, missing), false)
		Expect(err).ToNot(BeNil())
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		Expect(patchCalls).To(Equal(2))
	})

	It("returns the error when the namespace cannot be created", func() {
		destClient = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
				return apierrors.NewForbidden(namespaceGroupResource, namespace, errors.New("not allowed"))
			},
		}).Build()

		_, err := update(newResourceInterface(apierrors.NewNotFound(namespaceGroupResource, namespace)), false)
		Expect(err).ToNot(BeNil())
		Expect(err.Error()).To(ContainSubstring(fmt.Sprintf("failed to create namespace %s", namespace)))

		Expect(patchCalls).To(Equal(1))
	})
})
