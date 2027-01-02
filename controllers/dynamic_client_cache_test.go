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

	It("uses cached management-cluster discovery, honors impersonation, and falls back for other hosts", func() {
		cmGVK := schema.GroupVersionKind{Version: testV1APIVersion, Kind: testKindConfigMap}
		logger := textlogger.NewLogger(textlogger.NewConfig())

		// Wrap a copy of testEnv.Config (same host as managementClusterConfig) to count
		// any uncached discovery requests.
		counting := &discoveryCountingRT{}
		wrappedCfg := rest.CopyConfig(testEnv.Config)
		wrappedCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			counting.base = rt
			return counting
		}

		for range 5 {
			dr, err := controllers.GetDynamicResourceInterface(context.TODO(), true, wrappedCfg, nil,
				cmGVK, corev1.NamespaceDefault, logger)
			Expect(err).To(BeNil())
			Expect(dr).NotTo(BeNil())
		}
		Expect(counting.discoveryCalls.Load()).To(Equal(int64(0)))

		// Impersonated management-cluster config must still skip discovery AND send the
		// Impersonate-User header on API requests instead of reusing the admin dynamic client.
		var sawImpersonate atomic.Value
		impCfg := rest.CopyConfig(testEnv.Config)
		impCfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:tenant-a:admin"}
		impCfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if u := req.Header.Get("Impersonate-User"); u != "" {
					sawImpersonate.Store(u)
				}
				return rt.RoundTrip(req)
			})
		}
		dr, err := controllers.GetDynamicResourceInterface(context.TODO(), true, impCfg, nil,
			cmGVK, corev1.NamespaceDefault, logger)
		Expect(err).To(BeNil())
		_, _ = dr.Get(context.TODO(), "nonexistent-"+randomString(), metav1.GetOptions{})
		Expect(sawImpersonate.Load()).To(Equal("system:serviceaccount:tenant-a:admin"))

		// When not targeting the management cluster and clusterSummary is nil, fall back to k8s_utils.
		brokenCfg := rest.CopyConfig(testEnv.Config)
		brokenCfg.Host = unreachableHost
		_, err = controllers.GetDynamicResourceInterface(context.TODO(), false, brokenCfg, nil,
			cmGVK, corev1.NamespaceDefault, logger)
		Expect(err).NotTo(BeNil())
	})
})

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}
