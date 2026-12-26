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
	"reflect"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// consumerSetRefs returns the names of the (Cluster)Sets referenced by a ClusterProfile or a Profile
func consumerSetRefs(consumer client.Object) []string {
	switch o := consumer.(type) {
	case *configv1beta1.ClusterProfile:
		return o.Spec.SetRefs
	case *configv1beta1.Profile:
		return o.Spec.SetRefs
	}

	return nil
}

// setsAffectedByConsumerUpdate returns the names of the (Cluster)Sets that must be reconciled when
// a consumer is updated: both the previous and the current ones when the references changed (a
// removed reference must release the assignment), or the current ones when the consumer starts being
// deleted (the assignment must be released). Any other update is ignored.
func setsAffectedByConsumerUpdate(oldConsumer, newConsumer client.Object) []string {
	oldRefs := consumerSetRefs(oldConsumer)
	newRefs := consumerSetRefs(newConsumer)

	startedDeleting := oldConsumer.GetDeletionTimestamp().IsZero() && !newConsumer.GetDeletionTimestamp().IsZero()
	if !startedDeleting && slices.Equal(oldRefs, newRefs) {
		return nil
	}

	affected := slices.Clone(newRefs)
	for i := range oldRefs {
		if !slices.Contains(affected, oldRefs[i]) {
			affected = append(affected, oldRefs[i])
		}
	}

	return affected
}

// consumerEventHandler enqueues the (Cluster)Sets referenced by a ClusterProfile/Profile when the
// consumer is created, deleted, starts being deleted, or changes the (Cluster)Sets it references.
// A ClusterSet is cluster scoped, a Set lives in the namespace of the Profile referencing it.
func consumerEventHandler(namespaced bool) handler.Funcs {
	enqueue := func(q workqueue.TypedRateLimitingInterface[reconcile.Request],
		consumer client.Object, setNames []string) {

		for i := range setNames {
			request := reconcile.Request{}
			request.Name = setNames[i]
			if namespaced {
				request.Namespace = consumer.GetNamespace()
			}
			q.Add(request)
		}
	}

	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent,
			q workqueue.TypedRateLimitingInterface[reconcile.Request]) {

			enqueue(q, e.Object, consumerSetRefs(e.Object))
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent,
			q workqueue.TypedRateLimitingInterface[reconcile.Request]) {

			enqueue(q, e.ObjectNew, setsAffectedByConsumerUpdate(e.ObjectOld, e.ObjectNew))
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent,
			q workqueue.TypedRateLimitingInterface[reconcile.Request]) {

			enqueue(q, e.Object, consumerSetRefs(e.Object))
		},
	}
}

// getSetStatus returns the status of a ClusterSet or a Set
func getSetStatus(set client.Object) *libsveltosv1beta1.Status {
	switch o := set.(type) {
	case *libsveltosv1beta1.ClusterSet:
		return &o.Status
	case *libsveltosv1beta1.Set:
		return &o.Status
	}

	return nil
}

// changedAssignmentConsumers returns the consumers whose entry was added, removed or modified
func changedAssignmentConsumers(oldAssignments, newAssignments []libsveltosv1beta1.ConsumerAssignment) []consumerKey {
	keyOf := func(entry *libsveltosv1beta1.ConsumerAssignment) consumerKey {
		return consumerKey{kind: entry.Kind, namespace: entry.Namespace, name: entry.Name}
	}

	previous := make(map[consumerKey][]corev1.ObjectReference, len(oldAssignments))
	for i := range oldAssignments {
		previous[keyOf(&oldAssignments[i])] = oldAssignments[i].ClusterRefs
	}

	changed := make([]consumerKey, 0)
	for i := range newAssignments {
		key := keyOf(&newAssignments[i])
		oldRefs, found := previous[key]
		if !found || !slices.Equal(oldRefs, newAssignments[i].ClusterRefs) {
			changed = append(changed, key)
		}
		delete(previous, key)
	}

	// Entries still in previous are gone from the (Cluster)Set
	for key := range previous {
		changed = append(changed, key)
	}

	return changed
}

// consumersSetEventHandler is the handler used by the ClusterProfile and Profile reconcilers
// to react to (Cluster)Set status changes. requeueAll returns the requests for all the
// consumers of a (Cluster)Set.
// When the clusters selected with the Pack policy change, all consumers are reconciled, as they all
// share the same selection. When assignments change (Spread policy), only the consumers whose entry
// was added, removed or modified are reconciled: with many consumers on a Set, reconciling all of them
// each time one consumer is assigned would be quadratic.
func consumersSetEventHandler(
	requeueAll func(ctx context.Context, set client.Object) []reconcile.Request) handler.Funcs {

	return handler.Funcs{
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent,
			q workqueue.TypedRateLimitingInterface[reconcile.Request]) {

			oldStatus := getSetStatus(e.ObjectOld)
			newStatus := getSetStatus(e.ObjectNew)
			if oldStatus == nil || newStatus == nil {
				return
			}

			if !reflect.DeepEqual(oldStatus.SelectedClusterRefs, newStatus.SelectedClusterRefs) {
				for _, request := range requeueAll(ctx, e.ObjectNew) {
					q.Add(request)
				}
			}

			changed := changedAssignmentConsumers(oldStatus.ConsumerAssignments, newStatus.ConsumerAssignments)
			for i := range changed {
				request := reconcile.Request{}
				request.Namespace = changed[i].namespace
				request.Name = changed[i].name
				q.Add(request)
			}
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent,
			q workqueue.TypedRateLimitingInterface[reconcile.Request]) {

			for _, request := range requeueAll(ctx, e.Object) {
				q.Add(request)
			}
		},
	}
}
