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
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/go-logr/logr"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	helmChartItemKind = "HelmChart"

	messageItemsUnknown = "what changed is not known: the feature was deployed by a version that did not record " +
		"the resources it depends on. It will be known after the feature is deployed again"

	messageNoItems = "the change is not in a referenced resource: it is in the profile settings (for instance " +
		"syncMode, tier, patches, drift exclusions), in content fetched from a remote URL, or in other " +
		"settings of the feature"
)

// referenceKey identifies a referenced resource. Flat and comparable, so it can be used as a map key.
type referenceKey struct {
	source    configv1beta1.ReferenceSource
	kind      string
	namespace string
	name      string
}

func getReferenceKey(reference *configv1beta1.ReferenceHash) referenceKey {
	return referenceKey{
		source: reference.Source, kind: reference.Kind, namespace: reference.Namespace, name: reference.Name,
	}
}

// setPendingItems sets Items (and Message, when Items cannot tell the whole story) of pendingFeature:
// what exactly changed in the feature configuration since it was last deployed.
// featureSummary is what was recorded when the feature was last deployed (nil if it never was).
// currentReferences are the resources the current feature configuration depends on.
func setPendingItems(ctx context.Context, pendingFeature *configv1beta1.PendingFeature,
	clusterSummary *configv1beta1.ClusterSummary, featureSummary *configv1beta1.FeatureSummary,
	currentReferences []configv1beta1.ReferenceHash, logger logr.Logger) {

	var items []configv1beta1.PendingItem
	message := ""
	if pendingFeature.FeatureID == libsveltosv1beta1.FeatureHelm {
		items, message = getHelmPendingItems(ctx, clusterSummary, logger)
	} else {
		items, message = getReferencePendingItems(featureSummary, currentReferences)
	}

	sortPendingItems(items)
	if len(items) > configv1beta1.MaxPendingItems {
		items = items[:configv1beta1.MaxPendingItems]
		pendingFeature.ItemsTruncated = true
	}

	pendingFeature.Items = items
	if message != "" {
		pendingFeature.Message = &message
	}
}

// getReferencePendingItems returns what changed comparing the resources the feature depended on when it
// was last deployed (recorded in featureSummary) with the ones it depends on now.
// Returns a message when the items do not explain the change.
func getReferencePendingItems(featureSummary *configv1beta1.FeatureSummary,
	currentReferences []configv1beta1.ReferenceHash) (items []configv1beta1.PendingItem, message string) {

	// A feature never successfully deployed has no recorded hash and depended on nothing
	var deployedReferences []configv1beta1.ReferenceHash
	if featureSummary != nil && len(featureSummary.Hash) != 0 {
		if !featureSummary.ReferencesRecorded {
			return nil, messageItemsUnknown
		}
		deployedReferences = featureSummary.ReferenceHashes
	}

	items = diffReferences(deployedReferences, currentReferences)
	if len(items) == 0 {
		return nil, messageNoItems
	}

	return items, ""
}

// diffReferences returns the resources that were added, removed or changed.
func diffReferences(deployed, current []configv1beta1.ReferenceHash) []configv1beta1.PendingItem {
	deployedHashes := make(map[referenceKey]string, len(deployed))
	for i := range deployed {
		deployedHashes[getReferenceKey(&deployed[i])] = deployed[i].Hash
	}

	var items []configv1beta1.PendingItem
	currentKeys := make(map[referenceKey]bool, len(current))
	for i := range current {
		key := getReferenceKey(&current[i])
		currentKeys[key] = true

		deployedHash, wasDeployed := deployedHashes[key]
		switch {
		case !wasDeployed:
			items = append(items, newReferencePendingItem(&current[i], configv1beta1.PendingChangeAdded))
		case deployedHash != current[i].Hash:
			items = append(items, newReferencePendingItem(&current[i], configv1beta1.PendingChangeChanged))
		}
	}

	for i := range deployed {
		if !currentKeys[getReferenceKey(&deployed[i])] {
			items = append(items, newReferencePendingItem(&deployed[i], configv1beta1.PendingChangeRemoved))
		}
	}

	return items
}

func newReferencePendingItem(reference *configv1beta1.ReferenceHash,
	change configv1beta1.PendingChange) configv1beta1.PendingItem {

	item := configv1beta1.PendingItem{
		Kind:      reference.Kind,
		Namespace: reference.Namespace,
		Name:      reference.Name,
		Change:    change,
	}
	if reference.Source == configv1beta1.ReferenceSourceTemplateResourceRef {
		item.Detail = "referenced in templateResourceRefs"
	}

	return item
}

// getHelmPendingItems returns what changed comparing each helm chart in the ClusterSummary spec with
// what is recorded in Status.HelmReleaseSummaries when the chart was last deployed.
// Returns a message when the items do not explain the change.
func getHelmPendingItems(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) (items []configv1beta1.PendingItem, message string) {

	clusterObjects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return nil, fmt.Sprintf("failed to evaluate what changed: %v", err)
	}
	mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		return nil, fmt.Sprintf("failed to evaluate what changed: %v", err)
	}
	dCtx := &deploymentContext{clusterSummary: clusterSummary, clusterObjects: clusterObjects, mgmtResources: mgmtResources}

	requestedReleases := make(map[string]bool)
	for i := range clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		chart, err := getInstantiatedChartIdentity(ctx, dCtx, &clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i], logger)
		if err != nil {
			return nil, fmt.Sprintf("failed to evaluate what changed: %v", err)
		}
		requestedReleases[getReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)] = true

		item, err := getHelmChartPendingItem(ctx, dCtx, chart, logger)
		if err != nil {
			return nil, fmt.Sprintf("failed to evaluate what changed: %v", err)
		}
		if item != nil {
			items = append(items, *item)
		}
	}

	// A release the ClusterSummary manages but does not request anymore is removed on next deployment
	for i := range clusterSummary.Status.HelmReleaseSummaries {
		summary := &clusterSummary.Status.HelmReleaseSummaries[i]
		if summary.Status == configv1beta1.HelmChartStatusManaging &&
			!requestedReleases[getReleaseKey(summary.ReleaseNamespace, summary.ReleaseName)] {

			items = append(items, configv1beta1.PendingItem{
				Kind: helmChartItemKind, Namespace: summary.ReleaseNamespace, Name: summary.ReleaseName,
				Change: configv1beta1.PendingChangeRemoved,
			})
		}
	}

	if len(items) == 0 {
		return nil, messageNoItems
	}

	return items, ""
}

func getReleaseKey(releaseNamespace, releaseName string) string {
	return fmt.Sprintf("%s/%s", releaseNamespace, releaseName)
}

// getHelmChartPendingItem returns what changed for chart (whose identity is already instantiated).
// Returns nil if nothing that can be attributed to the chart changed.
func getHelmChartPendingItem(ctx context.Context, dCtx *deploymentContext, chart *configv1beta1.HelmChart,
	logger logr.Logger) (*configv1beta1.PendingItem, error) {

	item := &configv1beta1.PendingItem{
		Kind: helmChartItemKind, Namespace: chart.ReleaseNamespace, Name: chart.ReleaseName,
	}

	// An entry is created before the chart is deployed. Hashes and version are only recorded once it is.
	summary := getHelmChartSummary(chart, dCtx.clusterSummary)
	if summary == nil || (len(summary.ValuesHash) == 0 && summary.ChartVersion == "") {
		item.Change = configv1beta1.PendingChangeAdded
		if summary != nil && summary.Status == configv1beta1.HelmChartStatusConflict {
			item.Detail = summary.ConflictMessage
		}
		return item, nil
	}

	details, err := getHelmChartChanges(ctx, dCtx, chart, summary, logger)
	if err != nil {
		return nil, err
	}
	if len(details) == 0 {
		return nil, nil
	}

	item.Change = configv1beta1.PendingChangeChanged
	item.Detail = strings.Join(details, "; ")
	return item, nil
}

// getHelmChartChanges compares chart with what was recorded in summary when it was last deployed.
func getHelmChartChanges(ctx context.Context, dCtx *deploymentContext, chart *configv1beta1.HelmChart,
	summary *configv1beta1.HelmChartSummary, logger logr.Logger) ([]string, error) {

	var changes []string

	// Chart identity is not recorded for charts coming from a Flux source
	if !isReferencingFluxSource(chart) {
		if summary.ChartName != "" && summary.ChartName != chart.ChartName {
			changes = append(changes, fmt.Sprintf("chart: %s -> %s", summary.ChartName, chart.ChartName))
		}
		if isChartVersionDifferent(summary.ChartVersion, chart.ChartVersion) {
			changes = append(changes, fmt.Sprintf("version: %s -> %s", summary.ChartVersion, chart.ChartVersion))
		}
		if summary.RepoURL != "" && summary.RepoURL != chart.RepositoryURL {
			changes = append(changes, "repository changed")
		}
	}

	valuesHash, err := getHelmChartValuesHash(ctx, getManagementClusterClient(), chart, dCtx.clusterSummary,
		dCtx.mgmtResources, logger)
	if err != nil {
		return nil, err
	}
	if len(summary.ValuesHash) != 0 && !bytes.Equal(summary.ValuesHash, valuesHash) {
		changes = append(changes, "values changed")
	}

	patchesHash, err := getHelmChartPatchesHash(ctx, dCtx.clusterSummary, dCtx.mgmtResources, logger)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(summary.PatchesHash, patchesHash) {
		changes = append(changes, "patches changed")
	}

	return changes, nil
}

// isChartVersionDifferent returns true if the version requested is known to differ from the one deployed.
// The version requested can be a constraint (for instance ">=1.2.0") or empty (latest): in such case the
// versions cannot be compared and this returns false.
func isChartVersionDifferent(deployedVersion, requestedVersion string) bool {
	deployed, err := semver.NewVersion(deployedVersion)
	if err != nil {
		return false
	}
	requested, err := semver.NewVersion(requestedVersion)
	if err != nil {
		return false
	}

	return !deployed.Equal(requested)
}

// sortPendingItems sorts items so the result does not depend on the order resources were collected in.
// This keeps the status stable when nothing changed.
func sortPendingItems(items []configv1beta1.PendingItem) {
	sort.Slice(items, func(i, j int) bool {
		a, b := &items[i], &items[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
}
