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
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2/textlogger"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
)

type discoveryCountingRT struct {
	base           http.RoundTripper
	discoveryCalls atomic.Int64
}

func (c *discoveryCountingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	p := req.URL.Path
	if p == "/api" || p == "/apis" ||
		(req.Method == http.MethodGet &&
			((strings.Count(p, "/") == 2 && strings.HasPrefix(p, "/api/")) ||
				(strings.Count(p, "/") == 3 && strings.HasPrefix(p, "/apis/")))) {

		c.discoveryCalls.Add(1)
	}
	return c.base.RoundTrip(req)
}

var _ = Describe("Cached dynamic resource interface", func() {
	It("reuses cached management-cluster discovery and bypasses cache for impersonated or overridden configs", func() {
		counting := &discoveryCountingRT{}
		wrappedCfg := rest.CopyConfig(testEnv.Config)
		wrappedCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			counting.base = rt
			return counting
		}

		dc, err := discovery.NewDiscoveryClientForConfig(wrappedCfg)
		Expect(err).To(BeNil())

		origDC, err := discovery.NewDiscoveryClientForConfig(testEnv.Config)
		Expect(err).To(BeNil())

		controllers.SetManagementClusterAccess(testEnv.Client, wrappedCfg, dc)
		defer controllers.SetManagementClusterAccess(testEnv.Client, testEnv.Config, origDC)

		cmGVK := schema.GroupVersionKind{Version: testV1APIVersion, Kind: testKindConfigMap}

		// First lookup populates the cached RESTMapper.
		dr, err := controllers.GetManagementClusterDynamicResourceInterface(wrappedCfg, cmGVK, "default")
		Expect(err).To(BeNil())
		Expect(dr).NotTo(BeNil())
		afterFirst := counting.discoveryCalls.Load()
		Expect(afterFirst).To(BeNumerically(">", 0))

		// Subsequent lookups with the same config reuse cached discovery (0 extra discovery calls).
		for range 5 {
			dr, err = controllers.GetManagementClusterDynamicResourceInterface(wrappedCfg, cmGVK, "default")
			Expect(err).To(BeNil())
			Expect(dr).NotTo(BeNil())
		}
		Expect(counting.discoveryCalls.Load()).To(Equal(afterFirst))

		// A config with Impersonate set must bypass the platform-admin cache.
		impersonatedCfg := rest.CopyConfig(wrappedCfg)
		impersonatedCfg.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:default:tenant-a",
		}
		_, err = controllers.GetManagementClusterDynamicResourceInterface(impersonatedCfg, cmGVK, "default")
		Expect(err).To(BeNil())
		Expect(counting.discoveryCalls.Load()).To(BeNumerically(">", afterFirst))

		// A test-overridden broken config must bypass the cache and fail.
		brokenCfg := rest.CopyConfig(wrappedCfg)
		brokenCfg.Host = unreachableHost
		_, err = controllers.GetManagementClusterDynamicResourceInterface(brokenCfg, cmGVK, "default")
		Expect(err).NotTo(BeNil())
	})

	It("uses clustercache.GetDynamicResourceInterface for managed clusters without re-running discovery", func() {
		counting := &discoveryCountingRT{}
		wrappedCfg := rest.CopyConfig(testEnv.Config)
		wrappedCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			counting.base = rt
			return counting
		}

		clusterNS := randomString()
		clusterName := randomString()
		clusterType := libsveltosv1beta1.ClusterTypeSveltos

		cacheMgr := clustercache.GetManager()
		cacheMgr.StoreRestConfig(clusterNS, clusterName, clusterType, wrappedCfg)
		defer cacheMgr.RemoveCluster(clusterNS, clusterName, clusterType)

		cs := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterNS,
				Name:      "cs-" + randomString(),
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: clusterNS,
				ClusterName:      clusterName,
				ClusterType:      clusterType,
			},
		}

		cmGVK := schema.GroupVersionKind{Version: testV1APIVersion, Kind: testKindConfigMap}
		logger := textlogger.NewLogger(textlogger.NewConfig())

		dr, err := controllers.GetDynamicResourceInterface(context.TODO(), false, wrappedCfg, cs,
			cmGVK, corev1.NamespaceDefault, logger)
		Expect(err).To(BeNil())
		Expect(dr).NotTo(BeNil())
		afterFirst := counting.discoveryCalls.Load()
		Expect(afterFirst).To(BeNumerically(">", 0))

		for range 5 {
			dr, err = controllers.GetDynamicResourceInterface(context.TODO(), false, wrappedCfg, cs,
				cmGVK, corev1.NamespaceDefault, logger)
			Expect(err).To(BeNil())
			Expect(dr).NotTo(BeNil())
		}
		Expect(counting.discoveryCalls.Load()).To(Equal(afterFirst))
	})
})
