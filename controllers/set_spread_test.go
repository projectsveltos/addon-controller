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
	"sync"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

const (
	spreadC1 = "c1"
	spreadC2 = "c2"
	spreadC3 = "c3"
	spreadS1 = "s1"
	spreadS2 = "s2"
	spreadS3 = "s3"

	spreadP1     = "p1"
	spreadP2     = "p2"
	spreadP3     = "p3"
	spreadP4     = "p4"
	spreadTenant = "tenant"
	spreadProf   = "prof"
)

func spreadTestCluster(name string) corev1.ObjectReference {
	return corev1.ObjectReference{
		Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
		Namespace: "clusters", Name: name,
	}
}

func spreadTestConsumers(names ...string) []controllers.SetConsumer {
	consumers := make([]controllers.SetConsumer, len(names))
	for i := range names {
		consumers[i] = controllers.NewSetConsumer(configv1beta1.ClusterProfileKind, "", names[i],
			metav1.NewTime(time.Unix(int64(i), 0)))
	}
	return consumers
}

func spreadTestEntry(name string, clusters ...corev1.ObjectReference) libsveltosv1beta1.ConsumerAssignment {
	return libsveltosv1beta1.ConsumerAssignment{
		Kind: configv1beta1.ClusterProfileKind, Name: name, ClusterRefs: clusters,
	}
}

// spreadTestLoad returns, for each cluster, how many consumers it is assigned to
func spreadTestLoad(assignments []libsveltosv1beta1.ConsumerAssignment) map[string]int {
	load := make(map[string]int)
	for i := range assignments {
		for j := range assignments[i].ClusterRefs {
			load[assignments[i].ClusterRefs[j].Name]++
		}
	}
	return load
}

func spreadTestEntryClusters(assignments []libsveltosv1beta1.ConsumerAssignment, name string) []string {
	for i := range assignments {
		if assignments[i].Name != name {
			continue
		}
		names := make([]string, 0, len(assignments[i].ClusterRefs))
		for j := range assignments[i].ClusterRefs {
			names = append(names, assignments[i].ClusterRefs[j].Name)
		}
		return names
	}
	return nil
}

var _ = Describe("Set Spread policy: assignClusters", func() {
	var pool []corev1.ObjectReference

	BeforeEach(func() {
		pool = []corev1.ObjectReference{spreadTestCluster(spreadC1), spreadTestCluster(spreadC2), spreadTestCluster(spreadC3)}
	})

	It("spreads consumers evenly over the pool", func() {
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2, spreadP3), nil, pool, 1)
		Expect(assignments).To(HaveLen(3))
		Expect(spreadTestLoad(assignments)).To(Equal(map[string]int{spreadC1: 1, spreadC2: 1, spreadC3: 1}))
	})

	It("is deterministic: the same input always gives the same assignment", func() {
		first := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2, spreadP3), nil, pool, 1)
		second := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2, spreadP3), nil, pool, 1)
		Expect(first).To(Equal(second))
		Expect(spreadTestEntryClusters(first, spreadP1)).To(Equal([]string{spreadC1}))
	})

	It("does not pile new picks onto the lowest named cluster when clusters are tied", func() {
		// 3 consumers on 3 clusters with maxReplicas 1: each cluster serves exactly one consumer
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2, spreadP3), nil, pool, 1)
		Expect(spreadTestLoad(assignments)).To(Equal(map[string]int{spreadC1: 1, spreadC2: 1, spreadC3: 1}))

		// Then maxReplicas goes to 2: every consumer keeps its cluster and gets one more.
		// Always taking the lowest named tied cluster would end with loads 3, 2 and 1
		assignments = controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2, spreadP3), assignments, pool, 2)
		Expect(spreadTestLoad(assignments)).To(Equal(map[string]int{spreadC1: 2, spreadC2: 2, spreadC3: 2}))
		for _, name := range []string{spreadP1, spreadP2, spreadP3} {
			Expect(spreadTestEntryClusters(assignments, name)).To(HaveLen(2))
		}
	})

	It("shares clusters, least loaded first, when there are more consumers than clusters", func() {
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2, spreadP3, spreadP4, "p5", "p6", "p7"),
			nil, pool, 1)
		load := spreadTestLoad(assignments)
		Expect(load[spreadC1]).To(Equal(3))
		Expect(load[spreadC2]).To(Equal(2))
		Expect(load[spreadC3]).To(Equal(2))
	})

	It("assigns distinct clusters to one consumer", func() {
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1), nil, pool, 2)
		Expect(spreadTestEntryClusters(assignments, spreadP1)).To(ConsistOf(spreadC1, spreadC2))
	})

	It("keeps a healthy assignment and replaces only the lost cluster", func() {
		current := []libsveltosv1beta1.ConsumerAssignment{
			spreadTestEntry(spreadP1, spreadTestCluster(spreadC1), spreadTestCluster("gone")),
		}
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1), current, pool, 2)
		Expect(spreadTestEntryClusters(assignments, spreadP1)).To(Equal([]string{spreadC1, spreadC2}))
	})

	It("replaces a lost cluster with the least loaded one, not with a cluster another consumer uses", func() {
		current := []libsveltosv1beta1.ConsumerAssignment{
			spreadTestEntry(spreadP1, spreadTestCluster("gone")),
			spreadTestEntry(spreadP2, spreadTestCluster(spreadC1)),
		}
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2), current, pool, 1)
		Expect(spreadTestEntryClusters(assignments, spreadP1)).To(Equal([]string{spreadC2}))
		Expect(spreadTestEntryClusters(assignments, spreadP2)).To(Equal([]string{spreadC1}))
	})

	It("keeps current clusters and adds more when maxReplicas increases", func() {
		current := []libsveltosv1beta1.ConsumerAssignment{spreadTestEntry(spreadP1, spreadTestCluster(spreadC3))}
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1), current, pool, 3)
		Expect(spreadTestEntryClusters(assignments, spreadP1)).To(Equal([]string{spreadC3, spreadC1, spreadC2}))
	})

	It("drops the most loaded cluster first when maxReplicas decreases", func() {
		current := []libsveltosv1beta1.ConsumerAssignment{
			spreadTestEntry(spreadP1, spreadTestCluster(spreadC1), spreadTestCluster(spreadC2)),
			spreadTestEntry(spreadP2, spreadTestCluster(spreadC1)),
		}
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2), current, pool, 1)
		Expect(spreadTestEntryClusters(assignments, spreadP1)).To(Equal([]string{spreadC2}))
		Expect(spreadTestEntryClusters(assignments, spreadP2)).To(Equal([]string{spreadC1}))
	})

	It("drops the last assigned cluster on a tie when maxReplicas decreases", func() {
		current := []libsveltosv1beta1.ConsumerAssignment{
			spreadTestEntry(spreadP1, spreadTestCluster(spreadC2), spreadTestCluster(spreadC1)),
		}
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1), current, pool, 1)
		Expect(spreadTestEntryClusters(assignments, spreadP1)).To(Equal([]string{spreadC2}))
	})

	It("keeps an empty entry for every consumer when maxReplicas is zero", func() {
		current := []libsveltosv1beta1.ConsumerAssignment{spreadTestEntry(spreadP1, spreadTestCluster(spreadC1))}
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2), current, pool, 0)
		Expect(assignments).To(HaveLen(2))
		Expect(assignments[0].ClusterRefs).To(BeEmpty())
		Expect(assignments[1].ClusterRefs).To(BeEmpty())
	})

	It("keeps an empty entry for every consumer when the pool is empty", func() {
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2), nil, nil, 1)
		Expect(assignments).To(HaveLen(2))
		Expect(assignments[0].ClusterRefs).To(BeEmpty())
		Expect(assignments[1].ClusterRefs).To(BeEmpty())
	})

	It("assigns what exists when the pool is smaller than maxReplicas and tops up once it grows", func() {
		small := pool[:1]
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1), nil, small, 3)
		Expect(spreadTestEntryClusters(assignments, spreadP1)).To(Equal([]string{spreadC1}))

		assignments = controllers.AssignClusters(spreadTestConsumers(spreadP1), assignments, pool, 3)
		Expect(spreadTestEntryClusters(assignments, spreadP1)).To(Equal([]string{spreadC1, spreadC2, spreadC3}))
	})

	It("does not move existing consumers when a cluster joins the pool, but gives it to the next consumer", func() {
		twoClusters := pool[:2]
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2), nil, twoClusters, 1)

		consumers := spreadTestConsumers(spreadP1, spreadP2, spreadP3)
		updated := controllers.AssignClusters(consumers, assignments, pool, 1)
		Expect(spreadTestEntryClusters(updated, spreadP1)).To(Equal(spreadTestEntryClusters(assignments, spreadP1)))
		Expect(spreadTestEntryClusters(updated, spreadP2)).To(Equal(spreadTestEntryClusters(assignments, spreadP2)))
		Expect(spreadTestEntryClusters(updated, spreadP3)).To(Equal([]string{spreadC3}))
	})

	It("releases the load of a consumer that is gone", func() {
		current := []libsveltosv1beta1.ConsumerAssignment{
			spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)),
			spreadTestEntry("deleted", spreadTestCluster(spreadC2)),
		}
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP3), current, pool[:2], 1)
		Expect(assignments).To(HaveLen(2))
		Expect(spreadTestEntryClusters(assignments, "deleted")).To(BeNil())
		// c2 is not loaded anymore, so it is the only choice left for the new consumer
		Expect(spreadTestEntryClusters(assignments, spreadP3)).To(Equal([]string{spreadC2}))
	})

	It("balances several new consumers assigned in the same pass", func() {
		current := []libsveltosv1beta1.ConsumerAssignment{spreadTestEntry(spreadP1, spreadTestCluster(spreadC1))}
		assignments := controllers.AssignClusters(spreadTestConsumers(spreadP1, spreadP2, spreadP3), current, pool, 1)
		Expect(spreadTestLoad(assignments)).To(Equal(map[string]int{spreadC1: 1, spreadC2: 1, spreadC3: 1}))
	})
})

var _ = Describe("Set Spread policy: consumers and assignments", func() {
	var logger logr.Logger

	BeforeEach(func() {
		logger = textlogger.NewLogger(textlogger.NewConfig())
	})

	It("lists the ClusterProfiles referencing the ClusterSet, oldest first, skipping the ones being deleted", func() {
		clusterSet := &libsveltosv1beta1.ClusterSet{ObjectMeta: metav1.ObjectMeta{Name: randomString()}}
		Expect(addTypeInformationToObject(scheme, clusterSet)).To(Succeed())

		newProfile := func(name string, created int64, setRefs ...string) *configv1beta1.ClusterProfile {
			return &configv1beta1.ClusterProfile{
				ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(time.Unix(created, 0))},
				Spec:       configv1beta1.Spec{SetRefs: setRefs},
			}
		}
		deleting := newProfile("deleting", 1, clusterSet.Name)
		deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		deleting.Finalizers = []string{configv1beta1.ClusterProfileFinalizer}

		initObjects := []client.Object{
			newProfile("b-newer", 20, clusterSet.Name),
			newProfile("a-newer", 20, clusterSet.Name, "other"),
			newProfile("oldest", 10, clusterSet.Name),
			newProfile("unrelated", 5, "other"),
			deleting,
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		consumers, err := controllers.ListSetConsumers(context.TODO(), c, &scope.SetScope{Set: clusterSet})
		Expect(err).To(BeNil())
		assignments := controllers.AssignClusters(consumers, nil, nil, 1)
		names := make([]string, len(assignments))
		for i := range assignments {
			Expect(assignments[i].Kind).To(Equal(configv1beta1.ClusterProfileKind))
			names[i] = assignments[i].Name
		}
		Expect(names).To(Equal([]string{"oldest", "a-newer", "b-newer"}))
	})

	It("lists only the Profiles of the Set namespace referencing the Set", func() {
		set := &libsveltosv1beta1.Set{ObjectMeta: metav1.ObjectMeta{Namespace: randomString(), Name: randomString()}}
		Expect(addTypeInformationToObject(scheme, set)).To(Succeed())

		initObjects := []client.Object{
			&configv1beta1.Profile{
				ObjectMeta: metav1.ObjectMeta{Namespace: set.Namespace, Name: "mine"},
				Spec:       configv1beta1.Spec{SetRefs: []string{set.Name}},
			},
			&configv1beta1.Profile{
				ObjectMeta: metav1.ObjectMeta{Namespace: randomString(), Name: "other-namespace"},
				Spec:       configv1beta1.Spec{SetRefs: []string{set.Name}},
			},
			&configv1beta1.Profile{
				ObjectMeta: metav1.ObjectMeta{Namespace: set.Namespace, Name: "other-set"},
				Spec:       configv1beta1.Spec{SetRefs: []string{randomString()}},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		consumers, err := controllers.ListSetConsumers(context.TODO(), c, &scope.SetScope{Set: set})
		Expect(err).To(BeNil())
		assignments := controllers.AssignClusters(consumers, nil, nil, 1)
		Expect(assignments).To(HaveLen(1))
		Expect(assignments[0].Kind).To(Equal(configv1beta1.ProfileKind))
		Expect(assignments[0].Namespace).To(Equal(set.Namespace))
		Expect(assignments[0].Name).To(Equal("mine"))
	})

	It("selectClusters with Spread writes one entry per consumer and leaves selectedClusterRefs empty", func() {
		cluster1 := &libsveltosv1beta1.SveltosCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: randomString(), Name: randomString()},
			Status:     libsveltosv1beta1.SveltosClusterStatus{Ready: true},
		}
		cluster2 := &libsveltosv1beta1.SveltosCluster{
			ObjectMeta: metav1.ObjectMeta{Namespace: cluster1.Namespace, Name: randomString()},
			Status:     libsveltosv1beta1.SveltosClusterStatus{Ready: true},
		}
		clusterSet := &libsveltosv1beta1.ClusterSet{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec: libsveltosv1beta1.Spec{
				MaxReplicas: 1, SelectionPolicy: libsveltosv1beta1.SelectionPolicySpread,
			},
		}
		Expect(addTypeInformationToObject(scheme, clusterSet)).To(Succeed())
		clusterSet.Status.SelectedClusterRefs = []corev1.ObjectReference{{Name: "stale"}}
		clusterSet.Status.MatchingClusterRefs = []corev1.ObjectReference{
			{Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
				Namespace: cluster1.Namespace, Name: cluster1.Name},
			{Kind: libsveltosv1beta1.SveltosClusterKind, APIVersion: libsveltosv1beta1.GroupVersion.String(),
				Namespace: cluster2.Namespace, Name: cluster2.Name},
		}

		newProfile := func(name string) *configv1beta1.ClusterProfile {
			return &configv1beta1.ClusterProfile{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec:       configv1beta1.Spec{SetRefs: []string{clusterSet.Name}},
			}
		}
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(cluster1, cluster2, newProfile(spreadP1), newProfile(spreadP2)).Build()

		Expect(controllers.SelectClusters(context.TODO(), c, &scope.SetScope{Set: clusterSet}, logger)).To(Succeed())

		Expect(clusterSet.Status.SelectedClusterRefs).To(BeEmpty())
		Expect(clusterSet.Status.ConsumerAssignments).To(HaveLen(2))
		Expect(spreadTestLoad(clusterSet.Status.ConsumerAssignments)).To(HaveLen(2))
	})

	It("getAssignedClusters with Pack returns the shared selection", func() {
		status := &libsveltosv1beta1.Status{SelectedClusterRefs: []corev1.ObjectReference{spreadTestCluster(spreadC1)}}
		clusters, err := controllers.GetAssignedClusters(&libsveltosv1beta1.Spec{}, status,
			configv1beta1.ClusterProfileKind, "", spreadP1)
		Expect(err).To(BeNil())
		Expect(clusters).To(Equal(status.SelectedClusterRefs))
	})

	It("getAssignedClusters with Spread tells a missing entry from an empty entry", func() {
		spec := &libsveltosv1beta1.Spec{SelectionPolicy: libsveltosv1beta1.SelectionPolicySpread}
		status := &libsveltosv1beta1.Status{
			// A Set not processed yet and a Set with nothing matching both have no matching clusters:
			// only the entry tells them apart
			ConsumerAssignments: []libsveltosv1beta1.ConsumerAssignment{
				spreadTestEntry("with-cluster", spreadTestCluster(spreadC1)),
				spreadTestEntry("without-cluster"),
			},
		}

		clusters, err := controllers.GetAssignedClusters(spec, status, configv1beta1.ClusterProfileKind, "", "with-cluster")
		Expect(err).To(BeNil())
		Expect(clusters).To(Equal([]corev1.ObjectReference{spreadTestCluster(spreadC1)}))

		clusters, err = controllers.GetAssignedClusters(spec, status, configv1beta1.ClusterProfileKind, "", "without-cluster")
		Expect(err).To(BeNil())
		Expect(clusters).To(BeEmpty())

		_, err = controllers.GetAssignedClusters(spec, status, configv1beta1.ClusterProfileKind, "", "not-processed")
		Expect(err).To(MatchError(controllers.ErrAssignmentPending))

		// Same name, different kind or namespace: not the same consumer
		_, err = controllers.GetAssignedClusters(spec, status, configv1beta1.ProfileKind, "ns", "with-cluster")
		Expect(err).To(MatchError(controllers.ErrAssignmentPending))
	})

	It("ClusterProfile gets clusters, none, or a pending error from a Spread ClusterSet", func() {
		clusterSet := &libsveltosv1beta1.ClusterSet{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec:       libsveltosv1beta1.Spec{SelectionPolicy: libsveltosv1beta1.SelectionPolicySpread},
			Status: libsveltosv1beta1.Status{
				ConsumerAssignments: []libsveltosv1beta1.ConsumerAssignment{
					spreadTestEntry("assigned", spreadTestCluster(spreadC1)),
					spreadTestEntry("nothing-available"),
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(clusterSet).Build()
		reconciler := &controllers.ClusterProfileReconciler{Client: c, Scheme: scheme, Mux: sync.Mutex{}}
		setRefs := []string{clusterSet.Name}

		clusters, err := controllers.GetClustersFromClusterSets(reconciler, context.TODO(), "assigned", setRefs, logger)
		Expect(err).To(BeNil())
		Expect(clusters).To(Equal([]corev1.ObjectReference{spreadTestCluster(spreadC1)}))

		clusters, err = controllers.GetClustersFromClusterSets(reconciler, context.TODO(), "nothing-available", setRefs, logger)
		Expect(err).To(BeNil())
		Expect(clusters).To(BeEmpty())

		_, err = controllers.GetClustersFromClusterSets(reconciler, context.TODO(), "new", setRefs, logger)
		Expect(err).To(MatchError(controllers.ErrAssignmentPending))
	})

	It("Profile gets a pending error from a Spread Set which has not processed it", func() {
		set := &libsveltosv1beta1.Set{
			ObjectMeta: metav1.ObjectMeta{Namespace: randomString(), Name: randomString()},
			Spec:       libsveltosv1beta1.Spec{SelectionPolicy: libsveltosv1beta1.SelectionPolicySpread},
			Status: libsveltosv1beta1.Status{
				// matchingClusterRefs is not empty: it is not what tells the Set processed the Profile
				MatchingClusterRefs: []corev1.ObjectReference{spreadTestCluster(spreadC1)},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(set).Build()
		reconciler := &controllers.ProfileReconciler{
			Client: c, Scheme: scheme, SetMap: make(map[corev1.ObjectReference]*libsveltosset.Set),
		}

		_, err := controllers.GetClustersFromSets(reconciler, context.TODO(), set.Namespace, "new",
			[]string{set.Name}, logger)
		Expect(err).To(MatchError(controllers.ErrAssignmentPending))
	})
})

var _ = Describe("Set Spread policy: consumer events", func() {
	newClusterProfile := func(setRefs ...string) *configv1beta1.ClusterProfile {
		return &configv1beta1.ClusterProfile{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Spec:       configv1beta1.Spec{SetRefs: setRefs},
		}
	}

	drain := func(q workqueue.TypedRateLimitingInterface[reconcile.Request]) []reconcile.Request {
		requests := make([]reconcile.Request, 0)
		for q.Len() > 0 {
			item, _ := q.Get()
			requests = append(requests, item)
			q.Done(item)
		}
		return requests
	}

	newQueue := func() workqueue.TypedRateLimitingInterface[reconcile.Request] {
		return workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	}

	It("ignores updates that do not change setRefs or start the deletion", func() {
		old := newClusterProfile(spreadS1)
		updated := old.DeepCopy()
		updated.Labels = map[string]string{randomString(): randomString()}
		Expect(controllers.SetsAffectedByConsumerUpdate(old, updated)).To(BeEmpty())
	})

	It("returns the old and the new Sets when setRefs change", func() {
		old := newClusterProfile(spreadS1, spreadS2)
		updated := old.DeepCopy()
		updated.Spec.SetRefs = []string{spreadS2, spreadS3}
		Expect(controllers.SetsAffectedByConsumerUpdate(old, updated)).To(ConsistOf(spreadS1, spreadS2, spreadS3))
	})

	It("returns the Sets when the consumer starts being deleted", func() {
		old := newClusterProfile(spreadS1)
		updated := old.DeepCopy()
		updated.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		Expect(controllers.SetsAffectedByConsumerUpdate(old, updated)).To(ConsistOf(spreadS1))
	})

	It("enqueues the ClusterSets referenced by a ClusterProfile on create, update and delete", func() {
		h := controllers.ConsumerEventHandler(false)
		q := newQueue()
		defer q.ShutDown()

		profile := newClusterProfile(spreadS1, spreadS2)
		h.CreateFunc(context.TODO(), event.CreateEvent{Object: profile}, q)
		Expect(drain(q)).To(ConsistOf(
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadS1}},
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadS2}}))

		// A removed reference must release the assignment: the old Set is enqueued as well
		updated := profile.DeepCopy()
		updated.Spec.SetRefs = []string{spreadS2, spreadS3}
		h.UpdateFunc(context.TODO(), event.UpdateEvent{ObjectOld: profile, ObjectNew: updated}, q)
		Expect(drain(q)).To(ConsistOf(
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadS1}},
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadS2}},
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadS3}}))

		h.DeleteFunc(context.TODO(), event.DeleteEvent{Object: updated}, q)
		Expect(drain(q)).To(ConsistOf(
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadS2}},
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadS3}}))
	})

	It("enqueues nothing when a consumer is updated without changing its setRefs", func() {
		h := controllers.ConsumerEventHandler(false)
		q := newQueue()
		defer q.ShutDown()

		old := newClusterProfile(spreadS1)
		updated := old.DeepCopy()
		updated.Status.MatchingClusterRefs = []corev1.ObjectReference{spreadTestCluster(spreadC1)}
		h.UpdateFunc(context.TODO(), event.UpdateEvent{ObjectOld: old, ObjectNew: updated}, q)
		Expect(drain(q)).To(BeEmpty())
	})

	It("enqueues the Sets of the Profile namespace for a Profile", func() {
		h := controllers.ConsumerEventHandler(true)
		q := newQueue()
		defer q.ShutDown()

		profile := &configv1beta1.Profile{
			ObjectMeta: metav1.ObjectMeta{Namespace: randomString(), Name: randomString()},
			Spec:       configv1beta1.Spec{SetRefs: []string{spreadS1}},
		}
		h.CreateFunc(context.TODO(), event.CreateEvent{Object: profile}, q)
		Expect(drain(q)).To(ConsistOf(
			reconcile.Request{NamespacedName: client.ObjectKey{Namespace: profile.Namespace, Name: spreadS1}}))
	})
})

var _ = Describe("Set Spread policy: reacting to (Cluster)Set status changes", func() {
	var (
		queue      workqueue.TypedRateLimitingInterface[reconcile.Request]
		requeueAll func(ctx context.Context, set client.Object) []reconcile.Request
		allCalls   int
	)

	allConsumers := []reconcile.Request{
		{NamespacedName: client.ObjectKey{Name: spreadP1}},
		{NamespacedName: client.ObjectKey{Name: spreadP2}},
		{NamespacedName: client.ObjectKey{Name: spreadP3}},
	}

	BeforeEach(func() {
		queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
		allCalls = 0
		requeueAll = func(_ context.Context, _ client.Object) []reconcile.Request {
			allCalls++
			return allConsumers
		}
	})

	AfterEach(func() {
		queue.ShutDown()
	})

	drain := func() []reconcile.Request {
		requests := make([]reconcile.Request, 0)
		for queue.Len() > 0 {
			item, _ := queue.Get()
			requests = append(requests, item)
			queue.Done(item)
		}
		return requests
	}

	clusterSetWith := func(assignments ...libsveltosv1beta1.ConsumerAssignment) *libsveltosv1beta1.ClusterSet {
		return &libsveltosv1beta1.ClusterSet{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Status:     libsveltosv1beta1.Status{ConsumerAssignments: assignments},
		}
	}

	update := func(oldSet, newSet client.Object) {
		h := controllers.ConsumersSetEventHandler(requeueAll)
		h.UpdateFunc(context.TODO(), event.UpdateEvent{ObjectOld: oldSet, ObjectNew: newSet}, queue)
	}

	It("requeues only the new consumer when an entry is added", func() {
		oldSet := clusterSetWith(spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)),
			spreadTestEntry(spreadP2, spreadTestCluster(spreadC2)))
		newSet := clusterSetWith(spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)),
			spreadTestEntry(spreadP2, spreadTestCluster(spreadC2)),
			spreadTestEntry(spreadP3, spreadTestCluster(spreadC3)))

		update(oldSet, newSet)
		Expect(drain()).To(ConsistOf(reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadP3}}))
		Expect(allCalls).To(Equal(0))
	})

	It("requeues only the consumers whose clusters changed", func() {
		oldSet := clusterSetWith(spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)),
			spreadTestEntry(spreadP2, spreadTestCluster(spreadC2)),
			spreadTestEntry(spreadP3, spreadTestCluster(spreadC3)))
		newSet := clusterSetWith(spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)),
			spreadTestEntry(spreadP2, spreadTestCluster(spreadC1)),
			spreadTestEntry(spreadP3))

		update(oldSet, newSet)
		Expect(drain()).To(ConsistOf(
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadP2}},
			reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadP3}}))
	})

	It("requeues the consumer whose entry was removed", func() {
		oldSet := clusterSetWith(spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)),
			spreadTestEntry(spreadP2, spreadTestCluster(spreadC2)))
		newSet := clusterSetWith(spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)))

		update(oldSet, newSet)
		Expect(drain()).To(ConsistOf(reconcile.Request{NamespacedName: client.ObjectKey{Name: spreadP2}}))
	})

	It("requeues nothing when the assignments did not change", func() {
		oldSet := clusterSetWith(spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)))
		newSet := clusterSetWith(spreadTestEntry(spreadP1, spreadTestCluster(spreadC1)))
		newSet.Status.MatchingClusterRefs = []corev1.ObjectReference{spreadTestCluster(spreadC1)}

		update(oldSet, newSet)
		Expect(drain()).To(BeEmpty())
		Expect(allCalls).To(Equal(0))
	})

	It("requeues all the consumers when the clusters selected with Pack change", func() {
		oldSet := clusterSetWith()
		newSet := clusterSetWith()
		newSet.Status.SelectedClusterRefs = []corev1.ObjectReference{spreadTestCluster(spreadC1)}

		update(oldSet, newSet)
		Expect(drain()).To(ConsistOf(allConsumers))
		Expect(allCalls).To(Equal(1))
	})

	It("requeues all the consumers when the (Cluster)Set is deleted", func() {
		h := controllers.ConsumersSetEventHandler(requeueAll)
		h.DeleteFunc(context.TODO(), event.DeleteEvent{Object: clusterSetWith()}, queue)
		Expect(drain()).To(ConsistOf(allConsumers))
	})

	It("requeues the Profile in its namespace when a Set entry changes", func() {
		oldSet := &libsveltosv1beta1.Set{ObjectMeta: metav1.ObjectMeta{Namespace: spreadTenant, Name: randomString()}}
		newSet := oldSet.DeepCopy()
		newSet.Status.ConsumerAssignments = []libsveltosv1beta1.ConsumerAssignment{{
			Kind: configv1beta1.ProfileKind, Namespace: spreadTenant, Name: spreadProf,
			ClusterRefs: []corev1.ObjectReference{spreadTestCluster(spreadC1)},
		}}

		update(oldSet, newSet)
		Expect(drain()).To(ConsistOf(reconcile.Request{NamespacedName: client.ObjectKey{Namespace: spreadTenant, Name: spreadProf}}))
	})
})
