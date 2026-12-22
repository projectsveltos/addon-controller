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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

var _ = Describe("WatcherManager mgmt resource cleanup", func() {
	It("keeps Kustomize GVK requestors and shared watcher when FeatureResources removes its last requestor", func() {
		const ns = "watch-cleanup-ns"

		gvk := schema.GroupVersionKind{Version: testV1APIVersion, Kind: testKindSecret}
		resRef := &corev1.ObjectReference{APIVersion: testV1APIVersion, Kind: testKindSecret, Namespace: ns, Name: "shared-secret"}
		policyCS := &configv1beta1.ClusterSummary{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "policy-cs"}}
		kustomizeCS := &configv1beta1.ClusterSummary{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kustomize-cs"}}

		canceled := false
		wm := controllers.NewTestWatcherManager()
		wm.RegisterMgmtWatch(gvk, resRef, policyCS, libsveltosv1beta1.FeatureResources, func() { canceled = true })
		wm.RegisterMgmtWatch(gvk, resRef, kustomizeCS, libsveltosv1beta1.FeatureKustomize, nil)

		wm.StopStaleWatchForMgmtResource(nil, policyCS, libsveltosv1beta1.FeatureResources)
		watching, hasPolicy, hasKustomize := wm.WatcherState(gvk)
		Expect(canceled).To(BeFalse())
		Expect(watching).To(BeTrue())
		Expect(hasPolicy).To(BeFalse())
		Expect(hasKustomize).To(BeTrue())

		wm.StopStaleWatchForMgmtResource(nil, kustomizeCS, libsveltosv1beta1.FeatureKustomize)
		watching, _, hasKustomize = wm.WatcherState(gvk)
		Expect(canceled).To(BeTrue())
		Expect(watching).To(BeFalse())
		Expect(hasKustomize).To(BeFalse())
	})
})
