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
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/resource"
	"k8s.io/client-go/rest"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
)

type helmCountingRT struct {
	base   http.RoundTripper
	getCMs atomic.Int64
	patCMs atomic.Int64
}

func (c *helmCountingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	p := req.URL.Path
	switch {
	case strings.Contains(p, "/configmaps/") && req.Method == http.MethodGet:
		c.getCMs.Add(1)
	case strings.Contains(p, "/configmaps/") && req.Method == http.MethodPatch:
		c.patCMs.Add(1)
	}
	return c.base.RoundTrip(req)
}

func (c *helmCountingRT) reset() {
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
	It("gates parallel apply on UpgradeOptions.ParallelApply and incompatible flags", func() {
		ssa := string(releasev1.ApplyMethodServerSideApply)
		csa := string(releasev1.ApplyMethodClientSideApply)

		Expect(controllers.UseParallelApply(nil, ssa)).To(BeFalse())
		Expect(controllers.UseParallelApply(&configv1beta1.HelmOptions{}, ssa)).To(BeFalse())

		enabled := &configv1beta1.HelmOptions{
			UpgradeOptions: configv1beta1.HelmUpgradeOptions{ParallelApply: true},
		}
		Expect(controllers.UseParallelApply(enabled, ssa)).To(BeTrue())
		Expect(controllers.UseParallelApply(enabled, csa)).To(BeFalse())
		Expect(controllers.UseParallelApply(enabled, "")).To(BeFalse())

		withForce := enabled.DeepCopy()
		withForce.UpgradeOptions.Force = true
		Expect(controllers.UseParallelApply(withForce, ssa)).To(BeFalse())

		withCleanupOnFail := enabled.DeepCopy()
		withCleanupOnFail.UpgradeOptions.CleanupOnFail = true
		Expect(controllers.UseParallelApply(withCleanupOnFail, ssa)).To(BeFalse())

		withAtomic := enabled.DeepCopy()
		withAtomic.Atomic = true
		Expect(controllers.UseParallelApply(withAtomic, ssa)).To(BeFalse())
	})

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

	It("applies SSA upgrades without per-object GETs and falls back on deletions", func() {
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

	It("continues applying remaining objects and waves when a middle object is rejected and returns the error", func() {
		nsName := randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		ch := &chartv2.Chart{
			Metadata: &chartv2.Metadata{
				Name:       "fast-ssa-partial-err",
				Version:    outdatedCheckChartVersion,
				APIVersion: testHelmChartAPIV2,
			},
			Templates: []*chartcommon.File{
				{
					Name: "templates/01-cm-before.yaml",
					Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-before
data:
  v: "{{ .Values.v }}"
`),
				},
				{
					Name: "templates/02-cm-immutable.yaml",
					Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-immutable
immutable: true
data:
  v: "{{ .Values.v }}"
`),
				},
				{
					Name: "templates/03-cm-after.yaml",
					Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: {{ .Release.Name }}-after
data:
  v: "{{ .Values.v }}"
`),
				},
				{
					Name: "templates/04-secret-next-wave.yaml",
					Data: []byte(`apiVersion: v1
kind: Secret
metadata:
  name: {{ .Release.Name }}-next-wave
stringData:
  v: "{{ .Values.v }}"
`),
				},
			},
		}

		newActionCfg := func(fastUpgrade bool) *action.Configuration {
			ac := new(action.Configuration)
			getter := controllers.NewRestConfigGetter(rest.CopyConfig(testEnv.Config), nsName)
			Expect(ac.Init(getter, nsName, "secret")).To(Succeed())
			if fastUpgrade {
				controllers.EnableFastSSAUpgrade(ac)
			}
			return ac
		}

		relName := "err-" + randomString()
		inst := action.NewInstall(newActionCfg(false))
		inst.ReleaseName = relName
		inst.Namespace = nsName
		inst.ServerSideApply = true
		inst.ForceConflicts = true
		inst.WaitStrategy = kube.HookOnlyStrategy
		_, err := inst.Run(ch, map[string]any{"v": testValue1})
		Expect(err).To(BeNil())

		upg := action.NewUpgrade(newActionCfg(true))
		upg.Namespace = nsName
		upg.ServerSideApply = testTrueValue
		upg.ForceConflicts = true
		upg.MaxHistory = 2
		upg.WaitStrategy = kube.HookOnlyStrategy
		_, err = upg.Run(relName, ch, map[string]any{"v": testValue2})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("immutable"))

		// Sibling objects in the same wave and objects in subsequent waves must still be updated.
		cmBefore := &corev1.ConfigMap{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: nsName, Name: relName + "-before"}, cmBefore)).To(Succeed())
		Expect(cmBefore.Data["v"]).To(Equal(testValue2))

		cmAfter := &corev1.ConfigMap{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: nsName, Name: relName + "-after"}, cmAfter)).To(Succeed())
		Expect(cmAfter.Data["v"]).To(Equal(testValue2))

		cmImmutable := &corev1.ConfigMap{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: nsName, Name: relName + "-immutable"}, cmImmutable)).To(Succeed())
		Expect(cmImmutable.Data["v"]).To(Equal(testValue1))

		secNextWave := &corev1.Secret{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: nsName, Name: relName + "-next-wave"}, secNextWave)).To(Succeed())
		Expect(string(secNextWave.Data["v"])).To(Equal(testValue2))
	})
})
