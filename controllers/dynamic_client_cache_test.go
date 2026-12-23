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

	It("calls k8s_utils directly when targeting the management cluster", func() {
		cmGVK := schema.GroupVersionKind{Version: testV1APIVersion, Kind: testKindConfigMap}
		logger := textlogger.NewLogger(textlogger.NewConfig())

		dr, err := controllers.GetDynamicResourceInterface(context.TODO(), true, testEnv.Config, nil,
			cmGVK, corev1.NamespaceDefault, logger)
		Expect(err).To(BeNil())
		Expect(dr).NotTo(BeNil())

		brokenCfg := rest.CopyConfig(testEnv.Config)
		brokenCfg.Host = unreachableHost
		_, err = controllers.GetDynamicResourceInterface(context.TODO(), true, brokenCfg, nil,
			cmGVK, corev1.NamespaceDefault, logger)
		Expect(err).NotTo(BeNil())
	})
})
