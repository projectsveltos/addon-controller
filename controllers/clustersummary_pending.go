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
	"errors"
	"reflect"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

// updatePendingFeatures sets ClusterSummary Status.PendingFeatures: the features whose desired
// configuration differs from what was last deployed.
// It is meant to be called when reconciliation is suspended (for instance cluster is paused).
// Nothing is deployed: for each feature it only does what deployFeature does before deciding whether
// to redeploy, which is comparing the hash of the desired configuration (computed from objects in the
// management cluster only) with the hash stored when the feature was last deployed.
func (r *ClusterSummaryReconciler) updatePendingFeatures(ctx context.Context,
	clusterSummaryScope *scope.ClusterSummaryScope, logger logr.Logger) {

	clusterSummary := clusterSummaryScope.ClusterSummary

	// A ClusterSummary in DryRun mode never deploys anything, so there is nothing pending
	if clusterSummaryScope.IsDryRunSync() {
		clusterSummary.Status.PendingFeatures = nil
		return
	}

	var pendingFeatures []configv1beta1.PendingFeature
	for _, featureID := range featureIDs {
		f := getHandlersForFeature(featureID)
		pendingFeature := r.getPendingFeature(ctx, clusterSummary, f, logger)
		if pendingFeature != nil {
			pendingFeatures = append(pendingFeatures, *pendingFeature)
		}
	}

	clusterSummary.Status.PendingFeatures = pendingFeatures
}

// getPendingFeature returns a PendingFeature if feature has changes not deployed yet, nil otherwise.
func (r *ClusterSummaryReconciler) getPendingFeature(ctx context.Context,
	clusterSummary *configv1beta1.ClusterSummary, f feature, logger logr.Logger,
) *configv1beta1.PendingFeature {

	configured := isFeatureConfigured(clusterSummary, f.id)
	featureSummary := getFeatureSummaryForFeatureID(clusterSummary, f.id)

	// Same condition deployFeature is called under: feature is not configured and was never deployed.
	if !configured && featureSummary == nil {
		return nil
	}

	currentHash, currentReferences, err := f.currentConfiguration(ctx, r.Client, clusterSummary, logger)
	if err != nil {
		// Same errors deployFeature tolerates. Any other error means hash cannot be trusted.
		var nrErr *configv1beta1.NonRetriableError
		if !errors.As(err, &nrErr) && !apierrors.IsNotFound(err) {
			logger.V(logs.LogInfo).Info("failed to evaluate pending changes", "feature", string(f.id), "error", err.Error())
			message := err.Error()
			return &configv1beta1.PendingFeature{
				FeatureID: f.id,
				Reason:    configv1beta1.PendingReasonEvaluationFailed,
				Message:   &message,
			}
		}
	}

	reason := getPendingReason(configured, featureSummary, currentHash)
	if reason == "" {
		return nil
	}

	pendingFeature := &configv1beta1.PendingFeature{FeatureID: f.id, Reason: reason}
	setPendingItems(ctx, pendingFeature, clusterSummary, featureSummary, currentReferences, logger)
	return pendingFeature
}

// getPendingReason returns why a feature has changes not deployed yet. Returns an empty reason if it has none.
func getPendingReason(configured bool, featureSummary *configv1beta1.FeatureSummary,
	currentHash []byte) configv1beta1.PendingFeatureReason {

	// Feature never successfully deployed (no hash is stored for a feature that failed before
	// computing its hash)
	if configured && (featureSummary == nil || len(featureSummary.Hash) == 0) {
		return configv1beta1.PendingReasonNotDeployed
	}

	if reflect.DeepEqual(featureSummary.Hash, currentHash) {
		return ""
	}

	if !configured {
		return configv1beta1.PendingReasonPendingRemoval
	}

	return configv1beta1.PendingReasonConfigurationChanged
}

// isFeatureConfigured returns true if ClusterSummary Spec has any configuration for the feature.
// Same check done before deploying a feature.
func isFeatureConfigured(clusterSummary *configv1beta1.ClusterSummary, featureID libsveltosv1beta1.FeatureID) bool {
	switch featureID {
	case libsveltosv1beta1.FeatureResources:
		return clusterSummary.Spec.ClusterProfileSpec.PolicyRefs != nil
	case libsveltosv1beta1.FeatureHelm:
		return clusterSummary.Spec.ClusterProfileSpec.HelmCharts != nil
	case libsveltosv1beta1.FeatureKustomize:
		return clusterSummary.Spec.ClusterProfileSpec.KustomizationRefs != nil
	}

	return false
}
