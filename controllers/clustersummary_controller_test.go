/*
Copyright 2022-23. projectsveltos.io. All rights reserved.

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
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/controllers/chartmanager"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	fakedeployer "github.com/projectsveltos/libsveltos/lib/deployer/fake"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

var _ = Describe("ClustersummaryController", func() {
	var clusterProfile *configv1beta1.ClusterProfile
	var clusterSummary *configv1beta1.ClusterSummary
	var cluster *clusterv1.Cluster
	var namespace string
	var clusterName string

	BeforeEach(func() {
		namespace = randomString()

		initialized := true
		clusterName = randomString()
		cluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterName,
				Namespace: namespace,
				Labels: map[string]string{
					testDCLabelKey: testEngValue,
				},
			},
			Status: clusterv1.ClusterStatus{
				Initialization: clusterv1.ClusterInitializationStatus{
					ControlPlaneInitialized: &initialized,
				},
			},
		}

		clusterProfile = &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterProfileNamePrefix + randomString(),
			},
			Spec: configv1beta1.Spec{
				ClusterSelector: libsveltosv1beta1.Selector{
					LabelSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{
							randomString(): randomString(),
						},
					},
				},
			},
		}

		clusterSummaryName := clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind,
			clusterProfile.Name, clusterName, false)
		clusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterSummaryName,
				Namespace: namespace,
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}

		prepareForDeployment(clusterProfile, clusterSummary, cluster)

		cluster.Status.Initialization.ControlPlaneInitialized = &initialized

		// Get ClusterSummary so OwnerReference is set
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, clusterSummary)).To(Succeed())
	})

	AfterEach(func() {
		controllers.SetAgentClustersPerInstance(0)
		controllers.SetAgentInMgmtCluster(false)
	})

	It("isReady returns true if CAPI Cluster has Initialization.ControlPlaneInitialized set to true", func() {
		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       testEnv.Client,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		Expect(controllers.IsReady(reconciler, context.TODO(), clusterSummary, logr.Logger{})).To(BeTrue())

		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name},
			cluster)).To(Succeed())
		initialized := false
		cluster.Status.Initialization.ControlPlaneInitialized = &initialized
		Expect(testEnv.Status().Update(context.TODO(), cluster)).To(Succeed())

		Eventually(func() bool {
			currentCluster := clusterv1.Cluster{}
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name},
				&currentCluster)
			if err != nil {
				return false
			}
			return currentCluster.Status.Initialization.ControlPlaneInitialized != nil &&
				!*currentCluster.Status.Initialization.ControlPlaneInitialized
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(controllers.IsReady(reconciler, context.TODO(), clusterSummary, logr.Logger{})).To(BeFalse())
	})

	It("isPaused returns true if CAPI Cluster has Spec.Paused set", func() {
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		Expect(controllers.IsPaused(reconciler, context.TODO(), clusterSummary)).To(BeFalse())

		paused := true
		cluster.Spec.Paused = &paused
		Expect(c.Update(context.TODO(), cluster)).To(Succeed())

		Expect(controllers.IsPaused(reconciler, context.TODO(), clusterSummary)).To(BeTrue())
	})

	It("isPaused returns false when Cluster does not exist", func() {
		clusterSummary.Annotations = map[string]string{
			"cluster.x-k8s.io/paused": testOkValue,
		}

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		Expect(controllers.IsPaused(reconciler, context.TODO(), clusterSummary)).To(BeFalse())
	})

	It("shouldReconcile returns true when mode is Continuous", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuous

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		Expect(controllers.ShouldReconcile(reconciler, clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeTrue())
	})

	It("setLastHandledRequest reports the request annotation the ClusterSummary has", func() {
		initObjects := []client.Object{clusterSummary}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{Client: c, Scheme: scheme}

		// No request annotation: nothing to report
		controllers.SetLastHandledRequest(reconciler, clusterSummaryScope)
		Expect(clusterSummary.Status.LastHandledRequest).To(BeEmpty())

		request := randomString()
		clusterSummary.Annotations = map[string]string{configv1beta1.ProfileRequestAnnotation: request}
		controllers.SetLastHandledRequest(reconciler, clusterSummaryScope)
		Expect(clusterSummary.Status.LastHandledRequest).To(Equal(request))

		// A new request is reported once the ClusterSummary reconciles again
		request = randomString()
		clusterSummary.Annotations[configv1beta1.ProfileRequestAnnotation] = request
		controllers.SetLastHandledRequest(reconciler, clusterSummaryScope)
		Expect(clusterSummary.Status.LastHandledRequest).To(Equal(request))
	})

	It("updateChartMap updates chartMap always but in DryRun mode", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuous
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{
				RepositoryURL: randomString(), ChartName: randomString(), ChartVersion: randomString(),
				ReleaseName: randomString(), ReleaseNamespace: randomString(), RepositoryName: randomString(),
			},
		}

		initObjects := []client.Object{
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		Expect(controllers.UpdateChartMap(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())

		manager, err := chartmanager.GetChartManagerInstance(context.TODO(), c)
		Expect(err).To(BeNil())
		Expect(manager.CanManageChart(clusterSummary, &clusterSummary.Spec.ClusterProfileSpec.HelmCharts[0])).To(BeTrue())

		// set mode to dryRun
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(c.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)).To(Succeed())
		currentClusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeDryRun
		Expect(c.Update(context.TODO(), currentClusterSummary)).To(Succeed())

		// Add an extra helm chart
		Expect(c.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)).To(Succeed())
		currentClusterSummary.Spec.ClusterProfileSpec.HelmCharts = append(currentClusterSummary.Spec.ClusterProfileSpec.HelmCharts,
			configv1beta1.HelmChart{
				RepositoryURL: randomString(), ChartName: randomString(), ChartVersion: randomString(),
				ReleaseName: randomString(), ReleaseNamespace: randomString(), RepositoryName: randomString(),
			})
		Expect(c.Update(context.TODO(), currentClusterSummary)).To(Succeed())

		Expect(c.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)).To(Succeed())
		// Verify chart registrations have not changed
		Expect(manager.IsChartManaged(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType,
			&currentClusterSummary.Spec.ClusterProfileSpec.HelmCharts[0])).To(BeTrue())
		Expect(manager.IsChartManaged(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType,
			&currentClusterSummary.Spec.ClusterProfileSpec.HelmCharts[1])).To(BeFalse())
	})

	It("shouldReconcile returns true when mode is OneTime but not all policies are deployed", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeOneTime
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Namespace: randomString(), Name: randomString(), Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
		}
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusProvisioning},
		}

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		Expect(controllers.ShouldReconcile(reconciler, clusterSummaryScope, textlogger.NewLogger(textlogger.NewConfig()))).To(BeTrue())
	})

	It("setFailureMessage set failure message for every features in ClusterSummary", func() {
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{
				RepositoryURL:    randomString(),
				RepositoryName:   randomString(),
				ChartName:        randomString(),
				ChartVersion:     randomString(),
				ReleaseName:      randomString(),
				ReleaseNamespace: randomString(),
			},
		}

		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: randomString(),
				Name:      randomString(),
			},
		}

		clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs = []configv1beta1.KustomizationRef{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: randomString(),
				Name:      randomString(),
				Path:      randomString(),
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		failureMsg := randomString()
		controllers.SetFailureMessage(reconciler, clusterSummaryScope, failureMsg)

		featureHelmVerified := false
		featureResourcesVerified := false
		featureKustomizeVerified := false
		for i := range clusterSummary.Status.FeatureSummaries {
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureHelm {
				Expect(clusterSummary.Status.FeatureSummaries[i].FailureMessage).ToNot(BeNil())
				Expect(*clusterSummary.Status.FeatureSummaries[i].FailureMessage).To(Equal(failureMsg))
				featureHelmVerified = true
			}
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureResources {
				Expect(clusterSummary.Status.FeatureSummaries[i].FailureMessage).ToNot(BeNil())
				Expect(*clusterSummary.Status.FeatureSummaries[i].FailureMessage).To(Equal(failureMsg))
				featureResourcesVerified = true
			}
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureKustomize {
				Expect(clusterSummary.Status.FeatureSummaries[i].FailureMessage).ToNot(BeNil())
				Expect(*clusterSummary.Status.FeatureSummaries[i].FailureMessage).To(Equal(failureMsg))
				featureKustomizeVerified = true
			}
		}

		Expect(featureHelmVerified).To(BeTrue())
		Expect(featureResourcesVerified).To(BeTrue())
		Expect(featureKustomizeVerified).To(BeTrue())
	})

	It("resetFeatureStatus set failure message for every features in ClusterSummary", func() {
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{
				RepositoryURL:    randomString(),
				RepositoryName:   randomString(),
				ChartName:        randomString(),
				ChartVersion:     randomString(),
				ReleaseName:      randomString(),
				ReleaseNamespace: randomString(),
			},
		}

		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: randomString(),
				Name:      randomString(),
			},
		}

		clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs = []configv1beta1.KustomizationRef{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: randomString(),
				Name:      randomString(),
				Path:      randomString(),
			},
		}

		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusProvisioned, Hash: []byte(randomString())},
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusProvisioned, Hash: []byte(randomString())},
			{FeatureID: libsveltosv1beta1.FeatureKustomize, Status: libsveltosv1beta1.FeatureStatusProvisioned, Hash: []byte(randomString())},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		controllers.ResetFeatureStatus(reconciler, clusterSummaryScope, libsveltosv1beta1.FeatureStatusFailed)

		featureHelmVerified := false
		featureResourcesVerified := false
		featureKustomizeVerified := false
		for i := range clusterSummary.Status.FeatureSummaries {
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureHelm {
				Expect(clusterSummary.Status.FeatureSummaries[i].Status).To(Equal(libsveltosv1beta1.FeatureStatusFailed))
				Expect(clusterSummary.Status.FeatureSummaries[i].Hash).To(BeNil())
				featureHelmVerified = true
			}
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureResources {
				Expect(clusterSummary.Status.FeatureSummaries[i].Status).To(Equal(libsveltosv1beta1.FeatureStatusFailed))
				Expect(clusterSummary.Status.FeatureSummaries[i].Hash).To(BeNil())
				featureResourcesVerified = true
			}
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureKustomize {
				Expect(clusterSummary.Status.FeatureSummaries[i].Status).To(Equal(libsveltosv1beta1.FeatureStatusFailed))
				Expect(clusterSummary.Status.FeatureSummaries[i].Hash).To(BeNil())
				featureKustomizeVerified = true
			}
		}

		Expect(featureHelmVerified).To(BeTrue())
		Expect(featureResourcesVerified).To(BeTrue())
		Expect(featureKustomizeVerified).To(BeTrue())
	})

	It("prepareForDeployment surfaces a removeResourceSummary failure in ClusterSummary status", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuous
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace: randomString(),
				Name:      randomString(),
			},
		}
		// No ResourceSummaryDeployed recorded yet: ShouldRemoveResourceSummary defaults to
		// true, so prepareForDeployment attempts removeResourceSummary.
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusProvisioned},
		}

		// The outer BeforeEach (prepareForDeployment, the test helper) already created a
		// working kubeconfig Secret for cluster, pointing at testEnv itself. Corrupt it: this
		// makes removeResourceSummary fail with a real error, neither apierrors.IsNotFound nor
		// meta.IsNoMatchError, matching an unreachable or misconfigured managed cluster rather
		// than one that is simply absent.
		kubeconfigSecret := &corev1.Secret{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name + kubeconfigPostfix},
			kubeconfigSecret)).To(Succeed())
		kubeconfigSecret.Data[testValueKey] = []byte("not a valid kubeconfig")
		Expect(testEnv.Update(context.TODO(), kubeconfigSecret)).To(Succeed())

		// testEnv.Client reads from a cache: the kubeconfig is read through it, so wait until the cache
		// serves the corrupted one. Otherwise the previous, valid, kubeconfig is used and removal succeeds.
		Eventually(func() bool {
			current := &corev1.Secret{}
			err := testEnv.Get(context.TODO(),
				types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name + kubeconfigPostfix}, current)
			return err == nil && string(current.Data[testValueKey]) == "not a valid kubeconfig"
		}, timeout, pollingInterval).Should(BeTrue())

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         testEnv.Client,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:             testEnv.Client,
			Scheme:             scheme,
			Deployer:           nil,
			ClusterMap:         make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:          sync.Mutex{},
			NextReconcileTimes: make(map[types.NamespacedName]controllers.ReconcileCooldown),
		}

		controllers.PrepareForDeployment(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))

		featureResourcesVerified := false
		for i := range clusterSummary.Status.FeatureSummaries {
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureResources {
				Expect(clusterSummary.Status.FeatureSummaries[i].Status).To(Equal(libsveltosv1beta1.FeatureStatusFailed))
				Expect(clusterSummary.Status.FeatureSummaries[i].FailureMessage).ToNot(BeNil())
				featureResourcesVerified = true
			}
		}
		Expect(featureResourcesVerified).To(BeTrue())
	})

	It("prepareForDeployment surfaces an updateChartMap template failure in ClusterSummary status", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuous
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{
				// ReleaseName is still instantiated as a Sveltos template by
				// getInstantiatedChartIdentity (only Values is excluded). An unclosed
				// action here fails template parsing with a generic error: neither
				// apierrors.IsNotFound nor any other special-cased error type.
				RepositoryURL: randomString(), ChartName: randomString(), ChartVersion: randomString(),
				ReleaseName: "{{ .Bad", ReleaseNamespace: randomString(), RepositoryName: randomString(),
			},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         testEnv.Client,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:             testEnv.Client,
			Scheme:             scheme,
			Deployer:           nil,
			ClusterMap:         make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:          sync.Mutex{},
			NextReconcileTimes: make(map[types.NamespacedName]controllers.ReconcileCooldown),
		}

		controllers.PrepareForDeployment(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))

		featureHelmVerified := false
		for i := range clusterSummary.Status.FeatureSummaries {
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureHelm {
				Expect(clusterSummary.Status.FeatureSummaries[i].Status).To(Equal(libsveltosv1beta1.FeatureStatusFailedNonRetriable))
				Expect(clusterSummary.Status.FeatureSummaries[i].FailureMessage).ToNot(BeNil())
				featureHelmVerified = true
			}
		}
		Expect(featureHelmVerified).To(BeTrue())
	})

	It("prepareForDeployment marks featureSummaries Blocked when a DependsOn prerequisite is missing", func() {
		// Mirrors "cleanupBeforeFinalizerRemoval marks featureSummaries Blocked while a
		// dependent ClusterSummary still exists" on the delete side: before this fix, a
		// ClusterSummary blocked on a not-yet-existing DependsOn prerequisite got a
		// status.dependencies message but no featureSummaries entry at all, so
		// `kubectl get clustersummary` (no featureSummaries to populate the printer columns
		// from) showed nothing indicating anything was wrong.
		missingProfileName := randomString()
		clusterSummary.Spec.ClusterProfileSpec.DependsOn = []string{missingProfileName}
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind), Namespace: randomString(), Name: randomString()},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         testEnv.Client,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:             testEnv.Client,
			Scheme:             scheme,
			Deployer:           nil,
			ClusterMap:         make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap:       make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:          sync.Mutex{},
			NextReconcileTimes: make(map[types.NamespacedName]controllers.ReconcileCooldown),
		}

		controllers.PrepareForDeployment(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))

		Expect(clusterSummary.Status.Dependencies).ToNot(BeNil())
		Expect(*clusterSummary.Status.Dependencies).To(ContainSubstring(missingProfileName))

		featureResourcesVerified := false
		for i := range clusterSummary.Status.FeatureSummaries {
			if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureResources {
				Expect(clusterSummary.Status.FeatureSummaries[i].Status).To(Equal(libsveltosv1beta1.FeatureStatusBlocked))
				featureResourcesVerified = true
			}
		}
		Expect(featureResourcesVerified).To(BeTrue())
	})

	It("getDependentClusterSummaryKeys returns the ClusterSummaries of the dependents for the same cluster", func() {
		dependents := []corev1.ObjectReference{
			{Kind: configv1beta1.ClusterProfileKind, Name: randomString(), APIVersion: configv1beta1.GroupVersion.String()},
			{Kind: configv1beta1.ProfileKind, Name: randomString(), Namespace: namespace,
				APIVersion: configv1beta1.GroupVersion.String()},
		}

		keys := controllers.GetDependentClusterSummaryKeys(clusterSummary, dependents)
		Expect(keys).To(HaveLen(len(dependents)))
		for i := range dependents {
			Expect(keys[i].Namespace).To(Equal(clusterSummary.Namespace))
			Expect(keys[i].Name).To(Equal(clusterops.GetClusterSummaryName(dependents[i].Kind, dependents[i].Name,
				clusterName, false)))
		}
	})

	It("retriggerClusterSummaries expires the cooldown and updates the retrigger annotation", func() {
		dependent := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}
		Expect(testEnv.Create(context.TODO(), dependent)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, dependent)).To(Succeed())

		dependentKey := types.NamespacedName{Namespace: dependent.Namespace, Name: dependent.Name}
		missingKey := types.NamespacedName{Namespace: namespace, Name: randomString()}

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       testEnv.Client,
			Scheme:       scheme,
			PolicyMux:    sync.Mutex{},
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			NextReconcileTimes: map[types.NamespacedName]controllers.ReconcileCooldown{
				dependentKey: {Until: time.Now().Add(time.Hour), Generation: dependent.Generation},
			},
		}

		// A ClusterSummary that does not exist anymore is skipped
		controllers.RetriggerClusterSummaries(reconciler, context.TODO(), []types.NamespacedName{missingKey, dependentKey},
			textlogger.NewLogger(textlogger.NewConfig()))

		reconciler.PolicyMux.Lock()
		cooldown, ok := reconciler.NextReconcileTimes[dependentKey]
		reconciler.PolicyMux.Unlock()
		// The entry is kept, but it is not in the future anymore
		Expect(ok).To(BeTrue())
		Expect(cooldown.Until.After(time.Now())).To(BeFalse())

		Eventually(func() string {
			currentDependent := &configv1beta1.ClusterSummary{}
			err := testEnv.Get(context.TODO(), dependentKey, currentDependent)
			if err != nil {
				return ""
			}
			return currentDependent.Annotations["projectsveltos.io/retrigger"]
		}, timeout, pollingInterval).ShouldNot(BeEmpty())
	})

	It("onDeployerCompletion expires the cooldown and requeues the ClusterSummary", func() {
		key := types.NamespacedName{Namespace: namespace, Name: randomString()}
		completionEvents := make(chan event.GenericEvent, 1)

		reconciler := &controllers.ClusterSummaryReconciler{
			PolicyMux: sync.Mutex{},
			NextReconcileTimes: map[types.NamespacedName]controllers.ReconcileCooldown{
				key: {Until: time.Now().Add(time.Hour), Generation: 1},
			},
			DeletedInstances: map[types.NamespacedName]time.Time{key: time.Now()},
		}
		controllers.SetCompletionEvents(reconciler, completionEvents)

		controllers.OnDeployerCompletion(reconciler, deployer.CompletionEvent{
			ClusterNamespace: key.Namespace,
			Applicant:        key.Name,
			FeatureID:        string(libsveltosv1beta1.FeatureHelm),
			ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
		})

		reconciler.PolicyMux.Lock()
		cooldown, ok := reconciler.NextReconcileTimes[key]
		_, deletedInstanceFound := reconciler.DeletedInstances[key]
		reconciler.PolicyMux.Unlock()
		Expect(ok).To(BeTrue())
		Expect(cooldown.Until.After(time.Now())).To(BeFalse())
		// A deploy request does not touch the deleted instances throttling
		Expect(deletedInstanceFound).To(BeTrue())

		Expect(completionEvents).To(Receive(WithTransform(func(e event.GenericEvent) types.NamespacedName {
			return types.NamespacedName{Namespace: e.Object.GetNamespace(), Name: e.Object.GetName()}
		}, Equal(key))))
	})

	It("onDeployerCompletion for a cleanup also expires the deleted instance throttling", func() {
		key := types.NamespacedName{Namespace: namespace, Name: randomString()}
		completionEvents := make(chan event.GenericEvent, 1)

		reconciler := &controllers.ClusterSummaryReconciler{
			PolicyMux:          sync.Mutex{},
			NextReconcileTimes: make(map[types.NamespacedName]controllers.ReconcileCooldown),
			DeletedInstances:   map[types.NamespacedName]time.Time{key: time.Now()},
		}
		controllers.SetCompletionEvents(reconciler, completionEvents)

		controllers.OnDeployerCompletion(reconciler, deployer.CompletionEvent{
			ClusterNamespace: key.Namespace,
			Applicant:        key.Name,
			Cleanup:          true,
			Err:              errors.New("failed to undeploy"),
		})

		reconciler.PolicyMux.Lock()
		_, deletedInstanceFound := reconciler.DeletedInstances[key]
		reconciler.PolicyMux.Unlock()
		Expect(deletedInstanceFound).To(BeFalse())
		Expect(completionEvents).To(Receive())
	})

	It("onDeployerCompletion does not block when the channel is full", func() {
		key := types.NamespacedName{Namespace: namespace, Name: randomString()}
		completionEvents := make(chan event.GenericEvent, 1)
		completionEvents <- event.GenericEvent{Object: &configv1beta1.ClusterSummary{}}

		reconciler := &controllers.ClusterSummaryReconciler{
			PolicyMux:          sync.Mutex{},
			NextReconcileTimes: make(map[types.NamespacedName]controllers.ReconcileCooldown),
			DeletedInstances:   make(map[types.NamespacedName]time.Time),
		}
		controllers.SetCompletionEvents(reconciler, completionEvents)

		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			controllers.OnDeployerCompletion(reconciler, deployer.CompletionEvent{
				ClusterNamespace: key.Namespace,
				Applicant:        key.Name,
			})
		}()
		Eventually(done, timeout, pollingInterval).Should(BeClosed())
	})

	It("getPrerequisiteClusterSummaryKeys returns the ClusterSummaries of the profiles it depends on", func() {
		prerequisites := []string{randomString(), randomString()}
		clusterSummary.Spec.ClusterProfileSpec.DependsOn = prerequisites

		keys := controllers.GetPrerequisiteClusterSummaryKeys(clusterSummary)
		Expect(keys).To(HaveLen(len(prerequisites)))
		for i := range prerequisites {
			Expect(keys[i].Namespace).To(Equal(clusterSummary.Namespace))
			Expect(keys[i].Name).To(Equal(clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind,
				prerequisites[i], clusterName, false)))
		}
	})

	It("requeuePrerequisites retriggers only the prerequisites being deleted", func() {
		deletingProfile := randomString()
		activeProfile := randomString()
		deletingName := clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind, deletingProfile, clusterName, false)
		activeName := clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind, activeProfile, clusterName, false)

		// The finalizer keeps the deleting ClusterSummary around with a DeletionTimestamp
		deleting := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:       deletingName,
				Namespace:  namespace,
				Finalizers: []string{configv1beta1.ClusterSummaryFinalizer},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}
		active := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      activeName,
				Namespace: namespace,
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
			},
		}
		Expect(testEnv.Create(context.TODO(), deleting)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), active)).To(Succeed())
		Expect(testEnv.Delete(context.TODO(), deleting)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, active)).To(Succeed())
		Eventually(func() bool {
			current := &configv1beta1.ClusterSummary{}
			err := testEnv.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: deletingName}, current)
			return err == nil && !current.DeletionTimestamp.IsZero()
		}, timeout, pollingInterval).Should(BeTrue())

		deletingKey := types.NamespacedName{Namespace: namespace, Name: deletingName}
		activeKey := types.NamespacedName{Namespace: namespace, Name: activeName}

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       testEnv.Client,
			Scheme:       scheme,
			PolicyMux:    sync.Mutex{},
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			DeletedInstances: map[types.NamespacedName]time.Time{
				deletingKey: time.Now(),
			},
		}

		// clusterSummary depends on the two ClusterSummaries above and on one that does not exist
		clusterSummary.Spec.ClusterProfileSpec.DependsOn = []string{deletingProfile, activeProfile, randomString()}
		controllers.RequeuePrerequisites(reconciler, context.TODO(), clusterSummary,
			textlogger.NewLogger(textlogger.NewConfig()))

		reconciler.PolicyMux.Lock()
		_, ok := reconciler.DeletedInstances[deletingKey]
		reconciler.PolicyMux.Unlock()
		Expect(ok).To(BeFalse(), "the deleting ClusterSummary can be reconciled right away")

		Eventually(func() string {
			current := &configv1beta1.ClusterSummary{}
			err := testEnv.Get(context.TODO(), deletingKey, current)
			if err != nil {
				return ""
			}
			return current.Annotations["projectsveltos.io/retrigger"]
		}, timeout, pollingInterval).ShouldNot(BeEmpty())

		Consistently(func() string {
			current := &configv1beta1.ClusterSummary{}
			err := testEnv.Get(context.TODO(), activeKey, current)
			if err != nil {
				return "error"
			}
			return current.Annotations["projectsveltos.io/retrigger"]
		}, "2s", pollingInterval).Should(BeEmpty())
	})

	It("shouldReconcile returns true when mode is OneTime but not all helm charts are deployed", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeOneTime
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{RepositoryURL: randomString(), ChartName: randomString(), ChartVersion: randomString(), ReleaseName: randomString()},
		}
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusProvisioning},
		}

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		Expect(controllers.ShouldReconcile(reconciler, clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeTrue())
	})

	It("shouldReconcile returns false when mode is OneTime and policies and helm charts are deployed", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeOneTime
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{RepositoryURL: randomString(), ChartName: randomString(), ChartVersion: randomString(), ReleaseName: randomString()},
		}
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{Namespace: randomString(), Name: randomString(), Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind)},
		}
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusProvisioned},
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusProvisioned},
		}

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     nil,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		Expect(controllers.ShouldReconcile(reconciler, clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeFalse())
	})

	It("Adds finalizer", func() {
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     deployer,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		clusterSummaryName := client.ObjectKey{
			Name:      clusterSummary.Name,
			Namespace: clusterSummary.Namespace,
		}
		_, err := reconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: clusterSummaryName,
		})
		Expect(err).ToNot(HaveOccurred())

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		err = c.Get(context.TODO(), clusterSummaryName, currentClusterSummary)
		Expect(err).ToNot(HaveOccurred())
		Expect(
			controllerutil.ContainsFinalizer(
				currentClusterSummary,
				configv1beta1.ClusterSummaryFinalizer,
			),
		).Should(BeTrue())
	})

	It("Does nothing when the tenant labels are set to an empty value", func() {
		clusterSummary.Labels = map[string]string{
			libsveltosv1beta1.ServiceAccountNameLabel:      "",
			libsveltosv1beta1.ServiceAccountNamespaceLabel: randomString(),
		}
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		reconciler := getClusterSummaryReconciler(c, deployer)

		clusterSummaryName := client.ObjectKey{Name: clusterSummary.Name, Namespace: clusterSummary.Namespace}
		result, err := reconciler.Reconcile(context.TODO(), ctrl.Request{NamespacedName: clusterSummaryName})
		Expect(err).ToNot(HaveOccurred())
		// Non retriable: no requeue. A change of the labels on the ClusterSummary reconciles it again
		Expect(result.RequeueAfter).To(BeZero())

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(c.Get(context.TODO(), clusterSummaryName, currentClusterSummary)).To(Succeed())
		Expect(currentClusterSummary.Status.FailureMessage).ToNot(BeNil())
		Expect(*currentClusterSummary.Status.FailureMessage).To(ContainSubstring(libsveltosv1beta1.ServiceAccountNameLabel))
		// Nothing was done: not even the finalizer was added
		Expect(controllerutil.ContainsFinalizer(currentClusterSummary, configv1beta1.ClusterSummaryFinalizer)).To(BeFalse())
	})

	It("Does not delete a ClusterSummary whose tenant labels are set to an empty value", func() {
		// Something might have been deployed before the labels were changed: the finalizer
		// must stay so the user can decide how to fix the labels
		now := metav1.Now()
		clusterSummary.DeletionTimestamp = &now
		clusterSummary.Finalizers = []string{configv1beta1.ClusterSummaryFinalizer}
		clusterSummary.Labels = map[string]string{
			libsveltosv1beta1.ServiceAccountNameLabel:      randomString(),
			libsveltosv1beta1.ServiceAccountNamespaceLabel: "",
		}
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		reconciler := getClusterSummaryReconciler(c, deployer)

		clusterSummaryName := client.ObjectKey{Name: clusterSummary.Name, Namespace: clusterSummary.Namespace}
		result, err := reconciler.Reconcile(context.TODO(), ctrl.Request{NamespacedName: clusterSummaryName})
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(c.Get(context.TODO(), clusterSummaryName, currentClusterSummary)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(currentClusterSummary, configv1beta1.ClusterSummaryFinalizer)).To(BeTrue())
		Expect(currentClusterSummary.Status.FailureMessage).ToNot(BeNil())
		Expect(*currentClusterSummary.Status.FailureMessage).To(ContainSubstring(libsveltosv1beta1.ServiceAccountNamespaceLabel))
	})

	It("shouldRedeploy returns true in DryRun mode", func() {
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeDryRun
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusProvisioned},
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusProvisioned},
		}
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)

		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     deployer,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		f := controllers.GetHandlersForFeature(libsveltosv1beta1.FeatureResources)

		// In SyncMode DryRun even if config is same (input for ShouldRedeploy) result is redeploy
		redeploy := controllers.ShouldRedeploy(reconciler, context.TODO(), clusterSummaryScope, f, true,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(redeploy).To(BeTrue())

		clusterSummaryName := client.ObjectKey{
			Name:      clusterSummary.Name,
			Namespace: clusterSummary.Namespace,
		}

		// Update SyncMode to Continuous
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		err = c.Get(context.TODO(), clusterSummaryName, currentClusterSummary)
		Expect(err).ToNot(HaveOccurred())
		currentClusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuous
		Expect(c.Update(context.TODO(), currentClusterSummary)).To(Succeed())

		clusterSummaryScope.ClusterSummary = currentClusterSummary
		// In SyncMode != DryRun and if config is same (input for ShouldRedeploy) result is do not redeploy
		redeploy = controllers.ShouldRedeploy(reconciler, context.TODO(), clusterSummaryScope, f, true,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(redeploy).To(BeFalse())
	})

	It("canRemoveFinalizer in DryRun returns true when ClusterSummary and ClusterProfile are deleted", func() {
		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)
		controllerutil.AddFinalizer(clusterProfile, configv1beta1.ClusterProfileFinalizer)

		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeDryRun
		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeDryRun
		initObjects := []client.Object{
			clusterSummary,
			clusterProfile,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     deployer,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		// ClusterSummary not marked for deletion. So cannot remove finalizer
		Expect(controllers.CanRemoveFinalizer(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeFalse())

		// Mark ClusterSummary for deletion
		now := metav1.NewTime(time.Now())
		clusterSummary.DeletionTimestamp = &now
		clusterSummaryScope.ClusterSummary = clusterSummary

		// ClusterProfile is not marked for deletion. So cannot remove finalizer
		Expect(controllers.CanRemoveFinalizer(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeFalse())

		// Mark ClusterProfile for deletion
		currentClusterProfile := &configv1beta1.ClusterProfile{}
		Expect(c.Get(context.TODO(),
			types.NamespacedName{Name: clusterProfile.Name}, currentClusterProfile)).To(Succeed())
		Expect(c.Delete(context.TODO(), currentClusterProfile)).To(Succeed())

		clusterSummaryScope.Profile = currentClusterProfile

		Expect(controllers.CanRemoveFinalizer(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeTrue())
	})

	It("canRemoveFinalizer in not DryRun returns true when ClusterSummary is deleted and features removed", func() {
		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)

		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuous
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusRemoved},
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusRemoving},
		}

		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous

		initObjects := []client.Object{
			clusterSummary,
			clusterProfile,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		deployer := fakedeployer.GetClient(context.TODO(),
			textlogger.NewLogger(textlogger.NewConfig()), c)
		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     deployer,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		Expect(controllers.CanRemoveFinalizer(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeFalse())

		// Mark ClusterSummary for deletion
		now := metav1.NewTime(time.Now())
		clusterSummary.DeletionTimestamp = &now
		clusterSummaryScope.ClusterSummary = clusterSummary

		clusterSummaryScope.ClusterSummary = clusterSummary

		Expect(controllers.CanRemoveFinalizer(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeFalse())

		// Mark all features as removed
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusRemoved},
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusRemoved},
		}

		clusterSummaryScope.ClusterSummary = clusterSummary

		Expect(controllers.CanRemoveFinalizer(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeTrue())
	})

	It("canRemoveFinalizer returns true when Cluster is gone", func() {
		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)

		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeContinuous
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusRemoved},
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusRemoving},
		}

		clusterProfile.Spec.SyncMode = configv1beta1.SyncModeContinuous

		initObjects := []client.Object{
			clusterSummary,
			clusterProfile,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     deployer,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		// Since ClusterSummary is not yet marked for deletion, finalizer cannot be removed
		Expect(controllers.CanRemoveFinalizer(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeFalse())

		// Mark ClusterSummary for deletion
		now := metav1.NewTime(time.Now())
		clusterSummary.DeletionTimestamp = &now
		clusterSummaryScope.ClusterSummary = clusterSummary

		// Because CAPI cluster does not exist and ClusterSummary is marked for deletion, finalizer can be removed
		Expect(controllers.CanRemoveFinalizer(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))).To(BeTrue())
	})

	It("getCurrentReferences collects all ClusterSummary referenced objects", func() {
		referencedResourceNamespace := randomString()

		kustomizeValueFrom := configv1beta1.ValueFrom{
			Namespace: referencedResourceNamespace,
			Name:      randomString(),
			Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
		}

		helmValueFrom := configv1beta1.ValueFrom{
			Namespace: referencedResourceNamespace,
			Name:      randomString(),
			Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
		}

		cmName := randomString()
		gitRepositoryName := randomString()
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Namespace: referencedResourceNamespace,
				Name:      cmName,
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
			{
				Namespace: referencedResourceNamespace,
				Name:      gitRepositoryName,
				Kind:      sourcev1.GitRepositoryKind,
			},
		}
		clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs = []configv1beta1.KustomizationRef{
			{
				Namespace:  referencedResourceNamespace,
				Name:       randomString(),
				Kind:       string(libsveltosv1beta1.SecretReferencedResourceKind),
				ValuesFrom: []configv1beta1.ValueFrom{kustomizeValueFrom},
			},
		}
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{
				ValuesFrom: []configv1beta1.ValueFrom{helmValueFrom},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		clusterSummaryScope := getClusterSummaryScope(c,
			textlogger.NewLogger(textlogger.NewConfig()), clusterProfile, clusterSummary)
		reconciler := getClusterSummaryReconciler(nil, nil)
		set, err := controllers.GetCurrentReferences(reconciler, context.TODO(), clusterSummaryScope)
		Expect(err).To(BeNil())
		Expect(set.Len()).To(Equal(5))

		Expect(set.Items()).To(ContainElement(corev1.ObjectReference{
			APIVersion: testV1APIVersion,
			Kind:       string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			Namespace:  referencedResourceNamespace,
			Name:       cmName,
		}))

		Expect(set.Items()).To(ContainElement(corev1.ObjectReference{
			APIVersion: sourcev1.GroupVersion.String(),
			Kind:       sourcev1.GitRepositoryKind,
			Namespace:  referencedResourceNamespace,
			Name:       gitRepositoryName,
		}))
	})

	It("getCurrentReferences collects all ClusterSummary referenced objects using cluster namespace when not set", func() {
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{Namespace: "", Name: randomString(), Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind)},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		clusterSummaryScope := getClusterSummaryScope(c,
			textlogger.NewLogger(textlogger.NewConfig()), clusterProfile, clusterSummary)
		reconciler := getClusterSummaryReconciler(nil, nil)
		set, err := controllers.GetCurrentReferences(reconciler, context.TODO(), clusterSummaryScope)
		Expect(err).To(BeNil())
		Expect(set.Len()).To(Equal(1))
		items := set.Items()
		Expect(items[0].Namespace).To(Equal(clusterSummary.Namespace))
	})

	It("getCurrentReferences instantiates namespace and name of the Flux source referenced by a helm chart", func() {
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{
				RepositoryURL: "GitRepository://{{ .Cluster.metadata.namespace }}/{{ .Cluster.metadata.name }}-repo/charts/podinfo",
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		clusterSummaryScope := getClusterSummaryScope(c,
			textlogger.NewLogger(textlogger.NewConfig()), clusterProfile, clusterSummary)
		reconciler := getClusterSummaryReconciler(nil, nil)
		set, err := controllers.GetCurrentReferences(reconciler, context.TODO(), clusterSummaryScope)
		Expect(err).To(BeNil())
		Expect(set.Len()).To(Equal(1))

		Expect(set.Items()).To(ContainElement(corev1.ObjectReference{
			APIVersion: sourcev1.GroupVersion.String(),
			Kind:       sourcev1.GitRepositoryKind,
			Namespace:  cluster.Namespace,
			Name:       cluster.Name + "-repo",
		}))
	})

	It("reconcileDelete successfully returns when cluster is not found", func() {
		clusterSummary.Spec.ClusterProfileSpec.HelmCharts = []configv1beta1.HelmChart{
			{RepositoryURL: randomString(), ChartName: randomString(), ChartVersion: randomString(), ReleaseName: randomString()},
		}
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{Namespace: randomString(), Name: randomString(), Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind)},
		}
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusProvisioned},
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusProvisioned},
		}

		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		var result reconcile.Result
		result, err = controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(BeZero())
	})

	It("reconcileDelete releases the ResourceSummary of a deleted cluster, without waiting for "+
		"the drift-detection-manager", func() {

		controllers.SetAgentInMgmtCluster(true)
		controllers.SetAgentClustersPerInstance(1)

		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)
		now := metav1.NewTime(time.Now())
		clusterSummary.DeletionTimestamp = &now

		rs := createNamedResourceSummaryWithFinalizer(clusterSummary.Name, clusterSummary.Spec.ClusterNamespace,
			cluster.Name, libsveltosv1beta1.ClusterTypeCapi)
		// The drift-detection-manager is still there: removeStaleDriftDetectionResources removes it.
		ddm := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: controllers.GetDriftDetectionNamespaceInMgmtCluster(sveltosNamespace),
				Name:      randomString(),
			},
		}
		createDriftDetectionManager(controllers.GetDriftDetectionManagerLabels(cluster.Namespace, cluster.Name,
			libsveltosv1beta1.ClusterTypeCapi), ddm.Name)

		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		logger := textlogger.NewLogger(textlogger.NewConfig())
		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)
		clusterSummaryScope := getClusterSummaryScope(c, logger, clusterProfile, clusterSummary)

		Eventually(func() bool {
			result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope, logger)
			return err == nil && result.RequeueAfter == 0
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(controllerutil.ContainsFinalizer(clusterSummaryScope.ClusterSummary,
			configv1beta1.ClusterSummaryFinalizer)).To(BeFalse())
		err := testEnv.GetAPIReader().Get(context.TODO(), client.ObjectKeyFromObject(rs), &libsveltosv1beta1.ResourceSummary{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		// Left for removeStaleDriftDetectionResources.
		Expect(testEnv.GetAPIReader().Get(context.TODO(), client.ObjectKeyFromObject(ddm), &appsv1.Deployment{})).To(Succeed())

		Expect(testEnv.Delete(context.TODO(), ddm)).To(Succeed())
	})

	It("reconcileDelete waits for the drift-detection-manager to release the ResourceSummaries of a deleted cluster "+
		"when drift-detection-manager does not run in the management cluster", func() {

		controllers.SetAgentInMgmtCluster(false)

		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)
		now := metav1.NewTime(time.Now())
		clusterSummary.DeletionTimestamp = &now

		rs := createResourceSummaryWithFinalizer(cluster.Namespace, cluster.Name, libsveltosv1beta1.ClusterTypeCapi)

		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		logger := textlogger.NewLogger(textlogger.NewConfig())
		dep := fakedeployer.GetClient(context.TODO(), logger, c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)
		clusterSummaryScope := getClusterSummaryScope(c, logger, clusterProfile, clusterSummary)

		for range 2 {
			result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope, logger)
			Expect(err).To(BeNil())
			Expect(result.RequeueAfter).ToNot(BeZero())
		}

		Expect(controllerutil.ContainsFinalizer(clusterSummaryScope.ClusterSummary,
			configv1beta1.ClusterSummaryFinalizer)).To(BeTrue())
		current := &libsveltosv1beta1.ResourceSummary{}
		Expect(testEnv.GetAPIReader().Get(context.TODO(), client.ObjectKeyFromObject(rs), current)).To(Succeed())
		Expect(current.Finalizers).To(ConsistOf(libsveltosv1beta1.ResourceSummaryFinalizer))

		removeResourceSummaryFinalizer(rs)
	})

	It("reconcileDelete removes the health monitoring resources, even when the cluster is not found", func() {
		clusterSummary.Spec.ClusterProfileSpec.HealthMonitoring = &configv1beta1.HealthMonitoring{Enabled: true}
		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{Namespace: randomString(), Name: randomString(), Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind)},
		}
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusProvisioned},
		}

		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		Expect(controllers.ReconcileHealthMonitoring(clusterSummaryReconciler, context.TODO(), clusterSummary,
			textlogger.NewLogger(textlogger.NewConfig()))).To(Succeed())
		key := types.NamespacedName{Name: controllers.GetHealthMonitoringName(clusterSummary)}
		Expect(c.Get(context.TODO(), key, &libsveltosv1beta1.HealthCheck{})).To(Succeed())
		Expect(c.Get(context.TODO(), key, &libsveltosv1beta1.ClusterHealthCheck{})).To(Succeed())

		clusterSummaryScope := getClusterSummaryScope(c, textlogger.NewLogger(textlogger.NewConfig()),
			clusterProfile, clusterSummary)
		_, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())

		err = c.Get(context.TODO(), key, &libsveltosv1beta1.HealthCheck{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		err = c.Get(context.TODO(), key, &libsveltosv1beta1.ClusterHealthCheck{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("reconcileNormal reconciles health monitoring even when there is nothing to deploy", func() {
		// OneTime, with nothing to deploy: shouldReconcile is false. Helm releases are still managed.
		clusterSummary.Spec.ClusterProfileSpec.SyncMode = configv1beta1.SyncModeOneTime
		clusterSummary.Spec.ClusterProfileSpec.HealthMonitoring = &configv1beta1.HealthMonitoring{Enabled: true}
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusProvisioned},
		}
		clusterSummary.Status.HelmReleaseSummaries = []configv1beta1.HelmChartSummary{
			{ReleaseNamespace: randomString(), ReleaseName: randomString(), Status: configv1beta1.HelmChartStatusManaging},
		}

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		clusterSummaryScope := getClusterSummaryScope(c, textlogger.NewLogger(textlogger.NewConfig()),
			clusterProfile, clusterSummary)
		result, err := controllers.ReconcileNormal(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(BeZero())

		key := types.NamespacedName{Name: controllers.GetHealthMonitoringName(clusterSummary)}
		Expect(c.Get(context.TODO(), key, &libsveltosv1beta1.ClusterHealthCheck{})).To(Succeed())
	})

	It("reconcileNormal requeues, without failing, when health monitoring cannot be reconciled", func() {
		clusterSummary.Spec.ClusterProfileSpec.HealthMonitoring = &configv1beta1.HealthMonitoring{Enabled: true}
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureHelm, Status: libsveltosv1beta1.FeatureStatusProvisioned},
		}
		clusterSummary.Status.HelmReleaseSummaries = []configv1beta1.HelmChartSummary{
			{ReleaseNamespace: randomString(), ReleaseName: randomString(), Status: configv1beta1.HelmChartStatusManaging},
		}

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*libsveltosv1beta1.HealthCheck); ok {
						return errors.New("create failure")
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		clusterSummaryScope := getClusterSummaryScope(c, textlogger.NewLogger(textlogger.NewConfig()),
			clusterProfile, clusterSummary)
		result, err := controllers.ReconcileNormal(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(Equal(controllers.NormalRequeueAfter))
	})

	It("reconcileNormal does nothing when the owning ClusterProfile is paused", func() {
		clusterProfile.Annotations = map[string]string{configv1beta1.ProfilePausedAnnotation: testTrueValue}

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		clusterSummaryScope := getClusterSummaryScope(c, textlogger.NewLogger(textlogger.NewConfig()),
			clusterProfile, clusterSummary)
		result, err := controllers.ReconcileNormal(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(BeZero())

		Expect(clusterSummary.Status.ReconciliationSuspended).To(BeTrue())
		Expect(clusterSummary.Status.SuspensionReason).ToNot(BeNil())
		Expect(*clusterSummary.Status.SuspensionReason).To(Equal(controllers.ProfilePausedMessage))
	})

	It("reconcileDelete undeploys even when the owning ClusterProfile is paused", func() {
		clusterProfile.Annotations = map[string]string{configv1beta1.ProfilePausedAnnotation: testTrueValue}
		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)

		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		clusterSummaryScope := getClusterSummaryScope(c, textlogger.NewLogger(textlogger.NewConfig()),
			clusterProfile, clusterSummary)

		result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(BeZero())

		// Cleanup was not skipped: ReconcileDelete went through to the finalizer removal
		Expect(clusterSummary.Status.ReconciliationSuspended).To(BeFalse())
		Expect(controllerutil.ContainsFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)).To(BeFalse())
	})

	It("reconcileDelete removes the DeletedInstances entry once the finalizer is removed", func() {
		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		key := types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}
		// Simulate a prior delete-reconcile pass having recorded this instance.
		clusterSummaryReconciler.DeletedInstances[key] = time.Now()

		result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(BeZero())

		// Finalizer removal succeeded (RequeueAfter is zero above), so the in-memory
		// DeletedInstances entry must not outlive the ClusterSummary it tracked.
		_, ok := clusterSummaryReconciler.DeletedInstances[key]
		Expect(ok).To(BeFalse())
	})

	It("reconcileDelete removes the metrics of the ClusterSummary once the finalizer is removed", func() {
		// A Profile with the ClusterProfile name has a ClusterSummary for the same cluster, and the
		// ClusterProfile has one for another cluster. Their metrics must stay.
		profile := &configv1beta1.Profile{
			ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: clusterProfile.Name},
		}
		profileClusterSummary := getClusterSummaryWithFinalizer(configv1beta1.ProfileKind, profile, cluster)
		otherCluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace, Name: randomString()},
		}
		otherClusterSummary := getClusterSummaryWithFinalizer(configv1beta1.ClusterProfileKind, clusterProfile,
			otherCluster)

		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		logger := textlogger.NewLogger(textlogger.NewConfig())
		failed := libsveltosv1beta1.FeatureStatusFailed
		provisioned := libsveltosv1beta1.FeatureStatusProvisioned

		// recordMetrics records, for cs, a failed Helm deployment, provisioned Resources and Kustomize
		// deployments and a drift for each feature, and returns the labels identifying cs in those metrics.
		recordMetrics := func(cs *configv1beta1.ClusterSummary, profileKind, profileNamespace string,
		) (*scope.ClusterSummaryScope, map[string]string) {

			clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
				Client:         c,
				Logger:         logger,
				ClusterSummary: cs,
				ControllerName: testControllerNameSummary,
			})
			Expect(err).To(BeNil())

			controllers.UpdateFeatureStatus(clusterSummaryReconciler, clusterSummaryScope, libsveltosv1beta1.FeatureHelm,
				&failed, nil, fmt.Errorf("failed to install chart"), logger)
			for _, featureID := range []libsveltosv1beta1.FeatureID{
				libsveltosv1beta1.FeatureResources,
				libsveltosv1beta1.FeatureKustomize,
			} {
				controllers.UpdateFeatureStatus(clusterSummaryReconciler, clusterSummaryScope, featureID, &provisioned,
					nil, nil, logger)
			}
			for _, featureID := range []libsveltosv1beta1.FeatureID{
				libsveltosv1beta1.FeatureHelm,
				libsveltosv1beta1.FeatureResources,
				libsveltosv1beta1.FeatureKustomize,
			} {
				controllers.TrackDrifts(cs.Spec.ClusterNamespace, cs.Spec.ClusterName, string(featureID),
					string(cs.Spec.ClusterType), profileKind, profileNamespace, clusterProfile.Name, logger)
			}

			return clusterSummaryScope, clusterSummaryMetricLabels(cs, profileKind, profileNamespace, clusterProfile.Name)
		}

		clusterSummaryScope, clusterSummaryLabels := recordMetrics(clusterSummary, configv1beta1.ClusterProfileKind, "")
		_, profileClusterSummaryLabels := recordMetrics(profileClusterSummary, configv1beta1.ProfileKind,
			cluster.Namespace)
		_, otherClusterSummaryLabels := recordMetrics(otherClusterSummary, configv1beta1.ClusterProfileKind, "")

		clusterSummaryMetrics := []string{
			"projectsveltos_reconcile_outcome_total",
			"projectsveltos_total_drifts",
			"projectsveltos_reconcile_consecutive_failures",
			"projectsveltos_reconcile_last_success_timestamp_seconds",
		}
		for _, name := range clusterSummaryMetrics {
			Expect(hasMetricSeries(name, clusterSummaryLabels)).To(BeTrue(), name)
		}

		result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope, logger)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(BeZero())

		// Nothing updates the series of a ClusterSummary that is gone, so the gauges would keep
		// reporting their last value.
		for _, name := range clusterSummaryMetrics {
			Expect(hasMetricSeries(name, clusterSummaryLabels)).To(BeFalse(), name)
			Expect(hasMetricSeries(name, profileClusterSummaryLabels)).To(BeTrue(), name)
			Expect(hasMetricSeries(name, otherClusterSummaryLabels)).To(BeTrue(), name)
		}
	})

	It("reconcileDelete removes the metrics of a deleted cluster", func() {
		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		logger := textlogger.NewLogger(textlogger.NewConfig())
		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         logger,
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		otherClusterName := randomString()
		for _, name := range []string{cluster.Name, otherClusterName} {
			for _, featureID := range []libsveltosv1beta1.FeatureID{
				libsveltosv1beta1.FeatureHelm,
				libsveltosv1beta1.FeatureResources,
				libsveltosv1beta1.FeatureKustomize,
			} {
				controllers.ProgramDeployMetrics(time.Second, cluster.Namespace, name, string(featureID),
					libsveltosv1beta1.ClusterTypeCapi, logger)
			}
		}

		clusterLabels := clusterMetricLabels(cluster.Namespace, cluster.Name)
		otherClusterLabels := clusterMetricLabels(cluster.Namespace, otherClusterName)
		for _, name := range clusterMetrics {
			Expect(hasMetricSeries(name, clusterLabels)).To(BeTrue(), name)
			Expect(hasMetricSeries(name, otherClusterLabels)).To(BeTrue(), name)
		}

		result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope, logger)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(BeZero())

		for _, name := range clusterMetrics {
			Expect(hasMetricSeries(name, clusterLabels)).To(BeFalse(), name)
			Expect(hasMetricSeries(name, otherClusterLabels)).To(BeTrue(), name)
		}
	})

	It("reconcileDelete waits for running deployer requests before removing the metrics of a deleted cluster", func() {
		// No cluster.
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		dep.StoreInProgress(cluster.Namespace, cluster.Name, clusterSummary.Name, string(libsveltosv1beta1.FeatureHelm),
			libsveltosv1beta1.ClusterTypeCapi, false)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		logger := textlogger.NewLogger(textlogger.NewConfig())
		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         logger,
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		controllers.ProgramDeployMetrics(time.Second, cluster.Namespace, cluster.Name,
			string(libsveltosv1beta1.FeatureHelm), libsveltosv1beta1.ClusterTypeCapi, logger)

		result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope, logger)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).ToNot(BeZero())

		// The deploy finishes and records its metrics.
		controllers.ProgramDeployMetrics(time.Second, cluster.Namespace, cluster.Name,
			string(libsveltosv1beta1.FeatureHelm), libsveltosv1beta1.ClusterTypeCapi, logger)
		clusterSummaryReconciler.Deployer = fakedeployer.GetClient(context.TODO(), logger, c)

		result, err = controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope, logger)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(BeZero())

		clusterLabels := clusterMetricLabels(cluster.Namespace, cluster.Name)
		for _, name := range clusterMetrics {
			Expect(hasMetricSeries(name, clusterLabels)).To(BeFalse(), name)
		}
	})

	It("reconcileDelete removes the metrics of a cluster once its last ClusterSummary is gone", func() {
		// The cluster stays: both profiles stop matching it.
		otherClusterProfile := &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{Name: clusterProfileNamePrefix + randomString()},
		}
		otherClusterSummary := getClusterSummaryWithFinalizer(configv1beta1.ClusterProfileKind, otherClusterProfile,
			cluster)

		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)
		now := metav1.NewTime(time.Now())
		clusterSummary.DeletionTimestamp = &now

		initObjects := []client.Object{
			clusterProfile,
			otherClusterProfile,
			clusterSummary,
			otherClusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		logger := textlogger.NewLogger(textlogger.NewConfig())

		// reconcileDelete undeploys nothing: every feature is already removed.
		reconcileDelete := func(cs *configv1beta1.ClusterSummary) {
			noResourceSummary := false
			for _, featureID := range []libsveltosv1beta1.FeatureID{
				libsveltosv1beta1.FeatureHelm,
				libsveltosv1beta1.FeatureResources,
				libsveltosv1beta1.FeatureKustomize,
			} {
				cs.Status.FeatureSummaries = append(cs.Status.FeatureSummaries, configv1beta1.FeatureSummary{
					FeatureID:               featureID,
					Status:                  libsveltosv1beta1.FeatureStatusRemoved,
					ResourceSummaryDeployed: &noResourceSummary,
				})
			}

			clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
				Client:         c,
				Logger:         logger,
				ClusterSummary: cs,
				ControllerName: testControllerNameSummary,
			})
			Expect(err).To(BeNil())

			result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
				logger)
			Expect(err).To(BeNil())
			Expect(result.RequeueAfter).To(BeZero())
		}

		controllers.ProgramDeployMetrics(time.Second, cluster.Namespace, cluster.Name,
			string(libsveltosv1beta1.FeatureHelm), libsveltosv1beta1.ClusterTypeCapi, logger)
		clusterLabels := clusterMetricLabels(cluster.Namespace, cluster.Name)

		// otherClusterSummary still updates them.
		reconcileDelete(clusterSummary)
		for _, name := range clusterMetrics {
			Expect(hasMetricSeries(name, clusterLabels)).To(BeTrue(), name)
		}

		Expect(c.Delete(context.TODO(), otherClusterSummary)).To(Succeed())
		Expect(c.Get(context.TODO(), types.NamespacedName{Namespace: otherClusterSummary.Namespace,
			Name: otherClusterSummary.Name}, otherClusterSummary)).To(Succeed())

		reconcileDelete(otherClusterSummary)
		for _, name := range clusterMetrics {
			Expect(hasMetricSeries(name, clusterLabels)).To(BeFalse(), name)
		}
	})

	It("reconcileDelete requeues and does not remove finalizer when cluster is present but not ready", func() {
		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)
		now := metav1.NewTime(time.Now())
		clusterSummary.DeletionTimestamp = &now

		// Cluster exists and is not marked for deletion, but is not ready yet.
		notInitialized := false
		cluster.Status.Initialization.ControlPlaneInitialized = &notInitialized

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).ToNot(BeZero())

		// Cleanup was skipped (cluster not ready) so the finalizer must still be there - removing
		// it here would orphan whatever this ClusterSummary had deployed.
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		Expect(c.Get(context.TODO(),
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(currentClusterSummary, configv1beta1.ClusterSummaryFinalizer)).To(BeTrue())
	})

	It("reconcileDelete keeps the metrics of the ClusterSummary while the finalizer cannot be removed", func() {
		controllerutil.AddFinalizer(clusterSummary, configv1beta1.ClusterSummaryFinalizer)
		now := metav1.NewTime(time.Now())
		clusterSummary.DeletionTimestamp = &now

		// Cluster exists and is not marked for deletion, but is not ready yet.
		notInitialized := false
		cluster.Status.Initialization.ControlPlaneInitialized = &notInitialized

		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
			cluster,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		logger := textlogger.NewLogger(textlogger.NewConfig())
		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         logger,
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		failed := libsveltosv1beta1.FeatureStatusFailed
		controllers.UpdateFeatureStatus(clusterSummaryReconciler, clusterSummaryScope, libsveltosv1beta1.FeatureHelm,
			&failed, nil, fmt.Errorf("failed to install chart"), logger)

		controllers.ProgramDeployMetrics(time.Second, cluster.Namespace, cluster.Name,
			string(libsveltosv1beta1.FeatureHelm), libsveltosv1beta1.ClusterTypeCapi, logger)

		clusterSummaryLabels := clusterSummaryMetricLabels(clusterSummary, configv1beta1.ClusterProfileKind, "",
			clusterProfile.Name)
		clusterLabels := clusterMetricLabels(cluster.Namespace, cluster.Name)
		Expect(hasMetricSeries("projectsveltos_reconcile_consecutive_failures", clusterSummaryLabels)).To(BeTrue())
		for _, name := range clusterMetrics {
			Expect(hasMetricSeries(name, clusterLabels)).To(BeTrue(), name)
		}

		result, err := controllers.ReconcileDelete(clusterSummaryReconciler, context.TODO(), clusterSummaryScope, logger)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).ToNot(BeZero())

		// The ClusterSummary and its cluster still exist, so their metrics keep reporting.
		Expect(hasMetricSeries("projectsveltos_reconcile_consecutive_failures", clusterSummaryLabels)).To(BeTrue())
		for _, name := range clusterMetrics {
			Expect(hasMetricSeries(name, clusterLabels)).To(BeTrue(), name)
		}
	})

	It("areDependenciesDeployed returns true when all dependencies are deployed", func() {
		clusterProfileAName := randomString()
		clusterSummaryAName := clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind,
			clusterProfileAName, clusterName, false)
		By(fmt.Sprintf("Create a ClusterProfile %s (and ClusterSummary %s) used as dependency", clusterProfileAName, clusterSummaryAName))
		clusterSummaryA := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterSummaryAName,
				Namespace: namespace,
				Labels: map[string]string{
					clusterops.ClusterProfileLabelName: clusterProfileAName,
					configv1beta1.ClusterNameLabel:     clusterName,
					configv1beta1.ClusterTypeLabel:     string(libsveltosv1beta1.ClusterTypeCapi),
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					HelmCharts: []configv1beta1.HelmChart{
						{
							RepositoryURL: randomString(), ChartName: randomString(), ChartVersion: randomString(),
							ReleaseName: randomString(), ReleaseNamespace: randomString(), RepositoryName: randomString(),
						},
					},
				},
			},
		}

		clusterProfileBName := randomString()
		clusterSummaryBName := clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind,
			clusterProfileBName, clusterName, false)
		By(fmt.Sprintf("Create a ClusterProfile %s (and ClusterSummary %s) used as dependency", clusterProfileBName, clusterSummaryBName))
		clusterSummaryB := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      clusterSummaryBName,
				Namespace: namespace,
				Labels: map[string]string{
					clusterops.ClusterProfileLabelName: clusterProfileBName,
					configv1beta1.ClusterNameLabel:     clusterName,
					configv1beta1.ClusterTypeLabel:     string(libsveltosv1beta1.ClusterTypeCapi),
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					HelmCharts: []configv1beta1.HelmChart{
						{
							RepositoryURL: randomString(), ChartName: randomString(), ChartVersion: randomString(),
							ReleaseName: randomString(), ReleaseNamespace: randomString(), RepositoryName: randomString(),
						},
					},
					PolicyRefs: []configv1beta1.PolicyRef{
						{
							Namespace: randomString(), Name: randomString(), Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						},
					},
				},
			},
		}

		By(fmt.Sprintf("setting %s and %s as dependencies", clusterProfileAName, clusterProfileBName))
		// Set dependencyA and dependencyB as dependendecies for clustersummary
		clusterSummary.Spec.ClusterProfileSpec.DependsOn = []string{clusterProfileAName, clusterProfileBName}

		initObjects := []client.Object{
			clusterSummaryA,
			clusterSummaryB,
			clusterSummary,
			clusterProfile,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		addOwnerReference(context.TODO(), c, clusterSummary, clusterProfile)

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     deployer,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		// because dependencies are not provisioned
		deployed, _, err := controllers.AreDependenciesDeployed(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(deployed).To(BeFalse())

		// Mark first deopendency as provisioned
		clusterSummaryA.Status = configv1beta1.ClusterSummaryStatus{
			FeatureSummaries: []configv1beta1.FeatureSummary{
				{
					FeatureID: libsveltosv1beta1.FeatureHelm,
					Status:    libsveltosv1beta1.FeatureStatusProvisioned,
				},
			},
		}

		Expect(c.Status().Update(context.TODO(), clusterSummaryA)).To(Succeed())

		// because dependencies are not all provisioned
		deployed, _, err = controllers.AreDependenciesDeployed(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(deployed).To(BeFalse())

		// Mark first deopendency as provisioned
		clusterSummaryB.Status = configv1beta1.ClusterSummaryStatus{
			FeatureSummaries: []configv1beta1.FeatureSummary{
				{
					FeatureID: libsveltosv1beta1.FeatureHelm,
					Status:    libsveltosv1beta1.FeatureStatusProvisioned,
				},
				{
					FeatureID: libsveltosv1beta1.FeatureResources,
					Status:    libsveltosv1beta1.FeatureStatusProvisioned,
				},
			},
		}

		Expect(c.Status().Update(context.TODO(), clusterSummaryB)).To(Succeed())
		// because dependencies are  all provisioned
		deployed, _, err = controllers.AreDependenciesDeployed(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(deployed).To(BeTrue())
	})

	It("areDependentsRemoved returns false while a dependent ClusterSummary still exists", func() {
		// clusterSummary/clusterProfile (from BeforeEach) play the role of the prerequisite
		// (e.g. cert-manager). dependentSummary plays the dependent (e.g. kyverno): it still
		// lists clusterProfile.Name in its own DependsOn, so the prerequisite must not be
		// undeployed while it's still around - dependsOn protects the prerequisite from
		// deletion, it's not just a one-time deploy-ordering hint.
		dependentProfileName := randomString()
		dependentSummaryName := clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind,
			dependentProfileName, clusterName, false)
		dependentSummary := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dependentSummaryName,
				Namespace: namespace,
				Labels: map[string]string{
					clusterops.ClusterProfileLabelName: dependentProfileName,
					configv1beta1.ClusterNameLabel:     clusterName,
					configv1beta1.ClusterTypeLabel:     string(libsveltosv1beta1.ClusterTypeCapi),
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					DependsOn: []string{clusterProfile.Name},
				},
			},
		}

		initObjects := []client.Object{
			dependentSummary,
			clusterSummary,
			clusterProfile,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		addOwnerReference(context.TODO(), c, clusterSummary, clusterProfile)

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     deployer,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		// because the dependent ClusterSummary still exists and still depends on this profile
		removed, msg, err := controllers.AreDependentsRemoved(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(removed).To(BeFalse())
		Expect(msg).To(ContainSubstring(dependentSummaryName))

		// once the dependent ClusterSummary is gone, the prerequisite is free to undeploy
		Expect(c.Delete(context.TODO(), dependentSummary)).To(Succeed())

		removed, _, err = controllers.AreDependentsRemoved(reconciler, context.TODO(), clusterSummaryScope,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(removed).To(BeTrue())
	})

	It("cleanupBeforeFinalizerRemoval marks featureSummaries Blocked while a dependent ClusterSummary still exists", func() {
		// Same DependsOn setup as the areDependentsRemoved test above. This time going through
		// cleanupBeforeFinalizerRemoval to check the caller does not leave featureSummaries frozen
		// at whatever status they had when teardown was deferred (issue #1950).
		dependentProfileName := randomString()
		dependentSummaryName := clusterops.GetClusterSummaryName(configv1beta1.ClusterProfileKind,
			dependentProfileName, clusterName, false)
		dependentSummary := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dependentSummaryName,
				Namespace: namespace,
				Labels: map[string]string{
					clusterops.ClusterProfileLabelName: dependentProfileName,
					configv1beta1.ClusterNameLabel:     clusterName,
					configv1beta1.ClusterTypeLabel:     string(libsveltosv1beta1.ClusterTypeCapi),
				},
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					DependsOn: []string{clusterProfile.Name},
				},
			},
		}

		clusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{Kind: string(libsveltosv1beta1.ConfigMapReferencedResourceKind), Namespace: randomString(), Name: randomString()},
		}
		clusterSummary.Status.FeatureSummaries = []configv1beta1.FeatureSummary{
			{FeatureID: libsveltosv1beta1.FeatureResources, Status: libsveltosv1beta1.FeatureStatusProvisioning},
		}

		initObjects := []client.Object{
			dependentSummary,
			clusterSummary,
			clusterProfile,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		addOwnerReference(context.TODO(), c, clusterSummary, clusterProfile)

		deployer := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		reconciler := &controllers.ClusterSummaryReconciler{
			Client:       c,
			Scheme:       scheme,
			Deployer:     deployer,
			ClusterMap:   make(map[corev1.ObjectReference]*libsveltosset.Set),
			ReferenceMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
			PolicyMux:    sync.Mutex{},
		}

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		// isDeleted: true skips the ResourceSummary-removal branch, which needs a real managed
		// cluster connection; it plays no part in the gate this test is about.
		_, err, done := controllers.CleanupBeforeFinalizerRemoval(reconciler, context.TODO(), clusterSummaryScope,
			true, textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(done).To(BeTrue())

		Expect(clusterSummary.Status.FeatureSummaries).To(HaveLen(1))
		Expect(clusterSummary.Status.FeatureSummaries[0].Status).To(Equal(libsveltosv1beta1.FeatureStatusBlocked))
		Expect(clusterSummary.Status.Dependencies).ToNot(BeNil())
		Expect(*clusterSummary.Status.Dependencies).To(ContainSubstring(dependentSummaryName))
	})

	It("processUndeployError requeues with deleteRequeueAfter and no error for WaitForProfileProcessingError", func() {
		initObjects := []client.Object{
			clusterProfile,
			clusterSummary,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		clusterSummaryScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         c,
			Logger:         textlogger.NewLogger(textlogger.NewConfig()),
			ClusterSummary: clusterSummary,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), c)
		clusterSummaryReconciler := getClusterSummaryReconciler(c, dep)

		waitErr := &configv1beta1.WaitForProfileProcessingError{
			Message: "waiting for ClusterProfile B to process charts",
		}

		result, err := controllers.ProcessUndeployError(clusterSummaryReconciler, clusterSummaryScope, waitErr,
			textlogger.NewLogger(textlogger.NewConfig()))
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(Equal(10 * time.Second))
	})
})

var _ = Describe("ClusterSummaryReconciler: requeue methods", func() {
	var clusterProfile *configv1beta1.ClusterProfile
	var referencingClusterSummary *configv1beta1.ClusterSummary
	var nonReferencingClusterSummary *configv1beta1.ClusterSummary
	var configMap *corev1.ConfigMap
	var cluster *clusterv1.Cluster
	var namespace string

	BeforeEach(func() {
		var err error
		scheme, err = setupScheme()
		Expect(err).ToNot(HaveOccurred())

		configMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: randomString(),
				Name:      randomString(),
			},
		}

		namespace = randomString()

		clusterProfile = &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		cluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
			},
		}

		referencingClusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					PolicyRefs: []configv1beta1.PolicyRef{
						{
							Namespace: configMap.Namespace,
							Name:      configMap.Name,
							Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						},
					},
					SyncMode: configv1beta1.SyncModeContinuous,
				},
			},
		}

		nonReferencingClusterSummary = &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: namespace,
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					PolicyRefs: []configv1beta1.PolicyRef{
						{
							Namespace: configMap.Namespace,
							Name:      configMap.Name + randomString(),
							Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
						},
					},
					SyncMode: configv1beta1.SyncModeContinuous,
				},
			},
		}
	})

	AfterEach(func() {
		err := testEnv.Delete(context.TODO(), referencingClusterSummary)
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
		err = testEnv.Delete(context.TODO(), nonReferencingClusterSummary)
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
		Expect(testEnv.Delete(context.TODO(), cluster)).To(Succeed())
	})

	It("requeueClusterSummaryForConfigMap returns correct ClusterSummary for a ConfigMap", func() {
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		Expect(testEnv.Create(context.TODO(), clusterProfile)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())
		currentCluster := clusterv1.Cluster{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name},
			&currentCluster)).To(Succeed())
		initialized := true
		currentCluster.Status.Initialization.ControlPlaneInitialized = &initialized
		Expect(testEnv.Status().Update(ctx, &currentCluster)).To(Succeed())

		configMap := createConfigMapWithPolicy(namespace, randomString(), fmt.Sprintf(editClusterRole, randomString()))
		By(fmt.Sprintf("Creating %s %s/%s", configMap.Kind, configMap.Namespace, configMap.Name))
		Expect(testEnv.Create(context.TODO(), configMap)).To(Succeed())
		Expect(addTypeInformationToObject(scheme, configMap)).To(Succeed())

		By(fmt.Sprintf("Configuring ClusterSummary %s reference %s %s/%s",
			referencingClusterSummary.Name, configMap.Kind, configMap.Namespace, configMap.Name))
		referencingClusterSummary.Spec.ClusterProfileSpec.PolicyRefs = []configv1beta1.PolicyRef{
			{
				Namespace: namespace,
				Name:      configMap.Name,
				Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			},
		}

		Expect(testEnv.Create(context.TODO(), referencingClusterSummary)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, referencingClusterSummary)).To(Succeed())
		addOwnerReference(ctx, testEnv.Client, referencingClusterSummary, clusterProfile)

		Expect(testEnv.Create(context.TODO(), nonReferencingClusterSummary)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, nonReferencingClusterSummary)).To(Succeed())

		clusterSummaryName := client.ObjectKey{
			Name:      referencingClusterSummary.Name,
			Namespace: referencingClusterSummary.Namespace,
		}

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), testEnv.Client)
		Expect(dep.RegisterFeatureID(string(libsveltosv1beta1.FeatureResources))).To(Succeed())
		clusterSummaryReconciler := getClusterSummaryReconciler(testEnv.Client, dep)

		// Reconcile so it is tracked that referencingClusterSummary is referencing configMap
		By(fmt.Sprintf("Reconciling ClusterSummary %s", clusterSummaryName))
		_, err := clusterSummaryReconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: clusterSummaryName,
		})
		Expect(err).ToNot(HaveOccurred())

		// Eventual loop so testEnv Cache is synced
		By(fmt.Sprintf("Verifying that a change in ConfigMap %s/%s causes ClusterSummary %s reconciliation",
			configMap.Namespace, configMap.Name, referencingClusterSummary.Name))
		Eventually(func() bool {
			clusterSummaryList := controllers.RequeueClusterSummaryForReference(clusterSummaryReconciler,
				context.TODO(), configMap)
			result := reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: referencingClusterSummary.Namespace, Name: referencingClusterSummary.Name}}
			for i := range clusterSummaryList {
				if clusterSummaryList[i] == result {
					return true
				}
			}
			return false
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(testEnv.Delete(context.TODO(), ns)).To(Succeed())
	})

	It("requeueClusterSummaryForCluster returns correct ClusterSummary for a CAPI Cluster", func() {
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		Expect(testEnv.Create(context.TODO(), clusterProfile)).To(Succeed())
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())
		Expect(addTypeInformationToObject(scheme, cluster)).To(Succeed())
		currentCluster := clusterv1.Cluster{}
		Expect(testEnv.Get(context.TODO(),
			types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.Name},
			&currentCluster)).To(Succeed())
		initialized := true
		currentCluster.Status.Initialization.ControlPlaneInitialized = &initialized
		Expect(testEnv.Status().Update(ctx, &currentCluster)).To(Succeed())

		Expect(testEnv.Create(context.TODO(), referencingClusterSummary)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, referencingClusterSummary)).To(Succeed())
		addOwnerReference(ctx, testEnv.Client, referencingClusterSummary, clusterProfile)

		Expect(testEnv.Create(context.TODO(), nonReferencingClusterSummary)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, nonReferencingClusterSummary)).To(Succeed())
		addOwnerReference(ctx, testEnv.Client, nonReferencingClusterSummary, clusterProfile)

		clusterSummaryName := client.ObjectKey{
			Name:      referencingClusterSummary.Name,
			Namespace: referencingClusterSummary.Namespace,
		}

		dep := fakedeployer.GetClient(context.TODO(), textlogger.NewLogger(textlogger.NewConfig()), testEnv.Client)
		Expect(dep.RegisterFeatureID(string(libsveltosv1beta1.FeatureResources))).To(Succeed())
		clusterSummaryReconciler := getClusterSummaryReconciler(testEnv.Client, dep)

		_, err := clusterSummaryReconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: clusterSummaryName,
		})
		Expect(err).ToNot(HaveOccurred())

		clusterSummaryList := controllers.RequeueClusterSummaryForCluster(clusterSummaryReconciler,
			context.TODO(), cluster)
		result := reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: referencingClusterSummary.Namespace,
				Name:      referencingClusterSummary.Name,
			},
		}
		found := false
		for i := range clusterSummaryList {
			if clusterSummaryList[i] == result {
				found = true
			}
		}
		Expect(found).To(BeTrue())

		Expect(testEnv.Delete(context.TODO(), ns)).To(Succeed())
	})

	It("getPatchesFrom returns list of all ConfigMap/Secret instances referenced in PatchesFrom section", func() {
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, ns))

		Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

		clusterSummary := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: ns.Name,
			},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: cluster.Namespace,
				ClusterName:      cluster.Name,
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					PatchesFrom: []configv1beta1.ValueFrom{
						{
							Kind:      string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
							Namespace: testClusterNameTemplate,
							Name:      testClusterNamePatchTemplate,
						},
						{
							Kind:      string(libsveltosv1beta1.SecretReferencedResourceKind),
							Namespace: testClusterNameTemplate,
							Name:      testClusterNamePatchTemplate,
						},
					},
				},
			},
		}

		Expect(testEnv.Create(context.TODO(), clusterSummary)).To(Succeed())
		Expect(waitForObject(context.TODO(), testEnv, clusterSummary))

		patchesFrom, err := controllers.GetPatchesFrom(context.TODO(), clusterSummary)
		Expect(err).To(BeNil())
		Expect(patchesFrom.Len()).To(Equal(2))
		Expect(patchesFrom.Has(&corev1.ObjectReference{
			APIVersion: corev1.SchemeGroupVersion.String(),
			Kind:       string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
			Namespace:  cluster.Namespace,
			Name:       fmt.Sprintf("%s-patch", cluster.Name),
		}))

		Expect(patchesFrom.Has(&corev1.ObjectReference{
			APIVersion: corev1.SchemeGroupVersion.String(),
			Kind:       string(libsveltosv1beta1.SecretReferencedResourceKind),
			Namespace:  cluster.Namespace,
			Name:       fmt.Sprintf("%s-patch", cluster.Name),
		}))
	})
})
