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
	"net/http"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"helm.sh/helm/v4/pkg/action"
	chartcommon "helm.sh/helm/v4/pkg/chart/common"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/kube"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest"

	"github.com/projectsveltos/addon-controller/controllers"
)

type helmCountingRT struct {
	base    http.RoundTripper
	openAPI atomic.Int64
	getCMs  atomic.Int64
	patCMs  atomic.Int64
}

func (c *helmCountingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	p := req.URL.Path
	switch {
	case strings.HasPrefix(p, "/openapi"):
		c.openAPI.Add(1)
	case strings.Contains(p, "/configmaps/") && req.Method == http.MethodGet:
		c.getCMs.Add(1)
	case strings.Contains(p, "/configmaps/") && req.Method == http.MethodPatch:
		c.patCMs.Add(1)
	}
	return c.base.RoundTrip(req)
}

func (c *helmCountingRT) reset() {
	c.openAPI.Store(0)
	c.getCMs.Store(0)
	c.patCMs.Store(0)
}

const testHelmChartAPIV2 = "v2"

func buildConfigMapHelmChart(count int) *chartv2.Chart {
	ch := &chartv2.Chart{
		Metadata: &chartv2.Metadata{
			Name:       "fast-ssa-test",
			Version:    outdatedCheckChartVersion,
			APIVersion: testHelmChartAPIV2,
		},
	}
	for i := range count {
		ch.Templates = append(ch.Templates, &chartcommon.File{
			Name: fmt.Sprintf("templates/cm-%02d.yaml", i),
			Data: []byte(fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-%02d
data:
  v: "{{ .Values.v }}"
`, i)),
		})
	}
	return ch
}

var _ = Describe("Fast Helm SSA upgrade", func() {
	It("splits Helm ResourceList into same-kind waves while preserving order and splitting duplicates", func() {
		mk := func(kind, name string) *resource.Info {
			return &resource.Info{
				Namespace: outdatedCheckReleaseNamespace,
				Name:      name,
				Mapping: &meta.RESTMapping{
					GroupVersionKind: schema.GroupVersionKind{Version: testV1APIVersion, Kind: kind},
				},
			}
		}
		list := kube.ResourceList{
			mk("Namespace", "n1"),
			mk(testKindConfigMap, "c1"),
			mk(testKindConfigMap, "c2"),
			mk(testKindConfigMap, "c2"),
			mk("Service", "s1"),
			mk("Service", "s2"),
		}
		waves := controllers.SplitSameKindWaves(list)
		Expect(waves).To(HaveLen(4))
		Expect(waves[0]).To(HaveLen(1))
		Expect(waves[1]).To(HaveLen(2))
		Expect(waves[2]).To(HaveLen(1))
		Expect(waves[3]).To(HaveLen(2))
	})

	It("applies SSA upgrades without OpenAPI downloads or per-object GETs and falls back on deletions", func() {
		nsName := randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		rec := &helmCountingRT{}
		cfg := rest.CopyConfig(testEnv.Config)
		cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			rec.base = rt
			return rec
		}

		newActionCfg := func(fastUpgrade bool) *action.Configuration {
			ac := new(action.Configuration)
			getter := controllers.NewRestConfigGetter(cfg, nsName)
			Expect(ac.Init(getter, nsName, "secret")).To(Succeed())
			controllers.WrapActionConfigFast(ac)
			if fastUpgrade {
				controllers.EnableFastSSAUpgrade(ac)
			}
			return ac
		}

		releaseName := "rel-" + randomString()
		const objCount = 12

		inst := action.NewInstall(newActionCfg(false))
		inst.ReleaseName = releaseName
		inst.Namespace = nsName
		inst.ServerSideApply = true
		inst.ForceConflicts = true
		inst.WaitStrategy = kube.HookOnlyStrategy
		_, err := inst.Run(buildConfigMapHelmChart(objCount), map[string]any{"v": testValue1})
		Expect(err).To(BeNil())

		rec.reset()
		upg := action.NewUpgrade(newActionCfg(true))
		upg.Namespace = nsName
		upg.ServerSideApply = testTrueValue
		upg.ForceConflicts = true
		upg.MaxHistory = 2
		upg.WaitStrategy = kube.HookOnlyStrategy
		_, err = upg.Run(releaseName, buildConfigMapHelmChart(objCount), map[string]any{"v": testValue2})
		Expect(err).To(BeNil())

		Expect(rec.openAPI.Load()).To(Equal(int64(0)))
		Expect(rec.getCMs.Load()).To(Equal(int64(0)))
		Expect(rec.patCMs.Load()).To(Equal(int64(objCount)))

		for i := range objCount {
			cm := &corev1.ConfigMap{}
			Expect(testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: nsName, Name: fmt.Sprintf("%s-%02d", releaseName, i)}, cm)).To(Succeed())
			Expect(cm.Data["v"]).To(Equal(testValue2))
		}

		// Shrinking the chart from 12 to 8 objects must fall back to stock Helm Update
		// and delete the 4 removed ConfigMaps.
		upgShrink := action.NewUpgrade(newActionCfg(true))
		upgShrink.Namespace = nsName
		upgShrink.ServerSideApply = testTrueValue
		upgShrink.ForceConflicts = true
		upgShrink.MaxHistory = 2
		upgShrink.WaitStrategy = kube.HookOnlyStrategy
		_, err = upgShrink.Run(releaseName, buildConfigMapHelmChart(8), map[string]any{"v": "v3"})
		Expect(err).To(BeNil())

		for i := 8; i < objCount; i++ {
			cm := &corev1.ConfigMap{}
			getErr := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: nsName, Name: fmt.Sprintf("%s-%02d", releaseName, i)}, cm)
			Expect(apierrors.IsNotFound(getErr)).To(BeTrue())
		}
	})

	It("renders templates gated on .Capabilities.APIVersions.Has for CRDs installed by the same chart", func() {
		nsName := randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		ac := new(action.Configuration)
		getter := controllers.NewRestConfigGetter(rest.CopyConfig(testEnv.Config), nsName)
		Expect(ac.Init(getter, nsName, "secret")).To(Succeed())
		controllers.WrapActionConfigFast(ac)

		crdGroup := "cap" + randomString() + ".example.com"
		gatedChart := &chartv2.Chart{
			Metadata: &chartv2.Metadata{
				Name:       "cap-gated",
				Version:    outdatedCheckChartVersion,
				APIVersion: testHelmChartAPIV2,
			},
			Files: []*chartcommon.File{
				{
					Name: "crds/widget.yaml",
					Data: []byte(fmt.Sprintf(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.%s
spec:
  group: %s
  scope: Cluster
  names:
    kind: Widget
    listKind: WidgetList
    plural: widgets
    singular: widget
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        x-kubernetes-preserve-unknown-fields: true
`, crdGroup, crdGroup)),
				},
			},
			Templates: []*chartcommon.File{
				{
					Name: "templates/gated.yaml",
					Data: []byte(fmt.Sprintf(`{{- if .Capabilities.APIVersions.Has "%s/v1" }}
apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-gated
data:
  rendered: "yes"
{{- end }}
`, crdGroup)),
				},
			},
		}

		relName := "cap-" + randomString()
		inst := action.NewInstall(ac)
		inst.ReleaseName = relName
		inst.Namespace = nsName
		inst.ServerSideApply = true
		inst.ForceConflicts = true
		inst.WaitStrategy = kube.HookOnlyStrategy
		_, err := inst.Run(gatedChart, nil)
		Expect(err).To(BeNil())

		gatedCM := &corev1.ConfigMap{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: nsName, Name: relName + "-gated"}, gatedCM)).To(Succeed())
		Expect(gatedCM.Data["rendered"]).To(Equal("yes"))
	})
})
