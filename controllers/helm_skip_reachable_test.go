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
	"net/http/httptest"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"helm.sh/helm/v4/pkg/action"
	chartcommon "helm.sh/helm/v4/pkg/chart/common"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"

	"github.com/projectsveltos/addon-controller/controllers"
)

type versionCountingRT struct {
	base         http.RoundTripper
	versionCalls atomic.Int64
}

func (v *versionCountingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/version" {
		v.versionCalls.Add(1)
	}
	return v.base.RoundTrip(req)
}

var _ = Describe("Skip Helm IsReachable /version ping", func() {
	It("skips the /version call in IsReachable while preserving kube.InterfaceWaitOptions", func() {
		nsName := randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		rec := &versionCountingRT{}
		cfg := rest.CopyConfig(testEnv.Config)
		cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			rec.base = rt
			return rec
		}

		ac := new(action.Configuration)
		getter := controllers.NewRestConfigGetter(cfg, nsName)
		Expect(ac.Init(getter, nsName, "secret")).To(Succeed())

		// Stock Helm kube.Client pings /version in IsReachable.
		Expect(ac.KubeClient.IsReachable()).To(Succeed())
		Expect(rec.versionCalls.Load()).To(Equal(int64(1)))

		rec.versionCalls.Store(0)
		controllers.WrapActionConfigSkipReachable(ac)

		_, ok := ac.KubeClient.(kube.InterfaceWaitOptions)
		Expect(ok).To(BeTrue())
		Expect(ac.KubeClient.IsReachable()).To(Succeed())
		Expect(rec.versionCalls.Load()).To(Equal(int64(0)))

		// Install and uninstall still succeed through the wrapped client.
		ch := &chartv2.Chart{
			Metadata: &chartv2.Metadata{
				Name:       "skip-reachable-test",
				Version:    outdatedCheckChartVersion,
				APIVersion: "v2",
			},
			Templates: []*chartcommon.File{
				{
					Name: "templates/cm.yaml",
					Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-cm
data:
  k: v
`),
				},
			},
		}

		relName := "rel-" + randomString()
		inst := action.NewInstall(ac)
		inst.ReleaseName = relName
		inst.Namespace = nsName
		inst.ServerSideApply = true
		inst.ForceConflicts = true
		inst.WaitStrategy = kube.HookOnlyStrategy
		_, err := inst.Run(ch, nil)
		Expect(err).To(BeNil())

		cm := &corev1.ConfigMap{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: nsName, Name: relName + "-cm"}, cm)).To(Succeed())

		// Uninstall does not query /version when IsReachable is skipped.
		rec.versionCalls.Store(0)
		uninst := action.NewUninstall(ac)
		uninst.WaitStrategy = kube.HookOnlyStrategy
		_, err = uninst.Run(relName)
		Expect(err).To(BeNil())
		Expect(rec.versionCalls.Load()).To(Equal(int64(0)))
	})

	It("still fails when the cluster API server is unreachable", func() {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()

		ac := new(action.Configuration)
		getter := controllers.NewRestConfigGetter(&rest.Config{Host: url}, "default")
		Expect(ac.Init(getter, "default", "secret")).To(Succeed())
		controllers.WrapActionConfigSkipReachable(ac)

		Expect(ac.KubeClient.IsReachable()).To(Succeed())

		uninst := action.NewUninstall(ac)
		_, err := uninst.Run("missing-release")
		Expect(err).To(HaveOccurred())
	})

	It("composes with EnableFastSSAUpgrade without re-enabling /version pings or losing parallel apply", func() {
		nsName := randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		rec := &versionCountingRT{}
		cfg := rest.CopyConfig(testEnv.Config)
		cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			rec.base = rt
			return rec
		}

		ac := new(action.Configuration)
		getter := controllers.NewRestConfigGetter(cfg, nsName)
		Expect(ac.Init(getter, nsName, "secret")).To(Succeed())
		controllers.WrapActionConfigSkipReachable(ac)

		restore := controllers.EnableFastSSAUpgrade(ac)
		_, ok := ac.KubeClient.(kube.InterfaceWaitOptions)
		Expect(ok).To(BeTrue())
		Expect(ac.KubeClient.IsReachable()).To(Succeed())
		Expect(rec.versionCalls.Load()).To(Equal(int64(0)))

		// Verify parallel SSA upgrade actually engages (0 per-object ConfigMap GETs).
		cmRec := &helmCountingRT{}
		cfgCM := rest.CopyConfig(testEnv.Config)
		cfgCM.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			cmRec.base = rt
			return cmRec
		}
		newAC := func(parallel bool) *action.Configuration {
			cfgAC := new(action.Configuration)
			Expect(cfgAC.Init(controllers.NewRestConfigGetter(cfgCM, nsName), nsName, "secret")).To(Succeed())
			controllers.WrapActionConfigSkipReachable(cfgAC)
			if parallel {
				controllers.EnableFastSSAUpgrade(cfgAC)
			}
			return cfgAC
		}
		relName := "comp-" + randomString()
		const objCount = 4
		inst := action.NewInstall(newAC(false))
		inst.ReleaseName = relName
		inst.Namespace = nsName
		inst.ServerSideApply = true
		inst.ForceConflicts = true
		inst.WaitStrategy = kube.HookOnlyStrategy
		_, err := inst.Run(buildConfigMapHelmChart(objCount), map[string]any{"v": testValue1})
		Expect(err).To(BeNil())

		cmRec.reset()
		upg := action.NewUpgrade(newAC(true))
		upg.Namespace = nsName
		upg.ServerSideApply = testTrueValue
		upg.ForceConflicts = true
		upg.MaxHistory = 2
		upg.WaitStrategy = kube.HookOnlyStrategy
		_, err = upg.Run(relName, buildConfigMapHelmChart(objCount), map[string]any{"v": testValue2})
		Expect(err).To(BeNil())
		Expect(cmRec.getCMs.Load()).To(Equal(int64(0)))
		Expect(cmRec.patCMs.Load()).To(Equal(int64(objCount)))

		restore()
		Expect(ac.KubeClient.IsReachable()).To(Succeed())
		Expect(rec.versionCalls.Load()).To(Equal(int64(0)))
	})
})
