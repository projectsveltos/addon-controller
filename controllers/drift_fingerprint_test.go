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
	"net/http"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2/textlogger"

	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

type writeCountingRT struct {
	base   http.RoundTripper
	writes atomic.Int64
}

func (c *writeCountingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPatch || req.Method == http.MethodPost || req.Method == http.MethodPut {
		c.writes.Add(1)
	}
	return c.base.RoundTrip(req)
}

var _ = Describe("Drift-detection-manager fingerprint cache", func() {
	It("skips redundant re-applies when inputs are unchanged and re-applies on config change or removal", func() {
		controllers.ClearDriftManagerFingerprintCache()
		defer controllers.ClearDriftManagerFingerprintCache()

		nsName := randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		clusterName := "drift-fp-" + randomString()
		sveltosCluster := &libsveltosv1beta1.SveltosCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: nsName, Name: clusterName},
		}
		Expect(testEnv.Create(context.TODO(), sveltosCluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, sveltosCluster)).To(Succeed())

		counter := &writeCountingRT{}
		wrappedCfg := rest.CopyConfig(testEnv.Config)
		wrappedCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			counter.base = rt
			return counter
		}
		oldCfg := controllers.SetManagementClusterConfigForTest(wrappedCfg)
		defer controllers.SetManagementClusterConfigForTest(oldCfg)

		logger := textlogger.NewLogger(textlogger.NewConfig())

		// First deploy applies the drift-detection-manager manifests and records the fingerprint.
		Expect(controllers.DeployDriftDetectionManagerInCluster(
			context.TODO(), testEnv.Client, nsName, clusterName, "app-1",
			string(libsveltosv1beta1.FeatureResources), libsveltosv1beta1.ClusterTypeSveltos,
			false, true, logger,
		)).To(Succeed())
		Expect(counter.writes.Load()).To(BeNumerically(">", 0))

		// Second call with identical inputs hits the fingerprint cache with 0 API writes.
		counter.writes.Store(0)
		Expect(controllers.DeployDriftDetectionManagerInCluster(
			context.TODO(), testEnv.Client, nsName, clusterName, "app-2",
			string(libsveltosv1beta1.FeatureResources), libsveltosv1beta1.ClusterTypeSveltos,
			false, true, logger,
		)).To(Succeed())
		Expect(counter.writes.Load()).To(Equal(int64(0)))

		// Updating the watch-namespaces annotation changes the fingerprint and triggers a re-apply.
		const updatedWatchNS = "fp-ns-a,fp-ns-b"
		currentCluster := &libsveltosv1beta1.SveltosCluster{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: nsName, Name: clusterName}, currentCluster)).To(Succeed())
		currentCluster.Annotations = map[string]string{
			"agent.projectsveltos.io/watch-namespaces": updatedWatchNS,
		}
		Expect(testEnv.Update(context.TODO(), currentCluster)).To(Succeed())
		Eventually(func() string {
			c := &libsveltosv1beta1.SveltosCluster{}
			if err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: nsName, Name: clusterName}, c); err != nil {
				return ""
			}
			return c.Annotations["agent.projectsveltos.io/watch-namespaces"]
		}, timeout, pollingInterval).Should(Equal(updatedWatchNS))

		counter.writes.Store(0)
		Expect(controllers.DeployDriftDetectionManagerInCluster(
			context.TODO(), testEnv.Client, nsName, clusterName, "app-3",
			string(libsveltosv1beta1.FeatureResources), libsveltosv1beta1.ClusterTypeSveltos,
			false, true, logger,
		)).To(Succeed())
		Expect(counter.writes.Load()).To(BeNumerically(">", 0))

		// Removing drift-detection-manager forgets the fingerprint so a subsequent deploy re-applies.
		Expect(controllers.RemoveDriftDetectionManagerFromManagementCluster(
			context.TODO(), nsName, clusterName, libsveltosv1beta1.ClusterTypeSveltos, logger,
		)).To(Succeed())

		counter.writes.Store(0)
		Expect(controllers.DeployDriftDetectionManagerInCluster(
			context.TODO(), testEnv.Client, nsName, clusterName, "app-4",
			string(libsveltosv1beta1.FeatureResources), libsveltosv1beta1.ClusterTypeSveltos,
			false, true, logger,
		)).To(Succeed())
		Expect(counter.writes.Load()).To(BeNumerically(">", 0))

		Expect(controllers.RemoveDriftDetectionManagerFromManagementCluster(
			context.TODO(), nsName, clusterName, libsveltosv1beta1.ClusterTypeSveltos, logger,
		)).To(Succeed())
	})
})
