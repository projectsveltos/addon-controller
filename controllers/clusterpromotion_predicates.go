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
	"reflect"

	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// ClusterSummaryDeploymentChangedPredicate lets ClusterPromotionReconciler react to the ClusterSummaries created for
// the ClusterProfiles of a ClusterPromotion. A stage is done once its clusters are deployed: without this, the
// ClusterPromotion would notice it only the next time its periodic requeue fires.
// Only changes which can alter that answer trigger a reconciliation: a ClusterSummary is created or deleted, the
// state of one of its features changes, or it reports it handled a new request. Other status updates (timestamps, hashes of resources) do not.
// A change of the spec does not trigger a reconciliation: the status of the ClusterSummary still describes what was
// deployed before the change, until the ClusterSummary has been reconciled. A ClusterPromotion which updates the
// ClusterProfile of a stage (to add the PostDelayHealthChecks) would otherwise read that stale status, consider the
// stage deployed and advance before the new checks run.
type ClusterSummaryDeploymentChangedPredicate struct {
	predicate.Funcs
}

// clusterSummaryFeatureState is what ClusterPromotionReconciler needs to know about a feature of a ClusterSummary
type clusterSummaryFeatureState struct {
	featureID      libsveltosv1beta1.FeatureID
	status         libsveltosv1beta1.FeatureStatus
	failureMessage string
}

func getFeatureStates(clusterSummary *configv1beta1.ClusterSummary) []clusterSummaryFeatureState {
	states := make([]clusterSummaryFeatureState, len(clusterSummary.Status.FeatureSummaries))
	for i := range clusterSummary.Status.FeatureSummaries {
		feature := &clusterSummary.Status.FeatureSummaries[i]
		states[i] = clusterSummaryFeatureState{featureID: feature.FeatureID, status: feature.Status}
		if feature.FailureMessage != nil {
			states[i].failureMessage = *feature.FailureMessage
		}
	}

	return states
}

// Create implements default CreateEvent filter: a new ClusterSummary is a new cluster for a stage
func (ClusterSummaryDeploymentChangedPredicate) Create(e event.CreateEvent) bool {
	_, ok := e.Object.(*configv1beta1.ClusterSummary)
	return ok
}

// Delete implements default DeleteEvent filter: a cluster is not part of the stage anymore
func (ClusterSummaryDeploymentChangedPredicate) Delete(e event.DeleteEvent) bool {
	_, ok := e.Object.(*configv1beta1.ClusterSummary)
	return ok
}

// Update implements default UpdateEvent filter: reconcile when the state of a feature changed, or the ClusterSummary
// reports it handled a new request (the configuration is deployed, even if no feature changed state)
func (ClusterSummaryDeploymentChangedPredicate) Update(e event.UpdateEvent) bool {
	oldClusterSummary, oldOk := e.ObjectOld.(*configv1beta1.ClusterSummary)
	newClusterSummary, newOk := e.ObjectNew.(*configv1beta1.ClusterSummary)
	if !oldOk || !newOk {
		return false
	}

	if oldClusterSummary.Status.LastHandledRequest != newClusterSummary.Status.LastHandledRequest {
		return true
	}

	return !reflect.DeepEqual(getFeatureStates(oldClusterSummary), getFeatureStates(newClusterSummary))
}

// Generic implements default GenericEvent filter
func (ClusterSummaryDeploymentChangedPredicate) Generic(event.GenericEvent) bool {
	return false
}
