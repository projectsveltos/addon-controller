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

package scope_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

var _ = Describe("ClusterSummaryScope ResourceVersion capture", func() {
	It("captures the post-patch ResourceVersion from ClusterSummaryScope.Close", func() {
		s := setupScheme()
		cs := &configv1beta1.ClusterSummary{
			TypeMeta: metav1.TypeMeta{APIVersion: configv1beta1.GroupVersion.String(), Kind: configv1beta1.ClusterSummaryKind},
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       "default",
				Name:            "cs-rv",
				ResourceVersion: "100",
			},
		}
		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cs).WithStatusSubresource(cs).Build()
		csScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: cs,
			ControllerName: "clustersummary",
		})
		Expect(err).To(BeNil())

		csScope.SetFeatureStatus(libsveltosv1beta1.FeatureResources, libsveltosv1beta1.FeatureStatusProvisioned, []byte("h1"), nil)
		Expect(csScope.Close(context.Background())).To(Succeed())

		Expect(csScope.LastPatchedResourceVersion()).NotTo(BeEmpty())
		Expect(csScope.LastPatchedResourceVersion()).NotTo(Equal("100"))
	})
})
