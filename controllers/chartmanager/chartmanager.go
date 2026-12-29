/*
Copyright 2022. projectsveltos.io. All rights reserved.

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

package chartmanager

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/go-logr/logr"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

// Multiple ClusterProfiles can:
// - match same clusters
// - reference same set of Helm Chart(s)/Version(s)
// Above is a misconfiguration/conflict that needs to be detected.
// Only one ClusterSummary (there is one ClusterSummary for each pair ClusterProfile/managed Cluster) can manage an helm
// version.
// Following client is used to solve such scenarios. One ClusterSummary will get the manager role for a given helm version
// in a given managed Cluster. All other ClusterSummaries will report a conflict that requires admin intervention to be resolved.

type instance struct {
	chartMux sync.Mutex // use a Mutex to update chart maps as ClusterSummary MaxConcurrentReconciles is higher than one

	// Multiple ClusterSummaries might match same managed Cluster and try to deploy same helm release in the same namespace.
	// That needs to be flagged as a misconfiguration.
	// In order to achieve that following map is used. It contains:
	// - per managed Cluster (key: clusterNamespace/clusterName)
	//     - per Release (key: releaseNamespace/releaseName)
	//         - list of ClusterSummaries that want to deploy above helm release in managed Clustem.
	// First ClusterSummary able to add entry for a given managed Cluster/Release is allowed to manage that release
	// canManageChart answers whether a ClusterSummary can manage an helm feature.
	// Any other ClusterSummary will report the misconfiguration.
	//
	// When ClusterSummary managing a release in a managed Cluster is deleted or stops managing that release, the next
	// ClusterSummary in line will become the new manager.
	// That is achieved as part of ClusterSummaryReconciler. Such reconciler watches for ClusterSummary changes, when
	// a ClusterSummary.Spec.ClusterProfileSpec.HelmCharts changes, requeues all ClusterSummaries currently registered
	// for at least one helm chart.
	//
	// Such map is also used in following scenario to detect helm charts which used to be managed by a ClusterSummary
	// but are not referenced by ClusterSummary anymore:
	// - ClusterProfileSpec is listing an Helm chart to be deployed => this helm release is provisioned in the managed Cluster;
	// - without asking for helm chart to be released, the Helm chart is removed from the ClusterProfileSpec;
	// - helm chart needs to be withdrawn if no other ClusterSummary is trying to manage it.
	perClusterChartMap map[string]map[string][]string

	// This map contains per cluster/helm chart the current deployed version.
	// This is used to determine current version in pull mode cluster
	perClusterChartVersionMap map[string]map[string]string

	// list of tracked clusters
	clusters *libsveltosset.Set

	logger logr.Logger
}

type HelmReleaseInfo struct {
	Namespace string
	Name      string
}

var (
	managerInstance *instance
	lock            = &sync.Mutex{}
)

const (
	keySeparator = "/"
)

// GetChartManagerInstance return chartManager instance
func GetChartManagerInstance(ctx context.Context, c client.Client) (*instance, error) {
	if managerInstance == nil {
		lock.Lock()
		defer lock.Unlock()
		if managerInstance == nil {
			managerInstance = &instance{
				perClusterChartMap:        make(map[string]map[string][]string),
				perClusterChartVersionMap: make(map[string]map[string]string),
				chartMux:                  sync.Mutex{},
				logger:                    logr.FromContextOrDiscard(ctx),
			}
			managerInstance.clusters = &libsveltosset.Set{}
			if err := managerInstance.rebuildRegistrations(ctx, c); err != nil {
				managerInstance = nil
				return nil, err
			}
			if err := managerInstance.rebuildChartVersions(ctx, c); err != nil {
				managerInstance = nil
				return nil, err
			}
		}
	}

	return managerInstance, nil
}

// RegisterClusterSummaryForCharts for all the HelmCharts ClusterSummary currently references,
// registers ClusterSummary as one requestor to manage each one of those helm chart in a given
// managed Cluster.
// Only first ClusterSummary registering for a given Helm release in a given managed Cluster is given
// the manager role.
func (m *instance) RegisterClusterSummaryForCharts(clusterSummary *configv1beta1.ClusterSummary) {
	if len(clusterSummary.Spec.ClusterProfileSpec.HelmCharts) == 0 {
		// Nothing to do
		return
	}

	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	logger := m.logger.WithValues("clustersummary",
		fmt.Sprintf("%s/%s", clusterSummary.Namespace, clusterSummary.Name))
	for i := range clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		chart := &clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]
		releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)
		logger.V(logs.LogDebug).Info(fmt.Sprintf("register clusterSummary for release key %s", releaseKey))
		m.addClusterEntry(clusterKey)
		m.addReleaseEntry(clusterKey, releaseKey)
		m.addClusterSummaryEntry(clusterKey, releaseKey, clusterSummaryKey)
	}
}

// RegisterVersionForChart registers the current version of given helm chart in a given cluster
func (m *instance) RegisterVersionForChart(clusterNamespace, clusterName string,
	chart *configv1beta1.HelmChart) {

	// Only SveltosCLuster can be in pull mode
	clusterType := libsveltosv1beta1.ClusterTypeSveltos
	clusterKey := m.getClusterKey(clusterNamespace, clusterName, clusterType)

	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)
	chartVersion := chart.ChartVersion

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	m.setChartVersion(clusterKey, releaseKey, chartVersion)
}

// GetVersionForChart returns current version of an helm chart in a given cluster
func (m *instance) GetVersionForChart(clusterNamespace, clusterName string,
	chart *configv1beta1.HelmChart) string {

	// Only SveltosCLuster can be in pull mode
	clusterType := libsveltosv1beta1.ClusterTypeSveltos
	clusterKey := m.getClusterKey(clusterNamespace, clusterName, clusterType)

	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	version, _ := m.getChartVersion(clusterKey, releaseKey)
	return version
}

// UnregisterVersionForChart removes the registered version of a Helm chart for a given cluster
func (m *instance) UnregisterVersionForChart(clusterNamespace, clusterName, releaseNamespace, releaseName string) {
	// Only SveltosCLuster can be in pull mode
	clusterType := libsveltosv1beta1.ClusterTypeSveltos
	clusterKey := m.getClusterKey(clusterNamespace, clusterName, clusterType)
	releaseKey := m.GetReleaseKey(releaseNamespace, releaseName)

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	if _, ok := m.perClusterChartVersionMap[clusterKey]; ok {
		delete(m.perClusterChartVersionMap[clusterKey], releaseKey)

		// Clean up cluster entry if it's now empty
		if len(m.perClusterChartVersionMap[clusterKey]) == 0 {
			delete(m.perClusterChartVersionMap, clusterKey)
		}
	}
}

// SetManagerForChart set clusterSummary as current manager for this chart
func (m *instance) SetManagerForChart(clusterSummary *configv1beta1.ClusterSummary, chart *configv1beta1.HelmChart) {
	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)
	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)
	logger := m.logger.WithValues("clustersummary",
		fmt.Sprintf("%s/%s", clusterSummary.Namespace, clusterSummary.Name))
	logger.V(logs.LogDebug).Info(fmt.Sprintf("set clusterSummary as manager for release key %s", releaseKey))
	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	if _, ok := m.perClusterChartMap[clusterKey]; !ok {
		m.perClusterChartMap[clusterKey] = make(map[string][]string)
	}

	if _, ok := m.perClusterChartMap[clusterKey][releaseKey]; !ok {
		m.perClusterChartMap[clusterKey][releaseKey] = make([]string, 0)
	}

	// if cluster was already register, remove it
	m.removeClusterSummaryFromChartRegistration(clusterKey, releaseKey, clusterSummaryKey)

	// Add it back as manager
	newValue := []string{clusterSummaryKey}
	newValue = append(newValue, m.perClusterChartMap[clusterKey][releaseKey]...)
	m.perClusterChartMap[clusterKey][releaseKey] = newValue
}

// UnregisterClusterSummaryForChart unregisters ClusterSummary as possible manager for specified chart
func (m *instance) UnregisterClusterSummaryForChart(clusterSummary *configv1beta1.ClusterSummary,
	chart *configv1beta1.HelmChart) {

	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)
	logger := m.logger.WithValues("clustersummary",
		fmt.Sprintf("%s/%s", clusterSummary.Namespace, clusterSummary.Name))
	logger.V(logs.LogDebug).Info(fmt.Sprintf("unregister clusterSummary as manager for release key %s", releaseKey))
	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	for i := range m.perClusterChartMap[clusterKey][releaseKey] {
		if m.perClusterChartMap[clusterKey][releaseKey][i] == clusterSummaryKey {
			// Order is not important. So move the element at index i with last one in order to avoid moving all elements.
			length := len(m.perClusterChartMap[clusterKey][releaseKey])
			m.perClusterChartMap[clusterKey][releaseKey][i] =
				m.perClusterChartMap[clusterKey][releaseKey][length-1]
			m.perClusterChartMap[clusterKey][releaseKey] = m.perClusterChartMap[clusterKey][releaseKey][:length-1]
			break
		}
	}
}

// RemoveStaleRegistrations removes stale registrations.
// It considers all the helm releases the provided clusterSummary is currently registered.
// Any helm release, not referenced anymore by clusterSummary, for which clusterSummary is currently
// registered is considered stale and removed.
// It returns the names of the ClusterSummaries which were waiting to manage a release clusterSummary
// was managing: they must be requeued, nothing else will tell them the release is available.
func (m *instance) RemoveStaleRegistrations(clusterSummary *configv1beta1.ClusterSummary) []string {
	// No-op in DryRun mode
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return nil
	}

	return m.cleanRegistrations(clusterSummary, false)
}

// RemoveAllRegistrations removes all registrations for a clusterSummary.
// It returns the names of the ClusterSummaries which were waiting to manage a release clusterSummary
// was managing: they must be requeued, nothing else will tell them the release is available.
func (m *instance) RemoveAllRegistrations(clusterSummary *configv1beta1.ClusterSummary) []string {
	return m.cleanRegistrations(clusterSummary, true)
}

// cleanRegistrations removes ClusterSummary's registrations.
// If removeAll is set to true, all registrations are removed. Otherwise only registration for
// helm releases not referenced anymore are.
// Returns the ClusterSummaries registered for a removed release clusterSummary was the manager of.
func (m *instance) cleanRegistrations(clusterSummary *configv1beta1.ClusterSummary, removeAll bool) []string {
	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)

	logger := m.logger.WithValues("clustersummary",
		fmt.Sprintf("%s/%s", clusterSummary.Namespace, clusterSummary.Name))

	currentReferencedReleases := make(map[string]bool)
	if !removeAll {
		for i := range clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
			chart := &clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]
			releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)
			logger.V(logs.LogDebug).Info(fmt.Sprintf("clean clusterSummary registration for release key %s",
				releaseKey))
			currentReferencedReleases[releaseKey] = true
		}
	}

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	waiting := make([]string, 0)
	for releaseKey := range m.perClusterChartMap[clusterKey] {
		if _, ok := currentReferencedReleases[releaseKey]; ok {
			// ClusterSummary is still referencing this helm release.
			// Nothing to do.
			continue
		}
		// A ClusterSummary which does not manage the release is not waited for by anybody. Otherwise the
		// ones registered after it are waiting for it to leave: they are not going to be told, unless
		// the caller does it.
		if m.isCurrentlyManager(clusterKey, releaseKey, clusterSummaryKey) {
			waiting = appendMissing(waiting, m.perClusterChartMap[clusterKey][releaseKey], clusterSummaryKey)
		}
		// If ClusterSummary was previously registered to manage this release, consider this entry stale
		// and remove it.
		m.removeClusterSummaryFromChartRegistration(clusterKey, releaseKey, clusterSummaryKey)
	}

	return waiting
}

// appendMissing appends to list the elements of candidates which are neither skip nor already in list
func appendMissing(list, candidates []string, skip string) []string {
	for i := range candidates {
		if candidates[i] == skip {
			continue
		}
		found := false
		for j := range list {
			if list[j] == candidates[i] {
				found = true
				break
			}
		}
		if !found {
			list = append(list, candidates[i])
		}
	}

	return list
}

func (m *instance) removeClusterSummaryFromChartRegistration(clusterKey, releaseKey, clusterSummaryKey string) {
	// If ClusterSummary was previously registered to manage this release, consider this entry stale
	// and remove it.
	for i := range m.perClusterChartMap[clusterKey][releaseKey] {
		if m.perClusterChartMap[clusterKey][releaseKey][i] == clusterSummaryKey {
			// Order is not important. So move the element at index i with last one in order to avoid moving all elements.
			length := len(m.perClusterChartMap[clusterKey][releaseKey])
			m.perClusterChartMap[clusterKey][releaseKey][i] =
				m.perClusterChartMap[clusterKey][releaseKey][length-1]
			m.perClusterChartMap[clusterKey][releaseKey] = m.perClusterChartMap[clusterKey][releaseKey][:length-1]
			break
		}
	}
}

// GetRegisteredChartsCount returns the number of Helm charts this ClusterSummary has
// registered with the chart manager for its cluster, regardless of whether it is
// currently the manager (position 0 in the list) or waiting behind another registrant.
// When this count equals len(clusterSummary.Spec.ClusterProfileSpec.HelmCharts), the
// ClusterSummary's reconciler has fully processed all its charts.
func (m *instance) GetRegisteredChartsCount(clusterSummary *configv1beta1.ClusterSummary) int {
	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	count := 0
	for releaseKey := range m.perClusterChartMap[clusterKey] {
		for _, csKey := range m.perClusterChartMap[clusterKey][releaseKey] {
			if csKey == clusterSummaryKey {
				count++
				break
			}
		}
	}
	return count
}

// GetManagedHelmReleases returns info on all the helm releases currently managed by clusterSummary
func (m *instance) GetManagedHelmReleases(clusterSummary *configv1beta1.ClusterSummary) []HelmReleaseInfo {
	info := make([]HelmReleaseInfo, 0)

	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	for releaseKey := range m.perClusterChartMap[clusterKey] {
		for i := range m.perClusterChartMap[clusterKey][releaseKey] {
			if m.perClusterChartMap[clusterKey][releaseKey][i] == clusterSummaryKey {
				if m.isCurrentlyManager(clusterKey, releaseKey, clusterSummaryKey) {
					rInfo := getReleaseInfoFromKey(releaseKey)
					info = append(info, *rInfo)
				}
			}
		}
	}

	return info
}

// GetNumberOfRegisteredClusterSummariesForChart returns number of ClusterSummaries currently registered
// for managing a chart in a given cluster
func (m *instance) GetNumberOfRegisteredClusterSummariesForChart(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, chart *configv1beta1.HelmChart) int {

	clusterKey := m.getClusterKey(clusterNamespace, clusterName, clusterType)
	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	return len(m.perClusterChartMap[clusterKey][releaseKey])
}

// GetRegisteredClusterSummariesForChart returns ClusterSummaries currently registered
// for managing a chart in a given cluster
func (m *instance) GetRegisteredClusterSummariesForChart(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, chart *configv1beta1.HelmChart) []string {

	clusterKey := m.getClusterKey(clusterNamespace, clusterName, clusterType)
	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)
	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	return m.perClusterChartMap[clusterKey][releaseKey]
}

// CanManageChart returns true if a ClusterSummary can manage the helm chart.
// Only the first ClusterSummary registered for a given helm release in a given cluster can manage it.
func (m *instance) CanManageChart(clusterSummary *configv1beta1.ClusterSummary,
	chart *configv1beta1.HelmChart) bool {

	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)
	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	if !m.IsChartManaged(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType, chart) {

		return true
	}
	return m.isCurrentlyManager(clusterKey, releaseKey, clusterSummaryKey)
}

// GetManagerForChart returns the name of the ClusterSummary currently in charge of managing
// helm chart
// Returns an error if no CLusterSummary is currently managing the chart
func (m *instance) GetManagerForChart(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, chart *configv1beta1.HelmChart) (string, error) {

	clusterKey := m.getClusterKey(clusterNamespace, clusterName, clusterType)
	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	if _, ok := m.perClusterChartMap[clusterKey]; !ok {
		return "", fmt.Errorf("no ClusterSummary manging helm chart %s (release %s)",
			chart.ChartName, chart.ReleaseName)
	}

	if _, ok := m.perClusterChartMap[clusterKey][releaseKey]; !ok {
		return "", fmt.Errorf("no ClusterSummary manging helm chart %s (release %s)",
			chart.ChartName, chart.ReleaseName)
	}

	if len(m.perClusterChartMap[clusterKey][releaseKey]) == 0 {
		return "", fmt.Errorf("no ClusterSummary manging helm chart %s (release %s)",
			chart.ChartName, chart.ReleaseName)
	}

	return m.perClusterChartMap[clusterKey][releaseKey][0], nil
}

// IsChartManaged returns true if a ClusterSummary is managing the chart
func (m *instance) IsChartManaged(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, chart *configv1beta1.HelmChart) bool {

	clusterKey := m.getClusterKey(clusterNamespace, clusterName, clusterType)
	releaseKey := m.GetReleaseKey(chart.ReleaseNamespace, chart.ReleaseName)

	if _, ok := m.perClusterChartMap[clusterKey]; !ok {
		return false
	}

	if _, ok := m.perClusterChartMap[clusterKey][releaseKey]; !ok {
		return false
	}

	if len(m.perClusterChartMap[clusterKey][releaseKey]) == 0 {
		return false
	}

	return true
}

// GetRegisteredClusterSummaries returns all ClusterSummary currently registered for at
// at least one helm chart in the provided managed cluster
func (m *instance) GetRegisteredClusterSummaries(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType) []string {

	clusterKey := m.getClusterKey(clusterNamespace, clusterName, clusterType)

	clusterSummaries := make(map[string]bool)

	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	if _, ok := m.perClusterChartMap[clusterKey]; !ok {
		return nil
	}

	for registry := range m.perClusterChartMap[clusterKey] {
		for i := range m.perClusterChartMap[clusterKey][registry] {
			clusterSummaries[m.perClusterChartMap[clusterKey][registry][i]] = true
		}
	}

	result := make([]string, len(clusterSummaries))
	i := 0
	for cs := range clusterSummaries {
		result[i] = cs
		i++
	}

	return result
}

// isCurrentlyManager returns true if clusterSummaryKey is currently the designed manager
// for helm release releaseKey in the managed cluster clusterKey
func (m *instance) isCurrentlyManager(clusterKey, releaseKey, clusterSummaryKey string) bool {
	if _, ok := m.perClusterChartMap[clusterKey]; !ok {
		return false
	}

	if _, ok := m.perClusterChartMap[clusterKey][releaseKey]; !ok {
		return false
	}

	if len(m.perClusterChartMap[clusterKey][releaseKey]) > 0 &&
		m.perClusterChartMap[clusterKey][releaseKey][0] == clusterSummaryKey {

		return true
	}

	return false
}

// getClusterKey returns the Key representing a managed Cluster
func (m *instance) getClusterKey(clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType) string {
	prefix := "capi"
	if clusterType == libsveltosv1beta1.ClusterTypeSveltos {
		prefix = "sveltos"
	}

	return fmt.Sprintf("%s%s%s%s%s", prefix, keySeparator, clusterNamespace, keySeparator, clusterName)
}

// GetReleaseKey returns the key representing Helm release
func (m *instance) GetReleaseKey(releaseNamespace, releaseName string) string {
	return fmt.Sprintf("%s%s%s", releaseNamespace, keySeparator, releaseName)
}

// getClusterSummaryKey returns the key for a ClusterSummary
func (m *instance) getClusterSummaryKey(clusterSummaryName string) string {
	return clusterSummaryName
}

// getReleaseInfoFromKey returns helm release for given a key
func getReleaseInfoFromKey(releaseKey string) *HelmReleaseInfo {
	info := strings.Split(releaseKey, keySeparator)
	return &HelmReleaseInfo{
		Namespace: info[0],
		Name:      info[1],
	}
}

// addClusterEntry adds an entry for clusterKey
func (m *instance) addClusterEntry(clusterKey string) {
	if _, ok := m.perClusterChartMap[clusterKey]; !ok {
		m.perClusterChartMap[clusterKey] = make(map[string][]string)
	}
}

// addReleaseEntry adds an entry for releaseKey
func (m *instance) addReleaseEntry(clusterKey, releaseKey string) {
	if _, ok := m.perClusterChartMap[clusterKey]; !ok {
		m.perClusterChartMap[clusterKey] = make(map[string][]string)
	}

	if _, ok := m.perClusterChartMap[clusterKey][releaseKey]; !ok {
		m.perClusterChartMap[clusterKey][releaseKey] = make([]string, 0)
	}
}

// addClusterSummaryEntry adds an entry for clusterSummary for a given release.
// Method is idempotent. If ClusterSummary is already registered for a given release, it won't be added
// again
func (m *instance) addClusterSummaryEntry(clusterKey, releaseKey, clusterSummaryKey string) {
	if _, ok := m.perClusterChartMap[clusterKey]; !ok {
		m.perClusterChartMap[clusterKey] = make(map[string][]string)
	}

	if _, ok := m.perClusterChartMap[clusterKey][releaseKey]; !ok {
		m.perClusterChartMap[clusterKey][releaseKey] = make([]string, 0)
	}

	if isClusterSummaryAlreadyRegistered(m.perClusterChartMap[clusterKey][releaseKey], clusterSummaryKey) {
		return
	}

	m.perClusterChartMap[clusterKey][releaseKey] = append(m.perClusterChartMap[clusterKey][releaseKey], clusterSummaryKey)
}

func (m *instance) setChartVersion(clusterKey, releaseKey, version string) {
	if _, ok := m.perClusterChartVersionMap[clusterKey]; !ok {
		m.perClusterChartVersionMap[clusterKey] = make(map[string]string)
	}
	m.perClusterChartVersionMap[clusterKey][releaseKey] = version
}

func (m *instance) getChartVersion(clusterKey, releaseKey string) (string, bool) {
	if charts, ok := m.perClusterChartVersionMap[clusterKey]; ok {
		version, exists := charts[releaseKey]
		return version, exists
	}
	return "", false
}

// isClusterSummaryAlreadyRegistered returns true if a given ClusterSummary is already present in the slice
func isClusterSummaryAlreadyRegistered(clusterSummaries []string, clusterSummaryKey string) bool {
	for i := range clusterSummaries {
		if clusterSummaries[i] == clusterSummaryKey {
			return true
		}
	}

	return false
}

// rebuildRegistrations rebuilds internal structures to identify ClusterSummaries managing
// helm charts and ClusterSummaries currently just registered but not matching.
// Relies completely on ClusterSummary.Status
func (m *instance) rebuildRegistrations(ctx context.Context, c client.Client) error {
	// Lock here
	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	clusterSummaryList := &configv1beta1.ClusterSummaryList{}
	err := c.List(ctx, clusterSummaryList)
	if err != nil {
		return err
	}

	for i := range clusterSummaryList.Items {
		cs := &clusterSummaryList.Items[i]
		m.addManagers(cs)
	}

	for i := range clusterSummaryList.Items {
		cs := &clusterSummaryList.Items[i]
		m.addNonManagers(cs)
	}

	return nil
}

// rebuildChartVersions rebuilds the in-memory chart version cache used by
// pull-mode deploys. Source is ClusterConfiguration, not ClusterSummary.
//
// ClusterSummary.Spec.ClusterProfileSpec.HelmCharts can hold un-instantiated
// Go templates (e.g. ChartVersion: "{{ .MgmtResources.config.data.version }}").
// Reading from there at startup would cache the raw template string and send
// pull-mode into a permanent "invalid semantic version" loop (upstream issue
// projectsveltos/addon-controller#1722).
//
// ClusterConfiguration.Status, by contrast, is written by the deploy path
// after templates have been rendered against the management cluster, so the
// ChartVersion we read here is always the concrete version the agent actually
// applied.
func (m *instance) rebuildChartVersions(ctx context.Context, c client.Client) error {
	// Lock here
	m.chartMux.Lock()
	defer m.chartMux.Unlock()

	clusterConfigurations := &configv1beta1.ClusterConfigurationList{}
	err := c.List(ctx, clusterConfigurations)
	if err != nil {
		return err
	}

	for i := range clusterConfigurations.Items {
		cc := &clusterConfigurations.Items[i]
		m.addHelmVersions(cc)
	}

	return nil
}

// addManagers walks clusterSummary's status and registers it for each helm chart currently managed
func (m *instance) addManagers(clusterSummary *configv1beta1.ClusterSummary) {
	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		summary := &clusterSummary.Status.HelmReleaseSummaries[i]
		if summary.Status == configv1beta1.HelmChartStatusManaging {
			releaseKey := m.GetReleaseKey(summary.ReleaseNamespace, summary.ReleaseName)
			m.addClusterEntry(clusterKey)
			m.addReleaseEntry(clusterKey, releaseKey)
			m.addClusterSummaryEntry(clusterKey, releaseKey, clusterSummaryKey)
		}
	}
}

// addNonManagers walks clusterSummary's status and registers it for each helm chart currently not managed
// (not managed because other ClusterSummary is)
func (m *instance) addNonManagers(clusterSummary *configv1beta1.ClusterSummary) {
	clusterKey := m.getClusterKey(clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	clusterSummaryKey := m.getClusterSummaryKey(clusterSummary.Name)

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		summary := &clusterSummary.Status.HelmReleaseSummaries[i]
		if summary.Status != configv1beta1.HelmChartStatusManaging {
			releaseKey := m.GetReleaseKey(summary.ReleaseNamespace, summary.ReleaseName)
			m.addClusterEntry(clusterKey)
			m.addReleaseEntry(clusterKey, releaseKey)
			m.addClusterSummaryEntry(clusterKey, releaseKey, clusterSummaryKey)
		}
	}
}

// addHelmVersions walks a ClusterConfiguration's status and registers helm
// versions for each chart managed on the corresponding cluster.
//
// The cluster key is derived from ClusterConfiguration labels (name + type)
// rather than spec fields: ClusterConfiguration has no spec, it is a pure
// status object keyed by the cluster it belongs to.
func (m *instance) addHelmVersions(clusterConfiguration *configv1beta1.ClusterConfiguration) {
	lbls := clusterConfiguration.Labels
	if lbls == nil {
		m.logger.V(logs.LogInfo).Info(fmt.Sprintf("ClusterConfiguration %s/%s has no labels",
			clusterConfiguration.Namespace, clusterConfiguration.Name))
		return
	}

	clusterName, ok := clusterConfiguration.Labels[configv1beta1.ClusterNameLabel]
	if !ok {
		m.logger.V(logs.LogInfo).Info(fmt.Sprintf("ClusterConfiguration %s/%s has no %s label",
			clusterConfiguration.Namespace, clusterConfiguration.Name, configv1beta1.ClusterNameLabel))
		return
	}

	var clusterKey string

	rawValueClusterType, ok := clusterConfiguration.Labels[configv1beta1.ClusterTypeLabel]
	if !ok {
		m.logger.V(logs.LogInfo).Info(fmt.Sprintf("ClusterConfiguration %s/%s has no %s label",
			clusterConfiguration.Namespace, clusterConfiguration.Name, configv1beta1.ClusterTypeLabel))
		return
	}

	var clusterType libsveltosv1beta1.ClusterType

	// Normalize the input to match your defined constants
	switch {
	case strings.EqualFold(rawValueClusterType, string(libsveltosv1beta1.ClusterTypeCapi)):
		clusterType = libsveltosv1beta1.ClusterTypeCapi
	case strings.EqualFold(rawValueClusterType, string(libsveltosv1beta1.ClusterTypeSveltos)):
		clusterType = libsveltosv1beta1.ClusterTypeSveltos
	default:
		m.logger.V(logs.LogInfo).Info(fmt.Sprintf("ClusterConfiguration %s/%s label %s has unknown value %s",
			clusterConfiguration.Namespace, clusterConfiguration.Name,
			configv1beta1.ClusterTypeLabel, rawValueClusterType))
		return
	}

	clusterKey = m.getClusterKey(clusterConfiguration.Namespace, clusterName, clusterType)

	for i := range clusterConfiguration.Status.ClusterProfileResources {
		m.walkClusterConfigurationFeature(clusterKey,
			clusterConfiguration.Status.ClusterProfileResources[i].Features)
	}

	for i := range clusterConfiguration.Status.ProfileResources {
		m.walkClusterConfigurationFeature(clusterKey,
			clusterConfiguration.Status.ProfileResources[i].Features)
	}
}

func (m *instance) walkClusterConfigurationFeature(clusterKey string, features []configv1beta1.Feature) {
	for i := range features {
		m.walkClusterConfigurationCharts(clusterKey, features[i])
	}
}

func (m *instance) walkClusterConfigurationCharts(clusterKey string, feature configv1beta1.Feature) {
	for i := range feature.Charts {
		chartVersion := feature.Charts[i].ChartVersion
		releaseKey := m.GetReleaseKey(feature.Charts[i].Namespace,
			feature.Charts[i].ReleaseName)

		m.logger.V(logs.LogDebug).Info(fmt.Sprintf("cluster %s %s %s %s",
			clusterKey, feature.Charts[i].Namespace, feature.Charts[i].ReleaseName, chartVersion))
		m.setChartVersion(clusterKey, releaseKey, chartVersion)
	}
}
