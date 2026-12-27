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
	"bytes"
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	testRunningVersion  = "v1.19.0"
	testPreviousVersion = "v1.18.0"
	testStaleHashPrefix = "stale-hash-"
)

// initTestState describes what the ClusterSummary status recorded before the init container runs.
type initTestState struct {
	hashComputedBy string
	// deployedChartVersion is the chart version recorded in HelmReleaseSummaries
	deployedChartVersion string
	// noHelmHash is true when the Helm feature has no hash, as after drift was detected
	noHelmHash bool
}

// createClusterSummaryForInit creates, in envtest, a ClusterSummary with one Helm chart (version
// testChartVersion100) whose Helm feature is Provisioned. The hashes stored in the status are stale, as if
// computed by a different hash implementation, and state decides what else is recorded.
func createClusterSummaryForInit(state initTestState) *configv1beta1.ClusterSummary {
	clusterNamespace := randomString()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterNamespace}}
	Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
	Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: clusterNamespace},
	}
	Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
	Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

	requestChart := configv1beta1.HelmChart{
		RepositoryURL:    testRepoURLNginxStable,
		RepositoryName:   testRepoNameNginxStable,
		ChartName:        testChartNameNginxIngress,
		ReleaseName:      testReleaseNameNginxLatest,
		ReleaseNamespace: testNginxRepo,
		ChartVersion:     testChartVersion100,
		HelmChartAction:  configv1beta1.HelmChartActionInstall,
	}

	clusterSummary := &configv1beta1.ClusterSummary{
		ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: clusterNamespace},
		Spec: configv1beta1.ClusterSummarySpec{
			ClusterNamespace: clusterNamespace,
			ClusterName:      cluster.Name,
			ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			ClusterProfileSpec: configv1beta1.Spec{
				SyncMode:   configv1beta1.SyncModeContinuousWithDriftDetection,
				HelmCharts: []configv1beta1.HelmChart{requestChart},
			},
		},
	}
	Expect(testEnv.Create(context.TODO(), clusterSummary)).To(Succeed())
	Expect(waitForObject(context.TODO(), testEnv.Client, clusterSummary)).To(Succeed())

	currentClusterSummary := &configv1beta1.ClusterSummary{}
	Expect(testEnv.Get(context.TODO(),
		types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
		currentClusterSummary)).To(Succeed())

	currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
		{
			FeatureID:      libsveltosv1beta1.FeatureHelm,
			Status:         libsveltosv1beta1.FeatureStatusProvisioned,
			Hash:           []byte(testStaleHashPrefix + "feature"),
			HashComputedBy: state.hashComputedBy,
		},
	}
	if state.noHelmHash {
		currentClusterSummary.Status.FeatureSummaries[0].Hash = nil
		currentClusterSummary.Status.FeatureSummaries[0].Status = libsveltosv1beta1.FeatureStatusProvisioning
	}
	currentClusterSummary.Status.HelmReleaseSummaries = []configv1beta1.HelmChartSummary{
		{
			ReleaseName:      requestChart.ReleaseName,
			ReleaseNamespace: requestChart.ReleaseNamespace,
			Status:           configv1beta1.HelmChartStatusManaging,
			ValuesHash:       []byte(testStaleHashPrefix + "values"),
			PatchesHash:      []byte(testStaleHashPrefix + "patches"),
			ChartVersion:     state.deployedChartVersion,
		},
	}
	Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())

	Eventually(func() bool {
		err := testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)
		return err == nil && len(currentClusterSummary.Status.FeatureSummaries) == 1 &&
			len(currentClusterSummary.Status.HelmReleaseSummaries) == 1
	}, timeout, pollingInterval).Should(BeTrue())

	return currentClusterSummary
}

// runInitContainer runs the init container work, running version, on the ClusterSummary and returns
// the ClusterSummary as it is stored afterwards.
func runInitContainer(clusterSummary *configv1beta1.ClusterSummary, version string) *configv1beta1.ClusterSummary {
	logger := textlogger.NewLogger(textlogger.NewConfig())

	Expect(controllers.UpdateClusterSummaryHelmHashes(context.TODO(), testEnv.Client, "", version,
		clusterSummary, logger)).To(Succeed())

	// Read from the API server: the cache could still hold the ClusterSummary as it was before the
	// init container ran, which would make a check for hashes left alone pass for the wrong reason.
	current := &configv1beta1.ClusterSummary{}
	Expect(testEnv.GetAPIReader().Get(context.TODO(),
		types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
		current)).To(Succeed())
	return current
}

// expectHashesUntouched verifies the init container did not change any stored hash
func expectHashesUntouched(clusterSummary *configv1beta1.ClusterSummary) {
	Expect(clusterSummary.Status.FeatureSummaries).To(HaveLen(1))
	Expect(string(clusterSummary.Status.FeatureSummaries[0].Hash)).To(Equal(testStaleHashPrefix + "feature"))
	Expect(clusterSummary.Status.HelmReleaseSummaries).To(HaveLen(1))
	Expect(string(clusterSummary.Status.HelmReleaseSummaries[0].ValuesHash)).To(Equal(testStaleHashPrefix + "values"))
	Expect(string(clusterSummary.Status.HelmReleaseSummaries[0].PatchesHash)).To(Equal(testStaleHashPrefix + "patches"))
}

var _ = Describe("Init container work", func() {
	It("updateClusterSummaryHelmHashes refreshes ValuesHash and PatchesHash without triggering a redeploy", func() {
		clusterNamespace := randomString()

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterNamespace}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: clusterNamespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		requestChart := configv1beta1.HelmChart{
			RepositoryURL:    testRepoURLNginxStable,
			RepositoryName:   testRepoNameNginxStable,
			ChartName:        testChartNameNginxIngress,
			ReleaseName:      testReleaseNameNginxLatest,
			ReleaseNamespace: testNginxRepo,
			ChartVersion:     testChartVersion100,
			HelmChartAction:  configv1beta1.HelmChartActionInstall,
		}

		clusterSummary := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: clusterNamespace,
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: clusterNamespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					SyncMode:   configv1beta1.SyncModeContinuousWithDriftDetection,
					HelmCharts: []configv1beta1.HelmChart{requestChart},
					Patches: []libsveltosv1beta1.Patch{
						{
							Patch: testManagedAnnotationPatch,
							Target: &libsveltosv1beta1.PatchSelector{
								Kind: testKindDeployment,
							},
						},
					},
				},
			},
		}
		Expect(testEnv.Create(context.TODO(), clusterSummary)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, clusterSummary)).To(Succeed())

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())

		// Simulate the state right before an addon-controller upgrade: the feature is
		// already Provisioned, and the stored hashes are stale/wrong (as if computed by an
		// older, different hash implementation).
		currentClusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{
				FeatureID: libsveltosv1beta1.FeatureHelm,
				Status:    libsveltosv1beta1.FeatureStatusProvisioned,
				Hash:      []byte(randomString()),
			},
		}
		currentClusterSummary.Status.HelmReleaseSummaries = []configv1beta1.HelmChartSummary{
			{
				ReleaseName:      requestChart.ReleaseName,
				ReleaseNamespace: requestChart.ReleaseNamespace,
				Status:           configv1beta1.HelmChartStatusManaging,
				ValuesHash:       []byte("stale-values-hash"),
				PatchesHash:      []byte("stale-patches-hash"),
			},
		}
		Expect(testEnv.Status().Update(context.TODO(), currentClusterSummary)).To(Succeed())
		// Wait for the cache to hold the status just written
		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
				currentClusterSummary)
			return err == nil && len(currentClusterSummary.Status.FeatureSummaries) == 1
		}, timeout, pollingInterval).Should(BeTrue())

		logger := textlogger.NewLogger(textlogger.NewConfig())

		expectedPatchesHash, err := controllers.GetHelmChartPatchesHash(context.TODO(), currentClusterSummary, nil, logger)
		Expect(err).To(BeNil())
		Expect(expectedPatchesHash).ToNot(Equal([]byte("stale-patches-hash")))

		Expect(controllers.UpdateClusterSummaryHelmHashes(context.TODO(), testEnv.Client, "", testRunningVersion,
			currentClusterSummary, logger)).To(Succeed())

		Eventually(func() bool {
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
				currentClusterSummary)
			if err != nil {
				return false
			}
			if len(currentClusterSummary.Status.HelmReleaseSummaries) != 1 {
				return false
			}
			rs := currentClusterSummary.Status.HelmReleaseSummaries[0]
			return bytes.Equal(rs.PatchesHash, expectedPatchesHash) &&
				string(rs.ValuesHash) != "stale-values-hash"
		}, timeout, pollingInterval).Should(BeTrue())

		// Refreshing the stored hashes must not, by itself, mark the feature for redeploy:
		// no reset of Status/Hash, that decision belongs to the main reconcile loop, not to
		// this startup pre-warm step.
		for i := range currentClusterSummary.Status.FeatureSummaries {
			if currentClusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureHelm {
				Expect(currentClusterSummary.Status.FeatureSummaries[i].Status).To(
					Equal(libsveltosv1beta1.FeatureStatusProvisioned))
			}
		}
	})

	It("updateClusterSummaryHelmHashes refreshes the hashes and records the version when the hash was computed by another version",
		func() {
			clusterSummary := createClusterSummaryForInit(initTestState{hashComputedBy: testPreviousVersion})

			current := runInitContainer(clusterSummary, testRunningVersion)

			Expect(string(current.Status.FeatureSummaries[0].Hash)).ToNot(Equal(testStaleHashPrefix + "feature"))
			Expect(current.Status.FeatureSummaries[0].HashComputedBy).To(Equal(testRunningVersion))
			Expect(string(current.Status.HelmReleaseSummaries[0].ValuesHash)).ToNot(Equal(testStaleHashPrefix + "values"))
		})

	It("updateClusterSummaryHelmHashes refreshes the hashes when no version was recorded", func() {
		clusterSummary := createClusterSummaryForInit(initTestState{})

		current := runInitContainer(clusterSummary, testRunningVersion)

		Expect(string(current.Status.FeatureSummaries[0].Hash)).ToNot(Equal(testStaleHashPrefix + "feature"))
		Expect(current.Status.FeatureSummaries[0].HashComputedBy).To(Equal(testRunningVersion))
	})

	It("updateClusterSummaryHelmHashes leaves the hashes alone when they were computed by the running version", func() {
		clusterSummary := createClusterSummaryForInit(initTestState{hashComputedBy: testRunningVersion})

		current := runInitContainer(clusterSummary, testRunningVersion)

		expectHashesUntouched(current)
	})

	It("updateClusterSummaryHelmHashes does not store a hash when the Helm feature has none", func() {
		// No hash is what asks for the feature to be deployed, as when drift is detected
		clusterSummary := createClusterSummaryForInit(initTestState{
			hashComputedBy: testPreviousVersion,
			noHelmHash:     true,
		})

		current := runInitContainer(clusterSummary, testRunningVersion)

		Expect(current.Status.FeatureSummaries[0].Hash).To(BeEmpty())
		Expect(current.Status.FeatureSummaries[0].Status).To(Equal(libsveltosv1beta1.FeatureStatusProvisioning))
		Expect(string(current.Status.HelmReleaseSummaries[0].ValuesHash)).To(Equal(testStaleHashPrefix + "values"))
		Expect(string(current.Status.HelmReleaseSummaries[0].PatchesHash)).To(Equal(testStaleHashPrefix + "patches"))
	})

	It("updateClusterSummaryHelmHashes does not trust a main or empty version", func() {
		for _, version := range []string{"main", ""} {
			clusterSummary := createClusterSummaryForInit(initTestState{hashComputedBy: version})

			current := runInitContainer(clusterSummary, version)

			Expect(string(current.Status.FeatureSummaries[0].Hash)).ToNot(Equal(testStaleHashPrefix + "feature"))
			Expect(string(current.Status.HelmReleaseSummaries[0].ValuesHash)).ToNot(Equal(testStaleHashPrefix + "values"))
		}
	})

	It("updateClusterSummaryHelmHashes leaves the hashes alone when the chart version changed since it was deployed",
		func() {
			// The profile asks for testChartVersion100, 0.9.0 is deployed
			clusterSummary := createClusterSummaryForInit(initTestState{
				hashComputedBy:       testPreviousVersion,
				deployedChartVersion: "0.9.0",
			})

			current := runInitContainer(clusterSummary, testRunningVersion)

			expectHashesUntouched(current)
		})

	It("updateClusterSummaryHelmHashes refreshes the hashes when the deployed chart version is the requested one",
		func() {
			clusterSummary := createClusterSummaryForInit(initTestState{
				hashComputedBy:       testPreviousVersion,
				deployedChartVersion: strings.TrimPrefix(testChartVersion100, "v"),
			})

			current := runInitContainer(clusterSummary, testRunningVersion)

			Expect(string(current.Status.FeatureSummaries[0].Hash)).ToNot(Equal(testStaleHashPrefix + "feature"))
		})

	It("getInitWorkerCount uses one worker per instance, up to MaxInitWorkers", func() {
		Expect(controllers.GetInitWorkerCount(0)).To(Equal(0))
		Expect(controllers.GetInitWorkerCount(1)).To(Equal(1))
		Expect(controllers.GetInitWorkerCount(controllers.MaxInitWorkers - 1)).To(Equal(controllers.MaxInitWorkers - 1))
		Expect(controllers.GetInitWorkerCount(controllers.MaxInitWorkers)).To(Equal(controllers.MaxInitWorkers))
		Expect(controllers.GetInitWorkerCount(controllers.MaxInitWorkers * 20)).To(Equal(controllers.MaxInitWorkers))
	})

	It("runConcurrently processes every index exactly once", func() {
		const count = 100
		var mu sync.Mutex
		processed := make(map[int]int)

		controllers.RunConcurrently(context.TODO(), count, func(index int) {
			mu.Lock()
			defer mu.Unlock()
			processed[index]++
		})

		Expect(processed).To(HaveLen(count))
		for i := 0; i < count; i++ {
			Expect(processed[i]).To(Equal(1))
		}
	})

	It("runConcurrently never runs more than MaxInitWorkers calls at the same time", func() {
		const count = 100
		var current, peak int32

		controllers.RunConcurrently(context.TODO(), count, func(index int) {
			running := atomic.AddInt32(&current, 1)
			for {
				p := atomic.LoadInt32(&peak)
				if running <= p || atomic.CompareAndSwapInt32(&peak, p, running) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			atomic.AddInt32(&current, -1)
		})

		Expect(int(atomic.LoadInt32(&peak))).To(BeNumerically("<=", controllers.MaxInitWorkers))
		Expect(int(atomic.LoadInt32(&peak))).To(BeNumerically(">", 1))
	})

	It("runConcurrently stops handing out work once the context is canceled", func() {
		const count = 1000
		ctx, cancel := context.WithCancel(context.TODO())
		var processed int32

		controllers.RunConcurrently(ctx, count, func(index int) {
			if atomic.AddInt32(&processed, 1) == 1 {
				cancel()
			}
		})

		Expect(int(atomic.LoadInt32(&processed))).To(BeNumerically("<", count))
	})
})
