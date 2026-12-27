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
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

// maxInitWorkers is the upper bound on the number of ClusterSummary instances processed
// concurrently by the init container. Every worker issues several calls to the management
// cluster API server and the client is rate limited (kube-api-qps), so more workers than this
// would mostly end up waiting on the rate limiter.
const (
	maxInitWorkers = 10
)

// Initialization refreshes the Helm hashes stored in the ClusterSummary instances. version is the Sveltos
// version of the addon-controller.
func Initialization(ctx context.Context, config *rest.Config,
	scheme *runtime.Scheme, shardKey, version string, logger logr.Logger) {

	logger.V(logs.LogInfo).Info("perform init work")
	c, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get client")
		return
	}

	updateHelmHashes(ctx, NewInitCachingClient(c), shardKey, version, logger)
}

func updateHelmHashes(ctx context.Context, directClient client.Client,
	shardKey, version string, logger logr.Logger) {

	clusterSummaries := &configv1beta1.ClusterSummaryList{}
	for {
		err := directClient.List(ctx, clusterSummaries)
		if err == nil {
			break
		}

		logger.V(logs.LogInfo).Error(err, "failed to get clusterSummary instances, retrying...")

		select {
		case <-ctx.Done():
			logger.Info("stopping updateHelmHashes: context canceled during retry")
			return
		case <-time.After(time.Second):
			continue
		}
	}

	runConcurrently(ctx, len(clusterSummaries.Items), func(i int) {
		cs := &clusterSummaries.Items[i]
		l := logger.WithValues("clusterSummary", fmt.Sprintf("%s/%s", cs.Namespace, cs.Name))
		err := updateClusterSummaryHelmHashes(ctx, directClient, shardKey, version, cs, l)
		if err != nil {
			l.V(logs.LogInfo).Error(err, "failed to update helm and helm value hashes")
		} else {
			l.V(logs.LogInfo).Info("updated helm and helm value hashes")
		}
	})
}

// getInitWorkerCount returns the number of workers to use to process numItems instances:
// one worker per instance, up to maxInitWorkers.
func getInitWorkerCount(numItems int) int {
	if numItems < maxInitWorkers {
		return numItems
	}
	return maxInitWorkers
}

// runConcurrently calls process once for each index in [0, count), using up to
// getInitWorkerCount(count) goroutines. It returns when all calls in progress are done.
// If ctx is canceled, indexes not yet handed to a worker are skipped.
func runConcurrently(ctx context.Context, count int, process func(index int)) {
	indexes := make(chan int)

	var wg sync.WaitGroup
	for w := 0; w < getInitWorkerCount(count); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indexes {
				process(i)
			}
		}()
	}

	sendIndexes(ctx, count, indexes)
	close(indexes)
	wg.Wait()
}

// sendIndexes sends [0, count) to indexes, stopping early if ctx is canceled.
func sendIndexes(ctx context.Context, count int, indexes chan<- int) {
	for i := 0; i < count; i++ {
		select {
		case <-ctx.Done():
			return
		case indexes <- i:
		}
	}
}

// chartValuesHash is the hash of the values of an instantiated Helm chart.
type chartValuesHash struct {
	chart      *configv1beta1.HelmChart
	valuesHash []byte
}

// isVersionTrusted returns true if version identifies a release of the addon-controller. Builds from main
// (and builds with no version) all report the same value, even though the way hashes are computed can
// differ between them: nothing can be inferred from those.
func isVersionTrusted(version string) bool {
	return version != "" && version != "main"
}

// getHelmFeatureSummary returns the FeatureSummary of the Helm feature, nil if there is none.
func getHelmFeatureSummary(clusterSummary *configv1beta1.ClusterSummary) *configv1beta1.FeatureSummary {
	for i := range clusterSummary.Status.FeatureSummaries {
		if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureHelm {
			return &clusterSummary.Status.FeatureSummaries[i]
		}
	}

	return nil
}

// isHelmHashRefreshNeeded returns true if the Helm hashes stored in the ClusterSummary have to be
// refreshed. version is the Sveltos version of the addon-controller. They are left alone when:
//   - there is no Helm hash. It is cleared on purpose to get the feature deployed (for instance when
//     drift is detected): storing the hash of the current configuration would record as deployed a
//     configuration that is not;
//   - the hash was computed by the addon-controller running version. The way the hash is computed cannot
//     have changed, so there is no reason to refresh it. Refreshing it would instead record as deployed
//     a configuration that was changed while the addon-controller was not running.
func isHelmHashRefreshNeeded(clusterSummary *configv1beta1.ClusterSummary, version string) bool {
	helmFeature := getHelmFeatureSummary(clusterSummary)
	if helmFeature == nil || len(helmFeature.Hash) == 0 {
		return false
	}

	return !isVersionTrusted(version) || helmFeature.HashComputedBy != version
}

// hasDeployedChartVersionChanged returns true if the version of any chart is known to differ from the one
// currently deployed. The stored hash must be left alone, so that the change is deployed.
//
// This is only meant for when the version of the addon-controller that computed the stored hash is not
// recorded, or is not the running one (see isHelmHashRefreshNeeded). Otherwise the hash is left alone
// anyway and there is nothing to compare. When the hash might have been computed differently, a changed
// chart version is the one change that can be told apart from a different way of computing the hash.
func hasDeployedChartVersionChanged(clusterSummary *configv1beta1.ClusterSummary,
	charts []chartValuesHash) bool {

	for i := range charts {
		chart := charts[i].chart
		for j := range clusterSummary.Status.HelmReleaseSummaries {
			rs := &clusterSummary.Status.HelmReleaseSummaries[j]
			if rs.ReleaseName == chart.ReleaseName && rs.ReleaseNamespace == chart.ReleaseNamespace &&
				isChartVersionDifferent(rs.ChartVersion, chart.ChartVersion) {

				return true
			}
		}
	}

	return false
}

// getChartValuesHashes returns, for each Helm chart in the ClusterSummary, the instantiated chart and
// the hash of its values.
func getChartValuesHashes(ctx context.Context, directClient client.Client,
	clusterSummary *configv1beta1.ClusterSummary, clusterObjects *currentClusterObjects,
	mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) ([]chartValuesHash, error) {

	charts := make([]chartValuesHash, 0, len(clusterSummary.Spec.ClusterProfileSpec.HelmCharts))
	for i := range clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		helmChart := &clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]
		innerDCtx := &deploymentContext{
			clusterSummary: clusterSummary,
			clusterObjects: clusterObjects,
			mgmtResources:  mgmtResources,
		}
		instantiatedChart, err := getInstantiatedChartIdentity(ctx, innerDCtx, helmChart, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get instantiated chart")
			return nil, err
		}
		valuesHash, err := getHelmChartValuesHash(ctx, directClient, instantiatedChart,
			clusterSummary, mgmtResources, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get helm chart value hash")
			return nil, err
		}
		charts = append(charts, chartValuesHash{chart: instantiatedChart, valuesHash: valuesHash})
	}

	return charts, nil
}

// updateClusterSummaryHelmHashes refreshes the Helm hashes stored in the ClusterSummary status, so that a
// different way of computing them does not cause a redeployment. version is the Sveltos version of the
// addon-controller. Hashes are left alone when they cannot need a refresh, or when refreshing them would
// hide a change that was never deployed (see isHelmHashRefreshNeeded), or when the version of a chart
// differs from the one deployed.
func updateClusterSummaryHelmHashes(ctx context.Context, directClient client.Client,
	shardKey, version string, clusterSummary *configv1beta1.ClusterSummary, logger logr.Logger) error {

	if len(clusterSummary.Spec.ClusterProfileSpec.HelmCharts) == 0 {
		return nil
	}

	if !isHelmHashRefreshNeeded(clusterSummary, version) {
		logger.V(logs.LogDebug).Info("helm hash must not be refreshed. Nothing to update.")
		return nil
	}

	// The management cluster objects read to compute the hashes (the Cluster, the ConfigMaps and
	// Secrets referenced by the charts, the templateResourceRefs resources) are fetched once per
	// ClusterSummary: they are memoized in hashCtx. ctx is used instead for the ClusterSummary itself,
	// which must always be read fresh, as the update below can conflict and be retried.
	hashCtx := withInitPassCache(ctx)

	isMatch, err := isClusterAShardMatch(hashCtx, directClient, shardKey, clusterSummary, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to verify is shard is a match")
		isMatch = true
	}
	if !isMatch {
		return nil
	}

	mgmtResources, err := collectTemplateResourceRefs(hashCtx, clusterSummary)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to collect templateResourceRefs")
		return err
	}

	clusterObjects, err := fetchClusterObjects(hashCtx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to fetch resources")
		return err
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		err := directClient.Get(ctx,
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)
		if err != nil {
			return err
		}

		// Same check on the ClusterSummary as it is now: it might have changed since it was listed
		// (for instance drift detected)
		if !isHelmHashRefreshNeeded(currentClusterSummary, version) {
			return nil
		}

		helmHash, err := helmHash(hashCtx, directClient, currentClusterSummary, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get helm configuration hash")
			return err
		}

		// PatchesHash is one value for the whole ClusterProfileSpec.Patches list, shared across
		// every chart (same as buildReferencedHelmReleaseSummaries), so it's computed once here,
		// not per chart.
		patchesHash, err := getHelmChartPatchesHash(hashCtx, currentClusterSummary, mgmtResources, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get helm patches hash")
			return err
		}

		charts, err := getChartValuesHashes(hashCtx, directClient, currentClusterSummary, clusterObjects,
			mgmtResources, logger)
		if err != nil {
			return err
		}

		if hasDeployedChartVersionChanged(currentClusterSummary, charts) {
			logger.V(logs.LogInfo).Info("chart version changed since it was deployed. Keeping the stored hashes.")
			return nil
		}

		setHelmHash(currentClusterSummary, helmHash, version)
		setHelmChartsPatchesHash(currentClusterSummary, patchesHash)
		for i := range charts {
			setHelmChartValueHash(currentClusterSummary, charts[i].chart, charts[i].valuesHash)
		}

		return directClient.Status().Update(ctx, currentClusterSummary)
	})
}

func setHelmHash(clusterSummary *configv1beta1.ClusterSummary, helmHash []byte, version string) {
	for i := range clusterSummary.Status.FeatureSummaries {
		if clusterSummary.Status.FeatureSummaries[i].FeatureID == libsveltosv1beta1.FeatureHelm {
			clusterSummary.Status.FeatureSummaries[i].Hash = helmHash
			clusterSummary.Status.FeatureSummaries[i].HashComputedBy = version
		}
	}
}

func setHelmChartValueHash(clusterSummary *configv1beta1.ClusterSummary, helmChart *configv1beta1.HelmChart,
	helmChartValueHash []byte) {

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		rs := &clusterSummary.Status.HelmReleaseSummaries[i]
		if rs.ReleaseName == helmChart.ReleaseName &&
			rs.ReleaseNamespace == helmChart.ReleaseNamespace {

			rs.ValuesHash = helmChartValueHash
		}
	}
}

// setHelmChartsPatchesHash stores patchesHash on every HelmReleaseSummaries entry, mirroring
// buildReferencedHelmReleaseSummaries: PatchesHash is one value for the whole ClusterProfileSpec.Patches
// list, not per chart, so every chart gets the same value.
func setHelmChartsPatchesHash(clusterSummary *configv1beta1.ClusterSummary, patchesHash []byte) {
	for i := range clusterSummary.Status.HelmReleaseSummaries {
		clusterSummary.Status.HelmReleaseSummaries[i].PatchesHash = patchesHash
	}
}
