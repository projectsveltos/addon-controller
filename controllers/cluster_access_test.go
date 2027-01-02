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
	"fmt"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

const (
	accessTestNamespace    = "ns"
	firstClusterName       = "c1"
	unsupportedClusterName = "name"
)

// fakeClusterAccessChecker allows a ServiceAccount to get the clusters whose name is in allowed
type fakeClusterAccessChecker struct {
	mutex   sync.Mutex
	allowed map[string]bool
	err     error
	calls   int
}

func (f *fakeClusterAccessChecker) CanGetCluster(_ context.Context, _, _ string,
	cluster *corev1.ObjectReference) (bool, error) {

	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	return f.allowed[cluster.Name], nil
}

func (f *fakeClusterAccessChecker) numberOfCalls() int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.calls
}

// blockingClusterAccessChecker waits for release to be closed before answering: the answer is err
// if set, otherwise true
type blockingClusterAccessChecker struct {
	release chan struct{}
	err     error

	mutex sync.Mutex
	calls int
}

func (b *blockingClusterAccessChecker) CanGetCluster(ctx context.Context, _, _ string,
	_ *corev1.ObjectReference) (bool, error) {

	b.mutex.Lock()
	b.calls++
	b.mutex.Unlock()

	select {
	case <-b.release:
	case <-ctx.Done():
		return false, ctx.Err()
	}

	if b.err != nil {
		return false, b.err
	}
	return true, nil
}

func (b *blockingClusterAccessChecker) numberOfCalls() int {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.calls
}

func newSveltosClusterRef(namespace, name string) corev1.ObjectReference {
	return corev1.ObjectReference{
		APIVersion: libsveltosv1beta1.GroupVersion.String(),
		Kind:       libsveltosv1beta1.SveltosClusterKind,
		Namespace:  namespace,
		Name:       name,
	}
}

var _ = Describe("Cluster access", func() {
	var logger logr.Logger

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig())
	})

	Context("filterAccessibleClusters", func() {
		It("returns the clusters the ServiceAccount can get, in the same order", func() {
			checker := &fakeClusterAccessChecker{allowed: map[string]bool{firstClusterName: true, "c3": true}}
			clusters := []corev1.ObjectReference{
				newSveltosClusterRef("ns1", firstClusterName),
				newSveltosClusterRef("ns2", "c2"),
				newSveltosClusterRef("ns3", "c3"),
			}

			result, err := controllers.FilterAccessibleClusters(context.TODO(), checker, accessTestNamespace, "sa", clusters)
			Expect(err).To(BeNil())
			Expect(result).To(Equal([]corev1.ObjectReference{clusters[0], clusters[2]}))
		})

		It("checks more clusters than the number of concurrent checks, keeping the order", func() {
			const numberOfClusters = 100
			checker := &fakeClusterAccessChecker{allowed: map[string]bool{}}
			clusters := make([]corev1.ObjectReference, 0, numberOfClusters)
			expected := make([]corev1.ObjectReference, 0, numberOfClusters/2)
			for i := 0; i < numberOfClusters; i++ {
				cluster := newSveltosClusterRef(accessTestNamespace, fmt.Sprintf("cluster-%d", i))
				clusters = append(clusters, cluster)
				if i%2 == 0 {
					checker.allowed[cluster.Name] = true
					expected = append(expected, cluster)
				}
			}

			result, err := controllers.FilterAccessibleClusters(context.TODO(), checker, accessTestNamespace, "sa", clusters)
			Expect(err).To(BeNil())
			Expect(result).To(Equal(expected))
			Expect(checker.numberOfCalls()).To(Equal(numberOfClusters))
		})

		It("returns an error when a check fails", func() {
			checker := &fakeClusterAccessChecker{err: errors.New("kube-apiserver unreachable")}
			clusters := []corev1.ObjectReference{newSveltosClusterRef(accessTestNamespace, firstClusterName)}

			_, err := controllers.FilterAccessibleClusters(context.TODO(), checker, accessTestNamespace, "sa", clusters)
			Expect(err).ToNot(BeNil())
		})
	})

	Context("restrictClustersToServiceAccount", func() {
		var checker *fakeClusterAccessChecker
		var restore func()
		var clusters []corev1.ObjectReference
		var labels map[string]string

		BeforeEach(func() {
			checker = &fakeClusterAccessChecker{allowed: map[string]bool{firstClusterName: true}}
			restore = controllers.SetClusterAccessChecker(checker)

			clusters = []corev1.ObjectReference{
				newSveltosClusterRef("ns1", firstClusterName),
				newSveltosClusterRef("ns2", "c2"),
			}
			labels = map[string]string{
				libsveltosv1beta1.ServiceAccountNameLabel:      "sa",
				libsveltosv1beta1.ServiceAccountNamespaceLabel: "tenant",
			}
		})

		AfterEach(func() {
			restore()
		})

		It("returns all clusters, without any check, when restrictToAccessibleClusters is not set", func() {
			result, err := controllers.RestrictClustersToServiceAccount(context.TODO(), false, "", labels, clusters, logger)
			Expect(err).To(BeNil())
			Expect(result).To(Equal(clusters))
			Expect(checker.numberOfCalls()).To(Equal(0))
		})

		It("returns only the clusters the ServiceAccount can get", func() {
			result, err := controllers.RestrictClustersToServiceAccount(context.TODO(), true, "", labels, clusters, logger)
			Expect(err).To(BeNil())
			Expect(result).To(Equal([]corev1.ObjectReference{clusters[0]}))
		})

		It("returns no cluster when the ServiceAccount labels are missing", func() {
			result, err := controllers.RestrictClustersToServiceAccount(context.TODO(), true, "", nil, clusters, logger)
			Expect(err).To(BeNil())
			Expect(result).To(BeEmpty())
			Expect(checker.numberOfCalls()).To(Equal(0))
		})

		It("returns no cluster when one of the ServiceAccount labels is missing or empty", func() {
			delete(labels, libsveltosv1beta1.ServiceAccountNameLabel)
			result, err := controllers.RestrictClustersToServiceAccount(context.TODO(), true, "", labels, clusters, logger)
			Expect(err).To(BeNil())
			Expect(result).To(BeEmpty())

			labels[libsveltosv1beta1.ServiceAccountNameLabel] = ""
			result, err = controllers.RestrictClustersToServiceAccount(context.TODO(), true, "", labels, clusters, logger)
			Expect(err).To(BeNil())
			Expect(result).To(BeEmpty())
			Expect(checker.numberOfCalls()).To(Equal(0))
		})

		It("returns no cluster when a namespaced object uses a ServiceAccount of another namespace", func() {
			result, err := controllers.RestrictClustersToServiceAccount(context.TODO(), true, "other", labels,
				clusters, logger)
			Expect(err).To(BeNil())
			Expect(result).To(BeEmpty())
			Expect(checker.numberOfCalls()).To(Equal(0))
		})

		It("accepts a namespaced object using a ServiceAccount of its own namespace", func() {
			result, err := controllers.RestrictClustersToServiceAccount(context.TODO(), true, "tenant", labels,
				clusters, logger)
			Expect(err).To(BeNil())
			Expect(result).To(Equal([]corev1.ObjectReference{clusters[0]}))
		})

		It("returns an error, never an empty list, when permissions cannot be verified", func() {
			checker.err = errors.New("kube-apiserver unreachable")
			result, err := controllers.RestrictClustersToServiceAccount(context.TODO(), true, "", labels, clusters, logger)
			Expect(err).ToNot(BeNil())
			Expect(result).To(BeNil())
		})
	})

	Context("getClusterAccessReconcileResult", func() {
		It("requeues an object with restrictToAccessibleClusters set", func() {
			result := controllers.GetClusterAccessReconcileResult(true)
			Expect(result.RequeueAfter).To(Equal(5 * time.Minute))
		})

		It("does not requeue an object without restrictToAccessibleClusters", func() {
			result := controllers.GetClusterAccessReconcileResult(false)
			Expect(result.RequeueAfter).To(BeZero())
		})
	})

	Context("getClusterGroupAndResource", func() {
		It("returns group and resource of a SveltosCluster", func() {
			cluster := newSveltosClusterRef(accessTestNamespace, "name")
			group, resource, err := controllers.GetClusterGroupAndResource(&cluster)
			Expect(err).To(BeNil())
			Expect(group).To(Equal("lib.projectsveltos.io"))
			Expect(resource).To(Equal("sveltosclusters"))
		})

		It("returns group and resource of a CAPI Cluster", func() {
			cluster := corev1.ObjectReference{
				APIVersion: clusterv1.GroupVersion.String(), Kind: clusterKind, Namespace: accessTestNamespace, Name: unsupportedClusterName,
			}
			group, resource, err := controllers.GetClusterGroupAndResource(&cluster)
			Expect(err).To(BeNil())
			Expect(group).To(Equal("cluster.x-k8s.io"))
			Expect(resource).To(Equal("clusters"))
		})

		It("returns an error for any other kind", func() {
			cluster := corev1.ObjectReference{APIVersion: testV1APIVersion, Kind: testKindConfigMap, Namespace: accessTestNamespace, Name: unsupportedClusterName}
			_, _, err := controllers.GetClusterGroupAndResource(&cluster)
			Expect(err).ToNot(BeNil())
		})
	})

	Context("cached checker", func() {
		var checker *fakeClusterAccessChecker
		var now time.Time
		var cached controllers.ClusterAccessChecker
		var cluster corev1.ObjectReference
		const ttl = time.Minute

		BeforeEach(func() {
			checker = &fakeClusterAccessChecker{allowed: map[string]bool{firstClusterName: true}}
			now = time.Now()
			cached = controllers.NewCachedClusterAccessChecker(checker, ttl, func() time.Time { return now })
			cluster = newSveltosClusterRef(accessTestNamespace, firstClusterName)
		})

		It("asks once for the same ServiceAccount and cluster until the entry expires", func() {
			allowed, err := cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			Expect(err).To(BeNil())
			Expect(allowed).To(BeTrue())

			now = now.Add(ttl / 2)
			allowed, err = cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			Expect(err).To(BeNil())
			Expect(allowed).To(BeTrue())
			Expect(checker.numberOfCalls()).To(Equal(1))

			now = now.Add(ttl)
			_, err = cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			Expect(err).To(BeNil())
			Expect(checker.numberOfCalls()).To(Equal(2))
		})

		It("sees permissions revoked once the entry expired", func() {
			allowed, err := cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			Expect(err).To(BeNil())
			Expect(allowed).To(BeTrue())

			checker.mutex.Lock()
			checker.allowed[firstClusterName] = false
			checker.mutex.Unlock()

			now = now.Add(2 * ttl)
			allowed, err = cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			Expect(err).To(BeNil())
			Expect(allowed).To(BeFalse())
		})

		It("keeps a different entry for each ServiceAccount", func() {
			_, err := cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa1", &cluster)
			Expect(err).To(BeNil())
			_, err = cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa2", &cluster)
			Expect(err).To(BeNil())
			Expect(checker.numberOfCalls()).To(Equal(2))
		})

		// askConcurrently asks, from numberOfCallers goroutines, whether sa can get cluster. It returns once
		// all of them are waiting for the answer, and a function returning their results once released.
		askConcurrently := func(blocking *blockingClusterAccessChecker, numberOfCallers int, sa string,
			cluster *corev1.ObjectReference) (results func() []error) {

			cachedBlocking := controllers.NewCachedClusterAccessChecker(blocking, ttl, func() time.Time { return now })
			errs := make([]error, numberOfCallers)
			answers := make([]bool, numberOfCallers)
			var wg sync.WaitGroup
			for i := 0; i < numberOfCallers; i++ {
				wg.Add(1)
				go func(i int) {
					defer GinkgoRecover()
					defer wg.Done()
					answers[i], errs[i] = cachedBlocking.CanGetCluster(context.TODO(), accessTestNamespace, sa, cluster)
				}(i)
			}

			// The first caller is checking. Give the others time to start waiting for it.
			Eventually(blocking.numberOfCalls, timeout, pollingInterval).Should(Equal(1))
			Consistently(blocking.numberOfCalls, time.Second, pollingInterval).Should(Equal(1))

			return func() []error {
				close(blocking.release)
				wg.Wait()
				for i := range errs {
					if errs[i] == nil {
						Expect(answers[i]).To(BeTrue())
					}
				}
				return errs
			}
		}

		It("sends one request when many callers ask the same question at the same time", func() {
			blocking := &blockingClusterAccessChecker{release: make(chan struct{})}
			results := askConcurrently(blocking, 10, "sa", &cluster)

			for _, err := range results() {
				Expect(err).To(BeNil())
			}
			Expect(blocking.numberOfCalls()).To(Equal(1))
		})

		It("fails the callers waiting for a check that failed, and does not remember the failure", func() {
			blocking := &blockingClusterAccessChecker{release: make(chan struct{}), err: errors.New("unreachable")}
			results := askConcurrently(blocking, 5, "sa", &cluster)

			for _, err := range results() {
				Expect(err).ToNot(BeNil())
			}
			Expect(blocking.numberOfCalls()).To(Equal(1))

			// Not remembered: the next question is a new check
			_, err := cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			Expect(err).To(BeNil())
			Expect(checker.numberOfCalls()).To(Equal(1))
		})

		It("stops waiting for a check in flight when the context is done", func() {
			blocking := &blockingClusterAccessChecker{release: make(chan struct{})}
			blockingCached := controllers.NewCachedClusterAccessChecker(blocking, ttl, func() time.Time { return now })

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				_, _ = blockingCached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			}()
			Eventually(blocking.numberOfCalls, timeout, pollingInterval).Should(Equal(1))

			ctx, cancel := context.WithCancel(context.TODO())
			cancel()
			_, err := blockingCached.CanGetCluster(ctx, accessTestNamespace, "sa", &cluster)
			Expect(err).To(MatchError(context.Canceled))
			Expect(blocking.numberOfCalls()).To(Equal(1))

			close(blocking.release)
			wg.Wait()
		})

		It("does not share a check between different ServiceAccounts", func() {
			blocking := &blockingClusterAccessChecker{release: make(chan struct{})}
			blockingCached := controllers.NewCachedClusterAccessChecker(blocking, ttl, func() time.Time { return now })

			var wg sync.WaitGroup
			for _, sa := range []string{"sa1", "sa2"} {
				wg.Add(1)
				go func(sa string) {
					defer GinkgoRecover()
					defer wg.Done()
					_, _ = blockingCached.CanGetCluster(context.TODO(), accessTestNamespace, sa, &cluster)
				}(sa)
			}
			Eventually(blocking.numberOfCalls, timeout, pollingInterval).Should(Equal(2))

			close(blocking.release)
			wg.Wait()
		})

		It("does not remember an error", func() {
			checker.err = errors.New("kube-apiserver unreachable")
			_, err := cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			Expect(err).ToNot(BeNil())

			checker.mutex.Lock()
			checker.err = nil
			checker.mutex.Unlock()

			allowed, err := cached.CanGetCluster(context.TODO(), accessTestNamespace, "sa", &cluster)
			Expect(err).To(BeNil())
			Expect(allowed).To(BeTrue())
		})
	})

	// Asks the kube-apiserver of the test environment, which authorizes requests with RBAC
	Context("SubjectAccessReview checker", func() {
		var namespace string
		var checker controllers.ClusterAccessChecker

		BeforeEach(func() {
			namespace = randomString()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

			checker = controllers.NewSubjectAccessReviewChecker(testEnv.Client)
		})

		// grantGetOnClusters allows subject to get the resources named in resourceNames in the namespace
		grantGetOnClusters := func(subject rbacv1.Subject, group, resource string, resourceNames ...string) {
			role := &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: namespace},
				Rules: []rbacv1.PolicyRule{{
					APIGroups: []string{group}, Resources: []string{resource},
					Verbs: []string{testGetVerb}, ResourceNames: resourceNames,
				}},
			}
			Expect(testEnv.Create(context.TODO(), role)).To(Succeed())

			binding := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: randomString(), Namespace: namespace},
				RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: testTemplateRoleIdentifier, Name: role.Name},
				Subjects:   []rbacv1.Subject{subject},
			}
			Expect(testEnv.Create(context.TODO(), binding)).To(Succeed())
		}

		It("allows only the SveltosClusters named in the Role bound to the ServiceAccount", func() {
			serviceAccountName := randomString()
			grantGetOnClusters(rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: serviceAccountName,
				Namespace: namespace}, libsveltosv1beta1.GroupVersion.Group, "sveltosclusters", "cluster1")

			cluster1 := newSveltosClusterRef(namespace, "cluster1")
			cluster2 := newSveltosClusterRef(namespace, "cluster2")
			otherNamespace := newSveltosClusterRef(randomString(), "cluster1")

			Eventually(func() bool {
				allowed, err := checker.CanGetCluster(context.TODO(), namespace, serviceAccountName, &cluster1)
				return err == nil && allowed
			}, timeout, pollingInterval).Should(BeTrue())

			allowed, err := checker.CanGetCluster(context.TODO(), namespace, serviceAccountName, &cluster2)
			Expect(err).To(BeNil())
			Expect(allowed).To(BeFalse())

			allowed, err = checker.CanGetCluster(context.TODO(), namespace, serviceAccountName, &otherNamespace)
			Expect(err).To(BeNil())
			Expect(allowed).To(BeFalse())

			allowed, err = checker.CanGetCluster(context.TODO(), namespace, randomString(), &cluster1)
			Expect(err).To(BeNil())
			Expect(allowed).To(BeFalse())
		})

		It("allows a ServiceAccount whose group is bound to the Role", func() {
			serviceAccountName := randomString()
			grantGetOnClusters(rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName,
				Name: "system:serviceaccounts:" + namespace}, clusterv1.GroupVersion.Group, "clusters", "cluster1")

			cluster := corev1.ObjectReference{
				APIVersion: clusterv1.GroupVersion.String(), Kind: clusterKind, Namespace: namespace, Name: "cluster1",
			}

			Eventually(func() bool {
				allowed, err := checker.CanGetCluster(context.TODO(), namespace, serviceAccountName, &cluster)
				return err == nil && allowed
			}, timeout, pollingInterval).Should(BeTrue())
		})
	})

	// The reconcilers drop the clusters the ServiceAccount cannot get from what they match
	Context("Reconcilers", func() {
		var checker *fakeClusterAccessChecker
		var restore func()
		var tenantNamespace string
		var labelKey, labelValue string
		var accessible, notAccessible *libsveltosv1beta1.SveltosCluster
		var serviceAccountLabels map[string]string

		BeforeEach(func() {
			tenantNamespace = randomString()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: tenantNamespace}}
			Expect(testEnv.Create(context.TODO(), ns)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, ns)).To(Succeed())

			// Labels no other test uses: only the clusters of this test are matched
			labelKey, labelValue = randomString(), randomString()

			newCluster := func() *libsveltosv1beta1.SveltosCluster {
				cluster := &libsveltosv1beta1.SveltosCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name: randomString(), Namespace: tenantNamespace,
						Labels: map[string]string{labelKey: labelValue},
					},
				}
				Expect(testEnv.Create(context.TODO(), cluster)).To(Succeed())
				Expect(waitForObject(context.TODO(), testEnv.Client, cluster)).To(Succeed())

				// Only ready clusters match
				Eventually(func() error {
					current := &libsveltosv1beta1.SveltosCluster{}
					if err := testEnv.Get(context.TODO(), client.ObjectKeyFromObject(cluster), current); err != nil {
						return err
					}
					current.Status.Ready = true
					return testEnv.Status().Update(context.TODO(), current)
				}, timeout, pollingInterval).Should(Succeed())
				return cluster
			}
			accessible, notAccessible = newCluster(), newCluster()

			checker = &fakeClusterAccessChecker{allowed: map[string]bool{accessible.Name: true}}
			restore = controllers.SetClusterAccessChecker(checker)

			serviceAccountLabels = map[string]string{
				libsveltosv1beta1.ServiceAccountNameLabel:      randomString(),
				libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantNamespace,
			}
		})

		AfterEach(func() {
			restore()
		})

		selector := func() libsveltosv1beta1.Selector {
			return libsveltosv1beta1.Selector{
				LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{labelKey: labelValue}},
			}
		}

		newClusterProfileReconciler := func() *controllers.ClusterProfileReconciler {
			return &controllers.ClusterProfileReconciler{
				Client:          testEnv,
				Scheme:          scheme,
				ClusterMap:      make(map[corev1.ObjectReference]*libsveltosset.Set),
				ClusterProfiles: make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
				ClusterLabels:   make(map[corev1.ObjectReference]map[string]string),
				Mux:             sync.Mutex{},
			}
		}

		// reconcileClusterProfile reconciles clusterProfile until the matching clusters are the expected ones
		// (the clusters just created may not be in the cache yet) and returns the last result
		reconcileClusterProfile := func(clusterProfile *configv1beta1.ClusterProfile,
			expectedClusters ...*libsveltosv1beta1.SveltosCluster) ctrl.Result {

			var result ctrl.Result
			reconciler := newClusterProfileReconciler()
			Eventually(func() bool {
				var err error
				result, err = reconciler.Reconcile(context.TODO(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(clusterProfile)})
				if err != nil {
					return false
				}

				current := &configv1beta1.ClusterProfile{}
				err = testEnv.Get(context.TODO(), client.ObjectKeyFromObject(clusterProfile), current)
				if err != nil || len(current.Status.MatchingClusterRefs) != len(expectedClusters) {
					return false
				}
				for i := range expectedClusters {
					if !containsCluster(current.Status.MatchingClusterRefs, expectedClusters[i]) {
						return false
					}
				}
				return true
			}, timeout, pollingInterval).Should(BeTrue())

			return result
		}

		It("ClusterProfile matches only the clusters the ServiceAccount can get and is requeued", func() {
			clusterProfile := &configv1beta1.ClusterProfile{
				ObjectMeta: metav1.ObjectMeta{
					Name: clusterProfileNamePrefix + randomString(), Labels: serviceAccountLabels,
				},
				Spec: configv1beta1.Spec{ClusterSelector: selector(), RestrictToAccessibleClusters: true},
			}
			Expect(testEnv.Create(context.TODO(), clusterProfile)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, clusterProfile)).To(Succeed())

			result := reconcileClusterProfile(clusterProfile, accessible)
			Expect(result.RequeueAfter).To(Equal(5 * time.Minute))
		})

		It("ClusterProfile without restrictToAccessibleClusters matches all the clusters and is not requeued", func() {
			clusterProfile := &configv1beta1.ClusterProfile{
				ObjectMeta: metav1.ObjectMeta{
					Name: clusterProfileNamePrefix + randomString(), Labels: serviceAccountLabels,
				},
				Spec: configv1beta1.Spec{ClusterSelector: selector()},
			}
			Expect(testEnv.Create(context.TODO(), clusterProfile)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, clusterProfile)).To(Succeed())

			result := reconcileClusterProfile(clusterProfile, accessible, notAccessible)
			Expect(result.RequeueAfter).To(BeZero())
			Expect(checker.numberOfCalls()).To(Equal(0))
		})

		It("ClusterProfile with restrictToAccessibleClusters and no ServiceAccount labels matches nothing", func() {
			clusterProfile := &configv1beta1.ClusterProfile{
				ObjectMeta: metav1.ObjectMeta{Name: clusterProfileNamePrefix + randomString()},
				Spec:       configv1beta1.Spec{ClusterSelector: selector(), RestrictToAccessibleClusters: true},
			}
			Expect(testEnv.Create(context.TODO(), clusterProfile)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, clusterProfile)).To(Succeed())

			reconcileClusterProfile(clusterProfile)
			Expect(checker.numberOfCalls()).To(Equal(0))
		})

		It("ClusterSet selects clusters among the ones the ServiceAccount can get", func() {
			// Without the restriction a ClusterSet with maxReplicas 1 could select the cluster
			// the ServiceAccount cannot get, leaving the consumer with nothing.
			clusterSet := &libsveltosv1beta1.ClusterSet{
				ObjectMeta: metav1.ObjectMeta{Name: randomString(), Labels: serviceAccountLabels},
				Spec: libsveltosv1beta1.Spec{
					ClusterSelector: selector(), MaxReplicas: 1, RestrictToAccessibleClusters: true,
				},
			}
			Expect(testEnv.Create(context.TODO(), clusterSet)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, clusterSet)).To(Succeed())

			reconciler := &controllers.ClusterSetReconciler{
				Client:        testEnv,
				Scheme:        scheme,
				ClusterMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
				ClusterSetMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
				ClusterSets:   make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
				ClusterLabels: make(map[corev1.ObjectReference]map[string]string),
				Mux:           sync.Mutex{},
			}

			var result ctrl.Result
			Eventually(func() bool {
				var err error
				result, err = reconciler.Reconcile(context.TODO(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(clusterSet)})
				if err != nil {
					return false
				}

				current := &libsveltosv1beta1.ClusterSet{}
				err = testEnv.Get(context.TODO(), client.ObjectKeyFromObject(clusterSet), current)
				return err == nil &&
					len(current.Status.MatchingClusterRefs) == 1 && containsCluster(current.Status.MatchingClusterRefs, accessible) &&
					len(current.Status.SelectedClusterRefs) == 1 && containsCluster(current.Status.SelectedClusterRefs, accessible)
			}, timeout, pollingInterval).Should(BeTrue())
			Expect(result.RequeueAfter).To(Equal(5 * time.Minute))
		})

		It("Set matches nothing when its ServiceAccount is in another namespace", func() {
			serviceAccountLabels[libsveltosv1beta1.ServiceAccountNamespaceLabel] = randomString()
			set := &libsveltosv1beta1.Set{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(), Namespace: tenantNamespace, Labels: serviceAccountLabels,
				},
				Spec: libsveltosv1beta1.Spec{
					ClusterSelector: selector(), MaxReplicas: 1, RestrictToAccessibleClusters: true,
				},
			}
			Expect(testEnv.Create(context.TODO(), set)).To(Succeed())
			Expect(waitForObject(context.TODO(), testEnv.Client, set)).To(Succeed())

			reconciler := &controllers.SetReconciler{
				Client:        testEnv,
				Scheme:        scheme,
				ClusterMap:    make(map[corev1.ObjectReference]*libsveltosset.Set),
				SetMap:        make(map[corev1.ObjectReference]*libsveltosset.Set),
				Sets:          make(map[corev1.ObjectReference]libsveltosv1beta1.Selector),
				ClusterLabels: make(map[corev1.ObjectReference]map[string]string),
				Mux:           sync.Mutex{},
			}

			// The Set is reconciled many times: it never matches a cluster
			for i := 0; i < 3; i++ {
				_, err := reconciler.Reconcile(context.TODO(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(set)})
				Expect(err).To(BeNil())
				time.Sleep(100 * time.Millisecond)
			}

			current := &libsveltosv1beta1.Set{}
			Expect(testEnv.Get(context.TODO(), client.ObjectKeyFromObject(set), current)).To(Succeed())
			Expect(current.Status.MatchingClusterRefs).To(BeEmpty())
			Expect(current.Status.SelectedClusterRefs).To(BeEmpty())
			Expect(checker.numberOfCalls()).To(Equal(0))
		})
	})
})

func containsCluster(refs []corev1.ObjectReference, cluster *libsveltosv1beta1.SveltosCluster) bool {
	for i := range refs {
		if refs[i].Namespace == cluster.Namespace && refs[i].Name == cluster.Name {
			return true
		}
	}
	return false
}
