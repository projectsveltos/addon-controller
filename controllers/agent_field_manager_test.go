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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectsveltos/addon-controller/controllers"
)

var _ = Describe("Sveltos agent Namespace field manager", func() {
	const (
		clusterProfileFieldManager = "application/apply-patch"
		podSecurityEnforceLabel    = "pod-security.kubernetes.io/enforce"
		reasonLabel                = "projectsveltos.io/reason"
		privilegedLevel            = "privileged"
	)

	newNamespace := func(name string, labels map[string]string) *unstructured.Unstructured {
		ns := &unstructured.Unstructured{}
		ns.SetAPIVersion(corev1.SchemeGroupVersion.String())
		ns.SetKind("Namespace")
		ns.SetName(name)
		ns.SetLabels(labels)
		return ns
	}

	// applyNamespace server side applies the Namespace, as libsveltos does for a ClusterProfile resource
	applyNamespace := func(ns *unstructured.Unstructured) {
		dc, err := dynamic.NewForConfig(testEnv.Config)
		Expect(err).To(BeNil())
		namespaceGVR := corev1.SchemeGroupVersion.WithResource("namespaces")
		_, err = dc.Resource(namespaceGVR).Apply(context.TODO(), ns.GetName(), ns,
			metav1.ApplyOptions{FieldManager: clusterProfileFieldManager, Force: true})
		Expect(err).To(BeNil())
	}

	It("getAgentFieldManager uses a distinct field manager for Namespace only", func() {
		ns := newNamespace(randomString(), nil)
		Expect(controllers.GetAgentFieldManager(ns)).ToNot(Equal(clusterProfileFieldManager))

		deployment := &unstructured.Unstructured{}
		deployment.SetAPIVersion("apps/v1")
		deployment.SetKind("Deployment")
		deployment.SetName(randomString())
		Expect(controllers.GetAgentFieldManager(deployment)).To(Equal(clusterProfileFieldManager))
	})

	It("deploying the agent Namespace does not remove labels set by a ClusterProfile", func() {
		name := randomString()
		profileLabels := map[string]string{
			podSecurityEnforceLabel: privilegedLevel,
			reasonLabel:             "Resources",
		}

		// A fresh client, so the cache of testEnv is never read
		c, err := client.New(testEnv.Config, client.Options{Scheme: testEnv.Scheme()})
		Expect(err).To(BeNil())

		// What libsveltos does when a ClusterProfile manages the Namespace
		applyNamespace(newNamespace(name, profileLabels))

		// What the agent deployment does: the Namespace of the manifest has no labels
		Expect(controllers.DeployUnstructuredResources(context.TODO(), testEnv.Config,
			[]*unstructured.Unstructured{newNamespace(name, nil)}, textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		currentNamespace := &corev1.Namespace{}
		Expect(c.Get(context.TODO(), types.NamespacedName{Name: name}, currentNamespace)).To(Succeed())
		for k, v := range profileLabels {
			Expect(currentNamespace.Labels).To(HaveKeyWithValue(k, v))
		}

		// The ClusterProfile still owns the labels
		managers := map[string]bool{}
		for _, entry := range currentNamespace.ManagedFields {
			managers[entry.Manager] = true
		}
		Expect(managers).To(HaveKey(clusterProfileFieldManager))
	})

	It("a Namespace applied by the ClusterProfile field manager would lose its labels (regression guard)", func() {
		name := randomString()
		profileLabels := map[string]string{podSecurityEnforceLabel: privilegedLevel}

		c, err := client.New(testEnv.Config, client.Options{Scheme: testEnv.Scheme()})
		Expect(err).To(BeNil())

		applyNamespace(newNamespace(name, profileLabels))
		applyNamespace(newNamespace(name, nil))

		currentNamespace := &corev1.Namespace{}
		Expect(c.Get(context.TODO(), types.NamespacedName{Name: name}, currentNamespace)).To(Succeed())
		Expect(currentNamespace.Labels).ToNot(HaveKey(podSecurityEnforceLabel))
	})
})
