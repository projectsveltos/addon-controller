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
	"fmt"
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

var _ = Describe("createClusterSummary concurrency", func() {
	It("never mutates or races on parent ClusterProfile Labels/Annotations during parallel fan-out", func() {
		s := runtime.NewScheme()
		Expect(configv1beta1.AddToScheme(s)).To(Succeed())

		cp := &configv1beta1.ClusterProfile{
			TypeMeta: metav1.TypeMeta{
				APIVersion: configv1beta1.GroupVersion.String(),
				Kind:       configv1beta1.ClusterProfileKind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: "labeled-profile",
				UID:  types.UID("uid-labeled-profile"),
				Labels: map[string]string{
					"app.kubernetes.io/managed-by": "argocd",
					"profile-tier":                 "production",
				},
				Annotations: map[string]string{
					"example.com/owner": "platform",
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(s).WithObjects(cp).Build()
		profileScope, err := scope.NewProfileScope(scope.ProfileScopeParams{
			Client:         c,
			Logger:         logr.Discard(),
			Profile:        cp,
			ControllerName: "clusterprofile",
		})
		Expect(err).To(BeNil())

		const workers = 16
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer GinkgoRecover()
				defer wg.Done()
				clusterRef := &corev1.ObjectReference{
					APIVersion: libsveltosv1beta1.GroupVersion.String(),
					Kind:       libsveltosv1beta1.SveltosClusterKind,
					Namespace:  "race-default",
					Name:       fmt.Sprintf("cluster-%02d", idx),
				}
				if cErr := controllers.CreateClusterSummary(context.Background(), c, profileScope, clusterRef); cErr != nil {
					errs <- cErr
				}
			}(i)
		}
		wg.Wait()
		close(errs)

		for cErr := range errs {
			Expect(cErr).To(BeNil())
		}

		Expect(cp.Labels).NotTo(HaveKey(configv1beta1.ClusterNameLabel))
		Expect(cp.Labels).To(HaveLen(2))
	})
})
