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
	"errors"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/projectsveltos/addon-controller/controllers"
)

var _ = Describe("Reading the current Helm release", func() {
	var (
		nsName  string
		rec     *helmCountingRT
		ctx     context.Context
		release string
	)

	const objCount = 12

	BeforeEach(func() {
		nsName = randomString()
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		rec = &helmCountingRT{}
		cfg := rest.CopyConfig(testEnv.Config)
		cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
			rec.base = rt
			return rec
		}
		ctx = controllers.WithRestConfig(context.TODO(), cfg)

		release = "rel-" + randomString()
		ac := new(action.Configuration)
		Expect(ac.Init(controllers.NewRestConfigGetter(cfg, nsName), nsName, "secret")).To(Succeed())
		inst := action.NewInstall(ac)
		inst.ReleaseName = release
		inst.Namespace = nsName
		inst.ServerSideApply = true
		inst.ForceConflicts = true
		inst.WaitStrategy = kube.HookOnlyStrategy
		_, err := inst.Run(buildConfigMapHelmChart(objCount), map[string]any{"v": testValue1})
		Expect(err).To(BeNil())
	})

	It("returns the release metadata without fetching the release objects one by one", func() {
		rec.reset()

		info, err := controllers.GetReleaseInfo(ctx, release, nsName, "", &controllers.RegistryClientOptions{}, false)
		Expect(err).To(BeNil())

		Expect(info.ReleaseName).To(Equal(release))
		Expect(info.ReleaseNamespace).To(Equal(nsName))
		Expect(info.Revision).To(Equal("1"))
		Expect(info.Status).To(Equal(releasecommon.StatusDeployed.String()))
		Expect(info.ChartVersion).To(Equal(outdatedCheckChartVersion))
		Expect(info.Values).To(HaveKeyWithValue("v", testValue1))
		Expect(info.ApplyMethod).To(Equal(string(releasev1.ApplyMethodServerSideApply)))

		// The release is read from its storage Secret. Helm's Status action would also GET
		// every object of the release manifest, one round trip per object.
		Expect(rec.getCMs.Load()).To(Equal(int64(0)))
	})

	It("reports a missing release as driver.ErrReleaseNotFound", func() {
		_, err := controllers.GetReleaseInfo(ctx, "missing-"+randomString(), nsName, "",
			&controllers.RegistryClientOptions{}, false)
		Expect(err).ToNot(BeNil())
		Expect(errors.Is(err, driver.ErrReleaseNotFound)).To(BeTrue())
	})
})
