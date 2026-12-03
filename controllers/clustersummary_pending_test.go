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

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

var _ = Describe("ClusterSummary pending features", func() {
	var logger logr.Logger
	var clusterProfile *configv1beta1.ClusterProfile
	var clusterSummary *configv1beta1.ClusterSummary
	var configMap *corev1.ConfigMap
	var cluster *clusterv1.Cluster

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig())

		clusterProfile = &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterProfileNamePrefix + randomString(),
			},
		}

		clusterName := randomString()
		clusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind,
					clusterProfile.Name, clusterName, false),
				Namespace: randomString(),
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: randomString(),
				ClusterName:      clusterName,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}

		// The Cluster must exist: referenced resources are only part of the hash once their namespace
		// can be instantiated for the Cluster
		cluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterSummary.Spec.ClusterName,
				Namespace: clusterSummary.Spec.ClusterNamespace,
			},
		}

		configMap = createConfigMapWithPolicy(randomString(), randomString(), randomString())
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Namespace: configMap.Namespace,
				Name:      configMap.Name,
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
		}
	})

	// deployedResourcesFeatureSummary returns the FeatureSummary left by a successful deployment
	// of the Resources feature with the configuration currently in the fake client.
	deployedResourcesFeatureSummary := func(c client.Client) configv1beta1.FeatureSummary {
		hash, references, err := controllers.ResourcesConfiguration(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())

		return configv1beta1.FeatureSummary{
			FeatureID:          libsveltosv1beta1.FeatureResources,
			Hash:               hash,
			ReferenceHashes:    references,
			ReferencesRecorded: true,
			Status:             libsveltosv1beta1.FeatureStatusProvisioned,
		}
	}

	// addConfigMapReference creates a ConfigMap in c and makes the ClusterSummary reference it
	addConfigMapReference := func(c client.Client) *corev1.ConfigMap {
		newConfigMap := createConfigMapWithPolicy(randomString(), randomString(), randomString())
		Expect(c.Create(context.TODO(), newConfigMap)).To(Succeed())
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = append(clusterSummary.Spec.ClusterProfileSpec.PolicyRefs,
			configv1beta1.PolicyRef{
				Namespace: newConfigMap.Namespace,
				Name:      newConfigMap.Name,
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			})
		return newConfigMap
	}

	configMapItem := func(cm *corev1.ConfigMap, change configv1beta1.PendingChange) configv1beta1.PendingItem {
		return configv1beta1.PendingItem{
			Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind), Namespace: cm.Namespace, Name: cm.Name,
			Change: change,
		}
	}

	runUpdatePendingFeatures := func(c client.Client) {
		reconciler := getClusterSummaryReconciler(c, nil)
		clusterSummaryScope := getClusterSummaryScope(c, logger, clusterProfile, clusterSummary)
		controllers.UpdatePendingFeatures(reconciler, context.TODO(), clusterSummaryScope, logger)
	}

	It("reports nothing when no feature is configured or deployed", func() {
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = nil

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(BeEmpty())
	})

	It("reports nothing when the deployed configuration is the desired one", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(BeEmpty())
	})

	It("reports ConfigurationChanged when a referenced ConfigMap changed after the deployment", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

		currentConfigMap := &corev1.ConfigMap{}
		Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(configMap), currentConfigMap)).To(Succeed())
		currentConfigMap.Data["policy0.yaml"] = randomString()
		Expect(c.Update(context.TODO(), currentConfigMap)).To(Succeed())

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
		Expect(clusterSummary.Status.PendingFeatures[0].FeatureID).To(Equal(libsveltosv1beta1.FeatureResources))
		Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
		Expect(clusterSummary.Status.PendingFeatures[0].Message).To(BeNil())
	})

	It("reports ConfigurationChanged when the ClusterSummary spec changed after the deployment", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

		clusterSummary.Spec.ClusterProfileSpec.Tier = 50

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
		Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
	})

	It("reports only the features with changes", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{
				RepositoryURL:    testHTTPRepoURL,
				RepositoryName:   randomString(),
				ChartName:        randomString(),
				ChartVersion:     outdatedCheckChartVersion,
				ReleaseName:      randomString(),
				ReleaseNamespace: randomString(),
			},
		}

		// helmHash resolves the Cluster through the management cluster client rather than the client
		// passed in. So the Cluster has to exist there too, not only in the fake client.
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterSummary.Spec.ClusterNamespace}}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())
		mgmtCluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: clusterSummary.Spec.ClusterNamespace,
				Name:      clusterSummary.Spec.ClusterName,
			},
		}
		Expect(testEnv.Create(context.TODO(), mgmtCluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, mgmtCluster)).To(Succeed())

		helmHash, err := controllers.HelmHash(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			deployedResourcesFeatureSummary(c),
			{FeatureID: libsveltosv1beta1.FeatureHelm, Hash: helmHash, Status: libsveltosv1beta1.FeatureStatusProvisioned},
		}

		clusterSummary.Spec.ClusterProfileSpec.HelmCharts[0].ChartVersion = v2_0_0

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
		Expect(clusterSummary.Status.PendingFeatures[0].FeatureID).To(Equal(libsveltosv1beta1.FeatureHelm))
		Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
	})

	It("reports NotDeployed when a configured feature was never deployed", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
		Expect(clusterSummary.Status.PendingFeatures[0].FeatureID).To(Equal(libsveltosv1beta1.FeatureResources))
		Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonNotDeployed))
	})

	It("reports NotDeployed when the feature failed before a hash was stored", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusFailed},
		}

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
		Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonNotDeployed))
	})

	It("reports PendingRemoval when a deployed feature is not configured anymore", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = nil

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
		Expect(clusterSummary.Status.PendingFeatures[0].FeatureID).To(Equal(libsveltosv1beta1.FeatureResources))
		Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonPendingRemoval))
	})

	It("does not report a feature already removed", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = nil

		// Hash recorded when the feature was removed is the one of an empty configuration
		hash, err := controllers.ResourcesHash(context.TODO(), c, clusterSummary, logger)
		Expect(err).To(BeNil())
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureResources, Hash: hash, Status: libsveltosv1beta1.FeatureStatusRemoved},
		}

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(BeEmpty())
	})

	It("reports EvaluationFailed with the error when the desired configuration cannot be evaluated", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

		failingClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
					opts ...client.GetOption) error {

					if _, ok := obj.(*corev1.ConfigMap); ok {
						return errors.New("injected failure")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()

		runUpdatePendingFeatures(failingClient)

		Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
		Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonEvaluationFailed))
		Expect(clusterSummary.Status.PendingFeatures[0].Message).ToNot(BeNil())
		Expect(*clusterSummary.Status.PendingFeatures[0].Message).To(ContainSubstring("injected failure"))
	})

	It("reports nothing in DryRun mode and drops what was reported before", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeDryRun
		clusterSummary.Status.PendingFeatures = []configv1beta1.PendingFeature{
			{FeatureID: libsveltosv1beta1.FeatureResources, Reason: configv1beta1.PendingReasonNotDeployed},
		}

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(BeEmpty())
	})

	It("drops what was reported before when nothing is pending anymore", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}
		clusterSummary.Status.PendingFeatures = []configv1beta1.PendingFeature{
			{FeatureID: libsveltosv1beta1.FeatureResources, Reason: configv1beta1.PendingReasonConfigurationChanged},
		}

		runUpdatePendingFeatures(c)

		Expect(clusterSummary.Status.PendingFeatures).To(BeEmpty())
	})

	Context("items", func() {
		It("lists the ConfigMap that changed, and not the ones that did not", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
			unchangedConfigMap := addConfigMapReference(c)
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

			currentConfigMap := &corev1.ConfigMap{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(configMap), currentConfigMap)).To(Succeed())
			currentConfigMap.Data["policy0.yaml"] = randomString()
			Expect(c.Update(context.TODO(), currentConfigMap)).To(Succeed())

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			pending := clusterSummary.Status.PendingFeatures[0]
			Expect(pending.Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
			Expect(pending.Items).To(Equal([]configv1beta1.PendingItem{
				configMapItem(configMap, configv1beta1.PendingChangeChanged)}))
			Expect(pending.Items).ToNot(ContainElement(configMapItem(unchangedConfigMap, configv1beta1.PendingChangeChanged)))
			Expect(pending.ItemsTruncated).To(BeFalse())
			Expect(pending.Message).To(BeNil())
		})

		It("lists a ConfigMap that was added to the references", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

			addedConfigMap := addConfigMapReference(c)

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			Expect(clusterSummary.Status.PendingFeatures[0].Items).To(Equal([]configv1beta1.PendingItem{
				configMapItem(addedConfigMap, configv1beta1.PendingChangeAdded)}))
		})

		It("lists a ConfigMap that was removed from the references", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
			removedConfigMap := addConfigMapReference(c)
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = clusterSummary.Spec.ClusterProfileSpec.PolicyRefs[:1]

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			Expect(clusterSummary.Status.PendingFeatures[0].Items).To(Equal([]configv1beta1.PendingItem{
				configMapItem(removedConfigMap, configv1beta1.PendingChangeRemoved)}))
		})

		It("lists every referenced ConfigMap as added when the feature was never deployed", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonNotDeployed))
			Expect(clusterSummary.Status.PendingFeatures[0].Items).To(Equal([]configv1beta1.PendingItem{
				configMapItem(configMap, configv1beta1.PendingChangeAdded)}))
		})

		It("lists every ConfigMap as removed when the feature is not configured anymore", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = nil

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			Expect(clusterSummary.Status.PendingFeatures[0].Reason).To(Equal(configv1beta1.PendingReasonPendingRemoval))
			Expect(clusterSummary.Status.PendingFeatures[0].Items).To(Equal([]configv1beta1.PendingItem{
				configMapItem(configMap, configv1beta1.PendingChangeRemoved)}))
		})

		It("says the change is not in a referenced resource when only the profile settings changed", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

			clusterSummary.Spec.ClusterProfileSpec.Tier = 50

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			pending := clusterSummary.Status.PendingFeatures[0]
			Expect(pending.Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
			Expect(pending.Items).To(BeEmpty())
			Expect(pending.Message).ToNot(BeNil())
			Expect(*pending.Message).To(ContainSubstring("not in a referenced resource"))
		})

		It("says what changed is not known for a feature deployed before references were recorded", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
			deployed := deployedResourcesFeatureSummary(c)
			deployed.ReferenceHashes = nil
			deployed.ReferencesRecorded = false
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployed}

			currentConfigMap := &corev1.ConfigMap{}
			Expect(c.Get(context.TODO(), client.ObjectKeyFromObject(configMap), currentConfigMap)).To(Succeed())
			currentConfigMap.Data["policy0.yaml"] = randomString()
			Expect(c.Update(context.TODO(), currentConfigMap)).To(Succeed())

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			pending := clusterSummary.Status.PendingFeatures[0]
			Expect(pending.Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
			Expect(pending.Items).To(BeEmpty())
			Expect(pending.Message).ToNot(BeNil())
			Expect(*pending.Message).To(ContainSubstring("not known"))
		})

		It("lists at most MaxPendingItems items and says the list is truncated", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}

			for i := 0; i < configv1beta1.MaxPendingItems+10; i++ {
				addConfigMapReference(c)
			}

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			pending := clusterSummary.Status.PendingFeatures[0]
			Expect(pending.Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
			Expect(pending.Items).To(HaveLen(configv1beta1.MaxPendingItems))
			Expect(pending.ItemsTruncated).To(BeTrue())
		})

		It("reports the same items every time nothing changed", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(configMap, cluster).Build()
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{deployedResourcesFeatureSummary(c)}
			for i := 0; i < 5; i++ {
				addConfigMapReference(c)
			}

			runUpdatePendingFeatures(c)
			first := clusterSummary.Status.PendingFeatures
			runUpdatePendingFeatures(c)

			Expect(first).ToNot(BeEmpty())
			Expect(clusterSummary.Status.PendingFeatures).To(Equal(first))
		})
	})

	Context("helm items", func() {
		var chart configv1beta1.HelmChart

		BeforeEach(func() {
			chart = configv1beta1.HelmChart{
				RepositoryURL:    testHTTPRepoURL,
				RepositoryName:   randomString(),
				ChartName:        randomString(),
				ChartVersion:     outdatedCheckChartVersion,
				ReleaseName:      randomString(),
				ReleaseNamespace: randomString(),
			}
			clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = nil
			clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{chart}

			// Chart identity and values are instantiated using the Cluster in the management cluster
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterSummary.Spec.ClusterNamespace}}
			Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())
			mgmtCluster := &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: clusterSummary.Spec.ClusterNamespace,
					Name:      clusterSummary.Spec.ClusterName,
				},
			}
			Expect(testEnv.Create(context.TODO(), mgmtCluster)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, mgmtCluster)).To(Succeed())
		})

		// deployHelm records, as a successful deployment does, the hash of the Helm feature and the
		// release summary of the chart
		deployHelm := func(c client.Client) {
			hash, err := controllers.HelmHash(context.TODO(), c, clusterSummary, logger)
			Expect(err).To(BeNil())
			deployedValuesHash, err := controllers.GetHelmChartValuesHash(context.TODO(), c, &chart, clusterSummary,
				nil, logger)
			Expect(err).To(BeNil())
			clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
				{FeatureID: libsveltosv1beta1.FeatureHelm, Hash: hash, Status: libsveltosv1beta1.FeatureStatusProvisioned},
			}
			clusterSummary.Status.HelmReleaseSummaries = []configv1beta1.HelmChartSummary{
				{
					ReleaseName: chart.ReleaseName, ReleaseNamespace: chart.ReleaseNamespace,
					Status: configv1beta1.HelmChartStatusManaging, ChartName: chart.ChartName,
					RepoURL: chart.RepositoryURL, ChartVersion: chart.ChartVersion,
					ValuesHash: deployedValuesHash,
				},
			}
		}

		helmItem := func(change configv1beta1.PendingChange, detail string) configv1beta1.PendingItem {
			return configv1beta1.PendingItem{
				Kind: "HelmChart", Namespace: chart.ReleaseNamespace, Name: chart.ReleaseName,
				Change: change, Detail: detail,
			}
		}

		It("lists the chart as added when it was never deployed", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			pending := clusterSummary.Status.PendingFeatures[0]
			Expect(pending.Reason).To(Equal(configv1beta1.PendingReasonNotDeployed))
			Expect(pending.Items).To(Equal([]configv1beta1.PendingItem{helmItem(configv1beta1.PendingChangeAdded, "")}))
		})

		It("reports nothing when the deployed chart is the requested one", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
			deployHelm(c)

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(BeEmpty())
		})

		It("lists the version change of a chart", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
			deployHelm(c)

			clusterSummary.Spec.ClusterProfileSpec.HelmCharts[0].ChartVersion = v2_0_0

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			pending := clusterSummary.Status.PendingFeatures[0]
			Expect(pending.Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
			Expect(pending.Items).To(Equal([]configv1beta1.PendingItem{
				helmItem(configv1beta1.PendingChangeChanged, "version: "+outdatedCheckChartVersion+" -> "+v2_0_0)}))
		})

		It("lists a values change of a chart", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
			deployHelm(c)

			clusterSummary.Spec.ClusterProfileSpec.HelmCharts[0].Values = "replicas: 3"

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			Expect(clusterSummary.Status.PendingFeatures[0].Items).To(Equal([]configv1beta1.PendingItem{
				helmItem(configv1beta1.PendingChangeChanged, "values changed")}))
		})

		It("does not compare the version when a constraint is requested", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
			deployHelm(c)

			clusterSummary.Spec.ClusterProfileSpec.HelmCharts[0].ChartVersion = ">=1.0.0"

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			pending := clusterSummary.Status.PendingFeatures[0]
			Expect(pending.Items).To(BeEmpty())
			Expect(pending.Message).ToNot(BeNil())
		})

		It("lists a chart that is not requested anymore as removed", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
			deployHelm(c)

			clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{}

			runUpdatePendingFeatures(c)

			Expect(clusterSummary.Status.PendingFeatures).To(HaveLen(1))
			pending := clusterSummary.Status.PendingFeatures[0]
			Expect(pending.Reason).To(Equal(configv1beta1.PendingReasonConfigurationChanged))
			Expect(pending.Items).To(Equal([]configv1beta1.PendingItem{helmItem(configv1beta1.PendingChangeRemoved, "")}))
		})
	})
})
