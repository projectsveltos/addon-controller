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

package controllers

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

const (
	// assignmentPendingRequeueAfter is a safety net. A consumer waiting for its (Cluster)Set to
	// assign clusters is woken up by the (Cluster)Set status change; this requeue only matters if
	// that event is missed.
	assignmentPendingRequeueAfter = 5 * time.Second

	// assignmentPendingInfoThreshold is the number of consecutive times a consumer is found
	// waiting for an assignment before the wait is logged at info level (it is debug before).
	assignmentPendingInfoThreshold = 6
)

// errAssignmentPending is returned when a (Cluster)Set with the Spread policy has not
// processed a consumer yet. It is an expected waiting state, not a failure.
var (
	errAssignmentPending = errors.New("(Cluster)Set has not assigned clusters yet")
)

// setConsumer identifies a ClusterProfile or a Profile referencing a (Cluster)Set
type setConsumer struct {
	kind              string
	namespace         string
	name              string
	creationTimestamp metav1.Time
}

// clusterLoad is, for each cluster, the number of consumers currently assigned to it.
type clusterLoad map[corev1.ObjectReference]int

// consumerKey is the identity of a consumer in Status.ConsumerAssignments
type consumerKey struct {
	kind      string
	namespace string
	name      string
}

func (c *setConsumer) key() consumerKey {
	return consumerKey{kind: c.kind, namespace: c.namespace, name: c.name}
}

// selectClustersSpread assigns clusters to every consumer of the (Cluster)Set. It is the only
// writer of Status.ConsumerAssignments: reconciles of one (Cluster)Set are serialized, so the load
// per cluster is always recomputed from the current status and no other state is needed.
func selectClustersSpread(ctx context.Context, c client.Client, setScope *scope.SetScope,
	healthyMatchingClusters []corev1.ObjectReference) error {

	consumers, err := listSetConsumers(ctx, c, setScope)
	if err != nil {
		return err
	}

	status := setScope.GetStatus()
	maxReplicas := setScope.GetSpec().MaxReplicas

	status.SelectedClusterRefs = nil
	status.ConsumerAssignments = assignClusters(consumers, status.ConsumerAssignments,
		healthyMatchingClusters, maxReplicas)

	return nil
}

// listSetConsumers returns the ClusterProfiles (for a ClusterSet) or the Profiles in the Set namespace
// (for a Set) referencing the (Cluster)Set, skipping the ones being deleted.
// Consumers are sorted by creation time, then name, so the outcome is deterministic.
func listSetConsumers(ctx context.Context, c client.Client, setScope *scope.SetScope) ([]setConsumer, error) {
	setName := setScope.Set.GetName()
	consumers := make([]setConsumer, 0)

	if setScope.GetKind() == libsveltosv1beta1.ClusterSetKind {
		clusterProfiles := &configv1beta1.ClusterProfileList{}
		if err := c.List(ctx, clusterProfiles); err != nil {
			return nil, err
		}
		for i := range clusterProfiles.Items {
			cp := &clusterProfiles.Items[i]
			if cp.DeletionTimestamp.IsZero() && slices.Contains(cp.Spec.SetRefs, setName) {
				consumers = append(consumers, setConsumer{kind: configv1beta1.ClusterProfileKind,
					name: cp.Name, creationTimestamp: cp.CreationTimestamp})
			}
		}
	} else {
		profiles := &configv1beta1.ProfileList{}
		if err := c.List(ctx, profiles, client.InNamespace(setScope.Set.GetNamespace())); err != nil {
			return nil, err
		}
		for i := range profiles.Items {
			p := &profiles.Items[i]
			if p.DeletionTimestamp.IsZero() && slices.Contains(p.Spec.SetRefs, setName) {
				consumers = append(consumers, setConsumer{kind: configv1beta1.ProfileKind,
					namespace: p.Namespace, name: p.Name, creationTimestamp: p.CreationTimestamp})
			}
		}
	}

	sort.Slice(consumers, func(i, j int) bool {
		if !consumers[i].creationTimestamp.Equal(&consumers[j].creationTimestamp) {
			return consumers[i].creationTimestamp.Before(&consumers[j].creationTimestamp)
		}
		return consumers[i].name < consumers[j].name
	})

	return consumers, nil
}

// assignClusters returns the new assignments: one entry per consumer, in the order of consumers.
// A consumer keeps the clusters it already has as long as they are in the healthy pool. Clusters are
// dropped only when the consumer has more than maxReplicas of them, and added (least loaded first)
// when it has fewer. Consumers no longer in the list lose their entry, releasing their load.
func assignClusters(consumers []setConsumer, current []libsveltosv1beta1.ConsumerAssignment,
	pool []corev1.ObjectReference, maxReplicas int) []libsveltosv1beta1.ConsumerAssignment {

	previous := make(map[consumerKey][]corev1.ObjectReference, len(current))
	for i := range current {
		key := consumerKey{kind: current[i].Kind, namespace: current[i].Namespace, name: current[i].Name}
		previous[key] = current[i].ClusterRefs
	}

	// Load must be known before dropping or adding anything: first keep what is still healthy
	load := make(clusterLoad)
	assigned := make([][]corev1.ObjectReference, len(consumers))
	for i := range consumers {
		assigned[i] = keepHealthyClusters(previous[consumers[i].key()], pool)
		for j := range assigned[i] {
			load[assigned[i][j]]++
		}
	}

	for i := range consumers {
		assigned[i] = dropSurplusClusters(assigned[i], load, maxReplicas)
	}

	for i := range consumers {
		assigned[i] = addLeastLoadedClusters(assigned[i], pool, load, maxReplicas, i)
	}

	assignments := make([]libsveltosv1beta1.ConsumerAssignment, len(consumers))
	for i := range consumers {
		assignments[i] = libsveltosv1beta1.ConsumerAssignment{
			Kind:        consumers[i].kind,
			Namespace:   consumers[i].namespace,
			Name:        consumers[i].name,
			ClusterRefs: assigned[i],
		}
	}

	return assignments
}

// keepHealthyClusters returns the clusters (without duplicates) that are still in the pool
func keepHealthyClusters(clusters, pool []corev1.ObjectReference) []corev1.ObjectReference {
	var kept []corev1.ObjectReference
	for i := range clusters {
		if slices.Contains(pool, clusters[i]) && !slices.Contains(kept, clusters[i]) {
			kept = append(kept, clusters[i])
		}
	}
	return kept
}

// dropSurplusClusters removes clusters until at most maxReplicas are left. The most loaded cluster
// goes first; on a tie the one assigned last.
func dropSurplusClusters(clusters []corev1.ObjectReference, load clusterLoad,
	maxReplicas int) []corev1.ObjectReference {

	for len(clusters) > maxReplicas {
		victim := 0
		for i := range clusters {
			if load[clusters[i]] >= load[clusters[victim]] {
				victim = i
			}
		}
		load[clusters[victim]]--
		clusters = slices.Delete(clusters, victim, victim+1)
	}

	if len(clusters) == 0 {
		return nil
	}
	return clusters
}

// addLeastLoadedClusters adds clusters from the pool, least loaded first, until the consumer has
// maxReplicas clusters or the pool has nothing left. Clusters with the same load are sorted by name
// and the consumer takes the one at its own position (modulo the number of tied clusters), so
// consecutive consumers do not all pile onto the lowest named cluster.
func addLeastLoadedClusters(clusters, pool []corev1.ObjectReference, load clusterLoad,
	maxReplicas, consumerPosition int) []corev1.ObjectReference {

	candidates := make([]corev1.ObjectReference, 0, len(pool))
	for i := range pool {
		if !slices.Contains(clusters, pool[i]) {
			candidates = append(candidates, pool[i])
		}
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return clusterSortKey(&candidates[i]) < clusterSortKey(&candidates[j])
	})

	for len(clusters) < maxReplicas && len(candidates) > 0 {
		tied := leastLoadedClusters(candidates, load)
		chosen := tied[consumerPosition%len(tied)]

		clusters = append(clusters, candidates[chosen])
		load[candidates[chosen]]++
		candidates = slices.Delete(candidates, chosen, chosen+1)
	}

	return clusters
}

// leastLoadedClusters returns the indexes, in the order of candidates, of the candidates with the lowest load
func leastLoadedClusters(candidates []corev1.ObjectReference, load clusterLoad) []int {
	var tied []int
	for i := range candidates {
		switch {
		case len(tied) == 0 || load[candidates[i]] < load[candidates[tied[0]]]:
			tied = []int{i}
		case load[candidates[i]] == load[candidates[tied[0]]]:
			tied = append(tied, i)
		}
	}

	return tied
}

func clusterSortKey(cluster *corev1.ObjectReference) string {
	return fmt.Sprintf("%s/%s/%s", cluster.Kind, cluster.Namespace, cluster.Name)
}

// getAssignedClusters returns the clusters the (Cluster)Set selected for the consumer.
// With the Pack policy all consumers get the same clusters. With the Spread policy
// each consumer has its own entry: no entry means the (Cluster)Set has not processed
// the consumer yet (errAssignmentPending); an entry without clusters means it did, and
// nothing is available.
func getAssignedClusters(spec *libsveltosv1beta1.Spec, status *libsveltosv1beta1.Status,
	kind, namespace, name string) ([]corev1.ObjectReference, error) {

	if spec.SelectionPolicy != libsveltosv1beta1.SelectionPolicySpread {
		return status.SelectedClusterRefs, nil
	}

	for i := range status.ConsumerAssignments {
		entry := &status.ConsumerAssignments[i]
		if entry.Kind == kind && entry.Namespace == namespace && entry.Name == name {
			return entry.ClusterRefs, nil
		}
	}

	return nil, errAssignmentPending
}

// assignmentWaits counts, for each consumer, how many times in a row it has been found waiting
// for an assignment. The zero value is ready to use.
type assignmentWaits struct {
	mux    sync.Mutex
	counts map[consumerKey]int
}

// recordWait registers one more wait for the consumer and returns the number of consecutive waits
func (a *assignmentWaits) recordWait(kind, namespace, name string) int {
	a.mux.Lock()
	defer a.mux.Unlock()

	if a.counts == nil {
		a.counts = make(map[consumerKey]int)
	}
	key := consumerKey{kind: kind, namespace: namespace, name: name}
	a.counts[key]++
	return a.counts[key]
}

func (a *assignmentWaits) reset(kind, namespace, name string) {
	a.mux.Lock()
	defer a.mux.Unlock()

	delete(a.counts, consumerKey{kind: kind, namespace: namespace, name: name})
}

// logAssignmentPending logs that the consumer is waiting. It is an expected state, so it is logged at
// debug level unless the wait lasts, in which case a stuck consumer becomes visible at info level.
func logAssignmentPending(waits int, err error, logger logr.Logger) {
	if waits >= assignmentPendingInfoThreshold {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("still waiting for clusters to be assigned (%d times): %s", waits, err))
		return
	}
	logger.V(logs.LogDebug).Info(fmt.Sprintf("waiting for clusters to be assigned: %s", err))
}
