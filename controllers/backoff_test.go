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
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/pullmode"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

var _ = Describe("Deployer completion failure backoff", func() {
	It("applies capped exponential backoff per feature/cleanup key and resets on success", func() {
		DeferCleanup(controllers.SetDeployerFailBackoffBase(40 * time.Millisecond))

		r := &controllers.ClusterSummaryReconciler{
			GenericEvents: make(chan event.GenericEvent, 16),
		}
		DeferCleanup(func() {
			controllers.ClearDeployerFailureBackoff(r, types.NamespacedName{Namespace: "ns", Name: "cs-eks"})
		})

		authErr := errors.New("the server has asked for the client to provide credentials")

		// Failure #1 wakes immediately (0ms) so transient 401 after token rotation recovers at once.
		start := time.Now()
		r.NotifyDeployerComplete("ns", "c", "cs-eks", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		Eventually(r.GenericEvents, 200*time.Millisecond).Should(Receive())
		Expect(time.Since(start)).To(BeNumerically("<=", 25*time.Millisecond))

		// Failure #2 applies base backoff (40ms) instead of spinning at 0ms.
		start = time.Now()
		r.NotifyDeployerComplete("ns", "c", "cs-eks", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		Eventually(r.GenericEvents, 300*time.Millisecond).Should(Receive())
		Expect(time.Since(start)).To(BeNumerically(">=", 25*time.Millisecond))

		// Failure #3 doubles backoff; subsequent success cancels the timer and wakes immediately.
		r.NotifyDeployerComplete("ns", "c", "cs-eks", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		start = time.Now()
		r.NotifyDeployerComplete("ns", "c", "cs-eks", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, nil)
		Eventually(r.GenericEvents, 200*time.Millisecond).Should(Receive())
		Expect(time.Since(start)).To(BeNumerically("<=", 25*time.Millisecond))

		// Post-reset failure #1 wakes immediately again.
		start = time.Now()
		r.NotifyDeployerComplete("ns", "c", "cs-eks", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		Eventually(r.GenericEvents, 200*time.Millisecond).Should(Receive())
		Expect(time.Since(start)).To(BeNumerically("<=", 25*time.Millisecond))

		// Build up deploy failure count on Resources, then verify Helm success and undeploy
		// (cleanup=true) wake independently.
		r.NotifyDeployerComplete("ns", "c", "cs-eks", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		r.NotifyDeployerComplete("ns", "c", "cs-eks", "Helm", libsveltosv1beta1.ClusterTypeCapi, false, nil)
		Eventually(r.GenericEvents, 200*time.Millisecond).Should(Receive())

		start = time.Now()
		r.NotifyDeployerComplete("ns", "c", "cs-eks", "Resources", libsveltosv1beta1.ClusterTypeCapi, true, authErr)
		Eventually(r.GenericEvents, 200*time.Millisecond).Should(Receive())
		Expect(time.Since(start)).To(BeNumerically("<=", 25*time.Millisecond))
	})

	It("wakes only matching cluster ClusterSummaries when a kubeconfig Secret updates", func() {
		DeferCleanup(controllers.SetDeployerFailBackoffBase(5 * time.Second))

		const (
			testNamespaceA = "backoff-ns-a"
			testNamespaceB = "backoff-ns-b"
		)

		r := &controllers.ClusterSummaryReconciler{
			Logger:        logr.Discard(),
			ReferenceMap:  make(map[corev1.ObjectReference]*libsveltosset.Set),
			GenericEvents: make(chan event.GenericEvent, 16),
		}
		DeferCleanup(func() {
			controllers.ClearDeployerFailureBackoff(r, types.NamespacedName{Namespace: testNamespaceB, Name: "cs-3"})
		})

		authErr := errors.New("401 unauthorized")

		// Trigger backoff timers on backoff-ns-a (clusters c1 and c2) and backoff-ns-b (cluster c3).
		r.NotifyDeployerComplete(testNamespaceA, "c1", "cs-1", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		r.NotifyDeployerComplete(testNamespaceA, "c1", "cs-1", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		r.NotifyDeployerComplete(testNamespaceA, "c2", "cs-2", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		r.NotifyDeployerComplete(testNamespaceA, "c2", "cs-2", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		r.NotifyDeployerComplete(testNamespaceB, "c3", "cs-3", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)
		r.NotifyDeployerComplete(testNamespaceB, "c3", "cs-3", "Resources", libsveltosv1beta1.ClusterTypeCapi, false, authErr)

		// Unrelated Secret in ns-a must not wake any ClusterSummary or allocate a ReferenceMap entry.
		unrelated := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespaceA, Name: "app-tls"}}
		Expect(controllers.RequeueClusterSummaryForReference(r, context.Background(), unrelated)).To(BeEmpty())
		Expect(r.ReferenceMap).To(BeEmpty())

		// c1-kubeconfig wakes only ns-a/cs-1 without PolicyMux deadlock.
		c1Secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespaceA, Name: "c1-kubeconfig"}}
		reqs := controllers.RequeueClusterSummaryForReference(r, context.Background(), c1Secret)
		Expect(reqs).To(HaveLen(1))
		Expect(reqs[0].NamespacedName).To(Equal(types.NamespacedName{Namespace: testNamespaceA, Name: "cs-1"}))

		// Second wake on c1-kubeconfig is empty because backoff state was cleared.
		Expect(controllers.RequeueClusterSummaryForReference(r, context.Background(), c1Secret)).To(BeEmpty())

		// Sveltos kubeconfig suffix (-sveltos-kubeconfig) wakes c2 cleanly.
		c2Secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespaceA, Name: "c2-sveltos-kubeconfig"}}
		reqs2 := controllers.RequeueClusterSummaryForReference(r, context.Background(), c2Secret)
		Expect(reqs2).To(HaveLen(1))
		Expect(reqs2[0].NamespacedName).To(Equal(types.NamespacedName{Namespace: testNamespaceA, Name: "cs-2"}))
	})

	It("ignores DryRunReconciliationError without expiring cooldown or re-enqueueing", func() {
		key := types.NamespacedName{Namespace: "dryrun-ns", Name: "cs-dryrun"}
		cooldownUntil := time.Now().Add(time.Minute)
		r := &controllers.ClusterSummaryReconciler{
			GenericEvents: make(chan event.GenericEvent, 4),
			NextReconcileTimes: map[types.NamespacedName]controllers.ReconcileCooldown{
				key: {Until: cooldownUntil, Generation: 1},
			},
		}

		r.NotifyDeployerComplete("dryrun-ns", "c", "cs-dryrun", string(libsveltosv1beta1.FeatureHelm),
			libsveltosv1beta1.ClusterTypeSveltos, false, &configv1beta1.DryRunReconciliationError{})

		Consistently(r.GenericEvents, 50*time.Millisecond).ShouldNot(Receive())
		Expect(r.NextReconcileTimes).To(HaveKey(key))
	})

	It("routes pull-mode FeatureStatusFailed and ProcessingMismatch into status inspection when config matches", func() {
		const (
			clusterNS   = "pull-ns"
			clusterName = "pull-cluster"
			csName      = "cs-pull"
		)

		hash := []byte("hash-v1")
		failedStatus := libsveltosv1beta1.FeatureStatusFailed
		cg := &libsveltosv1beta1.ConfigurationGroup{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  clusterNS,
				Name:       "cg-pull-test",
				Generation: 2,
				Labels: map[string]string{
					"pullmode.projectsveltos.io/clustername":      clusterName,
					"pullmode.projectsveltos.io/requestorkind":    configv1beta1.ClusterSummaryKind,
					"pullmode.projectsveltos.io/requestorfeature": string(libsveltosv1beta1.FeatureResources),
				},
				Annotations: map[string]string{
					"pullmode.projectsveltos.io/requestorname": csName,
				},
			},
			Spec: libsveltosv1beta1.ConfigurationGroupSpec{
				Action:        libsveltosv1beta1.ActionDeploy,
				UpdatePhase:   libsveltosv1beta1.UpdatePhaseReady,
				RequestorHash: hash,
			},
			Status: libsveltosv1beta1.ConfigurationGroupStatus{
				ObservedGeneration:    2,
				ObservedRequestorHash: hash,
				DeploymentStatus:      &failedStatus,
			},
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cg).Build()
		DeferCleanup(func() {
			controllers.SetManagementClusterAPIReader(nil)
		})
		controllers.SetManagementClusterAPIReader(fakeClient)

		r := &controllers.ClusterSummaryReconciler{
			Client: fakeClient,
			Scheme: scheme,
		}
		cs := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{Namespace: clusterNS, Name: csName},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: clusterNS,
				ClusterName:      clusterName,
				ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			},
		}

		// pullmode.IsBeingProvisioned returns false when DeploymentStatus == Failed,
		// so ShouldCheckPullModeStatus must still return true for matching config.
		Expect(pullmode.IsBeingProvisioned(context.Background(), fakeClient, clusterNS, clusterName,
			configv1beta1.ClusterSummaryKind, csName, string(libsveltosv1beta1.FeatureResources), logr.Discard())).To(BeFalse())
		Expect(controllers.ShouldCheckPullModeStatus(r, context.Background(), cs,
			libsveltosv1beta1.FeatureResources, true, logr.Discard())).To(BeTrue())
		Expect(controllers.ShouldCheckPullModeStatus(r, context.Background(), cs,
			libsveltosv1beta1.FeatureResources, false, logr.Discard())).To(BeFalse())

		// ProcessingMismatch (stale ObservedRequestorHash) must also route to status inspection.
		cg.Status.ObservedRequestorHash = []byte("hash-v0")
		cg.Status.DeploymentStatus = nil
		Expect(fakeClient.Update(context.Background(), cg)).To(Succeed())
		Expect(controllers.ShouldCheckPullModeStatus(r, context.Background(), cs,
			libsveltosv1beta1.FeatureResources, true, logr.Discard())).To(BeTrue())
	})

	It("returns error without re-queueing immediately when MaxConsecutiveFailures is set", func() {
		const maxFailNS = "backoff-default"
		maxFailures := uint(3)
		cs := &configv1beta1.ClusterSummary{
			ObjectMeta: metav1.ObjectMeta{Namespace: maxFailNS, Name: "cs-max-fail"},
			Spec: configv1beta1.ClusterSummarySpec{
				ClusterNamespace: maxFailNS,
				ClusterName:      "c1",
				ClusterType:      libsveltosv1beta1.ClusterTypeCapi,
				ClusterProfileSpec: configv1beta1.Spec{
					MaxConsecutiveFailures: &maxFailures,
				},
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cs).Build()
		csScope, err := scope.NewClusterSummaryScope(&scope.ClusterSummaryScopeParams{
			Client:         fakeClient,
			Logger:         logr.Discard(),
			ClusterSummary: cs,
			ControllerName: testControllerNameSummary,
		})
		Expect(err).To(BeNil())

		r := getClusterSummaryReconciler(fakeClient, nil)
		f := controllers.GetHandlersForFeature(libsveltosv1beta1.FeatureResources)
		transientErr := errors.New("webhook temporarily unavailable")

		shouldReturn, retErr := controllers.HandleDeployerError(r, transientErr, csScope, f, []byte("h1"), logr.Discard())
		Expect(shouldReturn).To(BeTrue())
		Expect(retErr).To(MatchError(transientErr))
	})
})
