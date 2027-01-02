/*
Copyright 2022-24. projectsveltos.io. All rights reserved.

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
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

// SetEventRecorder injects an EventRecorder into a ClusterSummaryReconciler for tests, since the
// field is only otherwise set by SetupWithManager.
func SetEventRecorder(r *ClusterSummaryReconciler, recorder events.EventRecorder) {
	r.eventRecorder = recorder
}

// SetCompletionEvents injects the channel the deployer completion callback writes to, since the
// field is only otherwise set by SetupWithManager.
func SetCompletionEvents(r *ClusterSummaryReconciler, completionEvents chan event.GenericEvent) {
	r.completionEvents = completionEvents
}

const (
	ProfilePausedMessage       = profilePausedMessage
	PausedClustersRequeueAfter = pausedClustersRequeueAfter
	DeleteRequeueAfter         = deleteRequeueAfter
	NormalRequeueAfter         = normalRequeueAfter
)

var (
	ReconcileDeleteCommon                      = reconcileDeleteCommon
	ClusterProfileReconcileDelete              = (*ClusterProfileReconciler).reconcileDelete
	ProfileReconcileDelete                     = (*ProfileReconciler).reconcileDelete
	UpdateClusterSummaries                     = updateClusterSummaries
	CreateClusterSummary                       = createClusterSummary
	UpdateClusterSummary                       = updateClusterSummary
	UpdateClusterConfigurations                = updateClusterConfigurations
	UpdateClusterConfigurationWithProfile      = updateClusterConfigurationWithProfile
	CleanClusterConfiguration                  = cleanClusterConfiguration
	CleanClusterConfigurations                 = cleanClusterConfigurations
	CleanClusterReports                        = cleanClusterReports
	CleanClusterSummaries                      = cleanClusterSummaries
	UpdateClusterSummarySyncMode               = updateClusterSummarySyncMode
	UpdateClusterReports                       = updateClusterReports
	GetMatchingClusters                        = getMatchingClusters
	IsProfilePaused                            = isProfilePaused
	GetMaxUpdate                               = getMaxUpdate
	ReviseUpdatedAndUpdatingClusters           = reviseUpdatedAndUpdatingClusters
	GetUpdatedAndUpdatingClusters              = getUpdatedAndUpdatingClusters
	ReviseUpdatingClusterList                  = reviseUpdatingClusterList
	GrantsPullModeEligibility                  = grantsPullModeEligibility
	IsResourceKindAllowedForLocalProfileDeploy = isResourceKindAllowedForLocalProfileDeploy
	BuildKustomization                         = buildKustomization
	NewConfinedKustomizeFileSystem             = newConfinedKustomizeFileSystem
	RejectSymlinksUnder                        = rejectSymlinksUnder
)

var (
	RequeueClusterProfileForCluster = (*ClusterProfileReconciler).requeueClusterProfileForCluster
	GetClustersFromClusterSets      = (*ClusterProfileReconciler).getClustersFromClusterSets
)

var (
	RequeueProfileForCluster          = (*ProfileReconciler).requeueProfileForCluster
	LimitReferencesToNamespace        = (*ProfileReconciler).limitReferencesToNamespace
	GetClustersFromSets               = (*ProfileReconciler).getClustersFromSets
	IsProfileClusterSummaryValid      = isProfileClusterSummaryValid
	LimitFluxRepositoryURLToNamespace = limitFluxRepositoryURLToNamespace
)

var (
	TemplateResourceWatchNamespace      = templateResourceWatchNamespace
	StartWatcherForTemplateResourceRefs = (*ClusterSummaryReconciler).startWatcherForTemplateResourceRefs

	IsFeatureDeployed                    = (*ClusterSummaryReconciler).isFeatureDeployed
	IsFeatureFailedWithNonRetriableError = (*ClusterSummaryReconciler).isFeatureFailedWithNonRetriableError
	GetHash                              = (*ClusterSummaryReconciler).getHash
	UpdateFeatureStatus                  = (*ClusterSummaryReconciler).updateFeatureStatus
	UpdateStatusWithMissingLicenseError  = (*ClusterSummaryReconciler).updateStatusWithMissingLicenseError
	DeployFeature                        = (*ClusterSummaryReconciler).deployFeature
	ProceedDeployingFeature              = (*ClusterSummaryReconciler).proceedDeployingFeature
	SetLastHandledRequest                = (*ClusterSummaryReconciler).setLastHandledRequest
	UndeployFeature                      = (*ClusterSummaryReconciler).undeployFeature
	GetCurrentReferences                 = (*ClusterSummaryReconciler).getCurrentReferences
	IsPaused                             = (*ClusterSummaryReconciler).isPaused
	UpdatePendingFeatures                = (*ClusterSummaryReconciler).updatePendingFeatures
	IsReady                              = (*ClusterSummaryReconciler).isReady
	ShouldReconcile                      = (*ClusterSummaryReconciler).shouldReconcile
	UpdateChartMap                       = (*ClusterSummaryReconciler).updateChartMap
	ShouldRedeploy                       = (*ClusterSummaryReconciler).shouldRedeploy
	CanRemoveFinalizer                   = (*ClusterSummaryReconciler).canRemoveFinalizer
	ReconcileDelete                      = (*ClusterSummaryReconciler).reconcileDelete
	ReconcileNormal                      = (*ClusterSummaryReconciler).reconcileNormal
	CleanupBeforeFinalizerRemoval        = (*ClusterSummaryReconciler).cleanupBeforeFinalizerRemoval
	AreDependenciesDeployed              = (*ClusterSummaryReconciler).areDependenciesDeployed
	AreDependentsRemoved                 = (*ClusterSummaryReconciler).areDependentsRemoved
	AreSuccessorsProvisioned             = (*ClusterSummaryReconciler).areSuccessorsProvisioned
	GetTransitionSuccessors              = (*ClusterSummaryReconciler).getTransitionSuccessors
	IsChartTransitioningFrom             = isChartTransitioningFrom
	SetFailureMessage                    = (*ClusterSummaryReconciler).setFailureMessage
	ResetFeatureStatus                   = (*ClusterSummaryReconciler).resetFeatureStatus
	PrepareForDeployment                 = (*ClusterSummaryReconciler).prepareForDeployment
	GetDependentClusterSummaryKeys       = getDependentClusterSummaryKeys
	RetriggerClusterSummaries            = (*ClusterSummaryReconciler).retriggerClusterSummaries
	OnDeployerCompletion                 = (*ClusterSummaryReconciler).onDeployerCompletion
	GetPrerequisiteClusterSummaryKeys    = getPrerequisiteClusterSummaryKeys
	RequeuePrerequisites                 = (*ClusterSummaryReconciler).requeuePrerequisites

	ConvertResultStatus                      = (*ClusterSummaryReconciler).convertResultStatus
	RequeueClusterSummaryForReference        = (*ClusterSummaryReconciler).requeueClusterSummaryForReference
	RequeueClusterPromotionForReference      = (*ClusterPromotionReconciler).requeueClusterPromotionForReference
	RequeueClusterPromotionForClusterSummary = (*ClusterPromotionReconciler).requeueClusterPromotionForClusterSummary
	SweepClusterPromotionCopies              = (*ClusterPromotionCopiesSweeper).sweep
	ClusterPromotionUpdateMaps               = (*ClusterPromotionReconciler).updateMaps
	ClusterPromotionCleanMaps                = (*ClusterPromotionReconciler).cleanMaps
	RequeueClusterSummaryForCluster          = (*ClusterSummaryReconciler).requeueClusterSummaryForCluster
	RequeueClusterSummaryForSveltosCluster   = (*ClusterSummaryReconciler).requeueClusterSummaryForSveltosCluster
	RequeueClusterSummaryForProfile          = (*ClusterSummaryReconciler).requeueClusterSummaryForProfile
	RefreshInternalState                     = (*ClusterSummaryReconciler).refreshInternalState
	ClusterSummaryCleanMaps                  = (*ClusterSummaryReconciler).cleanMaps
	HandleDeployerError                      = (*ClusterSummaryReconciler).handleDeployerError
	GetFeatureSummaryForFeatureID            = getFeatureSummaryForFeatureID

	GetPatchesFrom = getPatchesFrom
)

var (
	CleanClusterProfiles = (*ClusterPromotionReconciler).cleanClusterProfiles

	GetMainDeploymentClusterProfileLabels = getMainDeploymentClusterProfileLabels

	SetNextReconcileTime = (*ClusterSummaryReconciler).setNextReconcileTime
)

var (
	CreatFeatureHandlerMaps = creatFeatureHandlerMaps
	GetHandlersForFeature   = getHandlersForFeature
	GenericDeploy           = genericDeploy
	GenericUndeploy         = genericUndeploy
	UndeployResources       = undeployResources

	GetEntryKey                          = getEntryKey
	DeployContentOfConfigMap             = deployContentOfConfigMap
	DeployContentOfSecret                = deployContentOfSecret
	DeployContent                        = deployContent
	GetClusterSummaryAdmin               = getClusterSummaryAdmin
	NeedsRemoteAccess                    = needsRemoteAccess
	SkipRemoteAccess                     = skipRemoteAccess
	SkipRemoteAccessToUndeployHelm       = skipRemoteAccessToUndeployHelm
	GetRestConfig                        = getRestConfig
	GetReferenceClient                   = getReferenceClient
	GetReferencedObject                  = getReferencedObject
	GetValuesFrom                        = getValuesFrom
	ValidateClusterSummaryAdmin          = validateClusterSummaryAdmin
	CollectContent                       = collectContent
	CollectReferencedObjects             = collectReferencedObjects
	PartitionCRDsFirst                   = partitionCRDsFirst
	PrepareBundleSettersWithResourceInfo = prepareBundleSettersWithResourceInfo
	PrepareBundleSettersWithHelmInfo     = prepareBundleSettersWithHelmInfo
	UndeployStaleResources               = undeployStaleResources
	GetDeployedGroupVersionKinds         = getDeployedGroupVersionKinds
	GetSecret                            = getSecret
	ReadFiles                            = readFiles
	GetClusterSummaryAnnotationValue     = getClusterSummaryAnnotationValue
	GetClusterAnnotationValue            = getClusterAnnotationValue
	GetClusterScopingAnnotation          = getClusterScopingAnnotation
	AddStaleResourceScopingAnnotations   = addStaleResourceScopingAnnotations

	AdjustNamespace = adjustNamespace

	ResourcesHash                 = resourcesHash
	ResourcesConfiguration        = resourcesConfiguration
	GetResourceRefs               = getResourceRefs
	PersistResourceReportsOnError = persistResourceReportsOnError

	UndeployKustomizeRefs             = undeployKustomizeRefs
	KustomizationHash                 = kustomizationHash
	KustomizationConfiguration        = kustomizationConfiguration
	GetKustomizeReferenceResourceHash = getKustomizeReferenceResourceHash
	GetHashFromRemoteKustomizeURL     = getHashFromRemoteKustomizeURL
	PrepareFileSystem                 = prepareFileSystem
	PrepareFileSystemWithRemoteURL    = prepareFileSystemWithRemoteURL
	ExtractTarGz                      = extractTarGz
	GetHelmChartHash                  = getHelmChartHash
	//nolint: gocritic // getDataSectionHash is generic and needs instantiation
	GetStringDataSectionHash = func(aMap map[string]string) string { return getDataSectionHash(aMap) }
	//nolint: gocritic // getDataSectionHash is generic and needs instantiation
	GetByteDataSectionHash                  = func(aMap map[string][]byte) string { return getDataSectionHash(aMap) }
	InstantiateKustomizeSubstituteValues    = instantiateKustomizeSubstituteValues
	GetKustomizeSubstituteValuesFrom        = getKustomizeSubstituteValuesFrom
	GetKustomizeSubstituteValues            = getKustomizeSubstituteValues
	InstantiateResourceWithSubstituteValues = instantiateResourceWithSubstituteValues

	GetHelmActionInPullMode                  = getHelmActionInPullMode
	RequeueLowerTierChallengers              = requeueLowerTierChallengers
	HelmHash                                 = helmHash
	ShouldInstall                            = shouldInstall
	ShouldUninstall                          = shouldUninstall
	ShouldUpgrade                            = shouldUpgrade
	NeedsRedeployForDrift                    = needsRedeployForDrift
	UpdateChartsInClusterConfiguration       = updateChartsInClusterConfiguration
	RequeueWaitingClusterSummaries           = requeueWaitingClusterSummaries
	UpdateStatusForReferencedHelmReleases    = updateStatusForReferencedHelmReleases
	UpdateStatusForNonReferencedHelmReleases = updateStatusForNonReferencedHelmReleases
	CreateReportForUnmanagedHelmRelease      = createReportForUnmanagedHelmRelease
	UpdateClusterReportWithHelmReports       = updateClusterReportWithHelmReports
	HandleCharts                             = handleCharts
	GetHelmChartValuesHash                   = getHelmChartValuesHash
	GetHelmChartPatchesHash                  = getHelmChartPatchesHash
	GetHelmChartHashes                       = getHelmChartHashes
	GetPatchesHash                           = getPatchesHash
	UpdateValueHashOnHelmChartSummary        = updateValueHashOnHelmChartSummary
	DesiredValuesAreSubset                   = desiredValuesAreSubset
	GetCredentialsAndCAFiles                 = getCredentialsAndCAFiles
	GetInstantiatedChartIdentity             = getInstantiatedChartIdentity
	ChartNameForResourceSummary              = chartNameForResourceSummary
	GetHelmChartAndRepoName                  = getHelmChartAndRepoName
	GetHelmChartValuesFrom                   = getHelmChartValuesFrom
	GetHelmChartInstantiatedValues           = getHelmChartInstantiatedValues
	LocateChartWithTimeout                   = locateChartWithTimeout

	InstantiateTemplateValues = instantiateTemplateValues
	FetchClusterObjects       = fetchClusterObjects

	IsCluterSummaryProvisioned         = isCluterSummaryProvisioned
	IsNamespaced                       = isNamespaced
	RemoveStaleDriftDetectionResources = removeStaleDriftDetectionResources
	StringifyMap                       = stringifyMap
	ParseMapFromString                 = parseMapFromString

	GetTemplateResourceRefHash = getTemplateResourceRefHash
	ExtractWatchedFields       = extractWatchedFields

	SelectorMatchesCluster       = selectorMatchesCluster
	AllMatchingProfilesProcessed = allMatchingProfilesProcessed
	IsProfileFullyProcessed      = isProfileFullyProcessed
)

var (
	ProcessUndeployError = (*ClusterSummaryReconciler).processUndeployError
)

type (
	ReleaseInfo       = releaseInfo
	ReconcileCooldown = reconcileCooldown
	HelmAction        = helmAction
)

const (
	HelmActionInstall   = install
	HelmActionUpgrade   = upgrade
	HelmActionDowngrade = downgrade
	HelmActionUninstall = uninstall

	ClusterAnnotation        = clusterAnnotation
	ClusterSummaryAnnotation = clusterSummaryAnnotation
	DeploymentTypeAnnotation = deploymentTypeAnnotation
)

var (
	GetClusterConfigurationName = getClusterConfigurationName
)

var (
	DeployDebuggingConfigurationCRD                  = deployDebuggingConfigurationCRD
	DeployResourceSummaryCRD                         = deployResourceSummaryCRD
	DeployDriftDetectionCRDs                         = deployDriftDetectionCRDs
	DeployDriftDetectionManagerInCluster             = deployDriftDetectionManagerInCluster
	DeployUnstructuredResources                      = deployUnstructuredResources
	GetAgentFieldManager                             = getAgentFieldManager
	DeployDriftDetectionManagerInManagedCluster      = deployDriftDetectionManagerInManagedCluster
	UpdateDeployedGroupVersionKind                   = updateDeployedGroupVersionKind
	DeployDriftDetectionManagerInManagementCluster   = deployDriftDetectionManagerInManagementCluster
	GetDriftDetectionManagerLabels                   = getDriftDetectionManagerLabels
	RemoveDriftDetectionManagerFromManagementCluster = removeDriftDetectionManagerFromManagementCluster
	GetDriftDetectionNamespaceInMgmtCluster          = getDriftDetectionNamespaceInMgmtCluster
	GetGlobalDriftDetectionManagerPatches            = getGlobalDriftDetectionManagerPatches
	GetAgentWatchNamespaces                          = getAgentWatchNamespaces
	PrepareDriftDetectionManagerYAML                 = prepareDriftDetectionManagerYAML
	PrepareDriftDetectionManagerGroupYAML            = prepareDriftDetectionManagerGroupYAML
	DeployDriftDetectionManagerInGroup               = deployDriftDetectionManagerInGroup
	DeployDriftDetectionManagerOfCluster             = deployDriftDetectionManagerOfCluster
	RemoveClusterFromDriftDetectionManagerGroups     = removeClusterFromDriftDetectionManagerGroups
	GetDriftDetectionManagerPatches                  = getDriftDetectionManagerPatches
	IsDriftDetectionGroupingEnabled                  = isDriftDetectionGroupingEnabled
	IsDriftDetectionGroupDeployment                  = isDriftDetectionGroupDeployment
	RemoveStaleGroupMembers                          = removeStaleGroupMembers
)

const (
	AgentWatchNamespacesAnnotation   = agentWatchNamespacesAnnotation
	DriftDetectionOverrideAnnotation = driftDetectionOverrideAnnotation
)

var (
	CollectResourceSummariesFromCluster   = collectResourceSummariesFromCluster
	CollectAndProcessAllResourceSummaries = collectAndProcessAllResourceSummaries
	IsResourceSummaryInstalledCached      = isResourceSummaryInstalledCached
	SkipCollecting                        = skipCollecting
	ResetResourceSummaryInstalledCache    = func() {
		resourceSummaryInstalledCacheMu.Lock()
		resourceSummaryInstalledCache = make(map[corev1.ObjectReference]bool)
		resourceSummaryInstalledCacheMu.Unlock()
	}
	ProcessResourceSummary = processResourceSummary
	MarkDriftedHelmCharts  = markDriftedHelmCharts
	NewDriftHistory        = newDriftHistory
)

var (
	InitializeManager = initializeManager
)

var (
	GetTemplateResourceName      = getTemplateResourceName
	GetTemplateResourceNamespace = getTemplateResourceNamespace
	CollectTemplateResourceRefs  = collectTemplateResourceRefs
)

var (
	SelectClusters              = selectClusters
	SelectMoreClusters          = selectMoreClusters
	PruneConnectionDownClusters = pruneConnectionDownClusters

	AssignClusters                 = assignClusters
	ListSetConsumers               = listSetConsumers
	GetAssignedClusters            = getAssignedClusters
	SetsAffectedByConsumerUpdate   = setsAffectedByConsumerUpdate
	ConsumerEventHandler           = consumerEventHandler
	ConsumersSetEventHandler       = consumersSetEventHandler
	ErrAssignmentPending           = errAssignmentPending
	AssignmentPendingInfoThreshold = assignmentPendingInfoThreshold
	AssignmentPendingRequeueAfter  = assignmentPendingRequeueAfter
)

var (
	DeplAssociatedClusterExist            = deplAssociatedClusterExist
	RemoveStaleResourceSummary            = removeStaleResourceSummary
	RemoveOwnResourceSummary              = removeOwnResourceSummary
	RemoveDuplicateDriftDetectionManagers = removeDuplicateDriftDetectionManagers
	RemoveDuplicates                      = removeDuplicates
)

var (
	SkipUpgrading                            = skipUpgrading
	IsDriftDetectionManagerDeployedInCluster = isDriftDetectionManagerDeployedInCluster
)

var (
	GetSortedKeys = getSortedKeys
)

var (
	TrackDrifts           = trackDrifts
	TrackMatchingClusters = trackMatchingClusters
	ProgramDeployMetrics  = programDeployMetrics
)

var (
	NeedsCosignVerification     = needsCosignVerification
	NeedsProvenanceVerification = needsProvenanceVerification
	LoadCosignPublicKey         = loadCosignPublicKey
	CreateFileWithKeyring       = createFileWithKeyring
)

var (
	IsCRDEstablished       = isCRDEstablished
	GetCRDObjects          = getCRDObjects
	GetExistingCRDsPolicy  = getExistingCRDsPolicy
	InstallMissingCRDs     = installMissingCRDs
	InstallChartCRDs       = installChartCRDs
	UpgradeCRDs            = upgradeCRDs
	FindRemovedCRDVersions = findRemovedCRDVersions
	WithRestConfig         = withRestConfig
	GetReleaseInfo         = getReleaseInfo
	GetHelmUpgradeClient   = getHelmUpgradeClient
	GetHelmUninstallClient = getHelmUninstallClient
)

type (
	ReferencedObject      = referencedObject
	RegistryClientOptions = registryClientOptions
	RestConfigGetter      = restConfigGetter
)

func NewRestConfigGetter(cfg *rest.Config, namespace string) *RestConfigGetter {
	return &restConfigGetter{config: cfg, namespace: namespace}
}

var (
	UpdateClusterSummaryHelmHashes = updateClusterSummaryHelmHashes
	SetHelmChartsPatchesHash       = setHelmChartsPatchesHash
	GetInitWorkerCount             = getInitWorkerCount
	RunConcurrently                = runConcurrently
	WithInitPassCache              = withInitPassCache
)

const MaxInitWorkers = maxInitWorkers

// SetManagementClusterConfigForTest overrides the cached management cluster rest.Config,
// leaving managementClusterClient untouched, and returns the previous value so a test can
// restore it. Unlike SetManagementClusterAccess, this lets a test break only the config the
// "local" (management cluster) undeploy pass builds its discovery/dynamic clients from,
// without also breaking other code paths (e.g. kubeconfig Secret reads for the "remote" pass)
// that go through managementClusterClient directly.
func SetManagementClusterConfigForTest(config *rest.Config) *rest.Config {
	old := managementClusterConfig
	managementClusterConfig = config
	return old
}

// SetManagementClusterClientForTest overrides the management cluster client, leaving the rest of the
// management cluster access untouched, and returns the previous value so a test can restore it.
func SetManagementClusterClientForTest(c client.Client) client.Client {
	old := managementClusterClient
	managementClusterClient = c
	return old
}

// NewDeploymentContext constructs a deploymentContext for use in tests.
func NewDeploymentContext(
	clusterSummary *configv1beta1.ClusterSummary,
	clusterObjects *currentClusterObjects,
	mgmtResources map[string]*unstructured.Unstructured,
) *deploymentContext {

	return &deploymentContext{
		clusterSummary: clusterSummary,
		clusterObjects: clusterObjects,
		mgmtResources:  mgmtResources,
	}
}

var (
	GetChartApplyHash        = getChartApplyHash
	ShouldSkipApply          = shouldSkipApply
	RecordHelmChartApply     = recordHelmChartApply
	IsApplyTracked           = isApplyTracked
	ConfirmAppliedHelmCharts = confirmAppliedHelmCharts
)

// NewReleaseInfoForApply returns what prepareChartForAgent records on the releaseInfo of a chart
// staged for sveltos-applier.
func NewReleaseInfoForApply(applyHash []byte, skipApply bool) *releaseInfo {
	return &releaseInfo{applyHash: applyHash, skipApply: skipApply}
}

var (
	GetHealthMonitoringName            = getHealthMonitoringName
	GetMonitoringResourceSelectors     = getMonitoringResourceSelectors
	BuildMonitoringHealthCheck         = buildMonitoringHealthCheck
	BuildMonitoringClusterHealthCheck  = buildMonitoringClusterHealthCheck
	QuoteLuaString                     = quoteLuaString
	InstantiateWithLuaScript           = instantiateWithLuaScript
	ReconcileHealthMonitoring          = (*ClusterSummaryReconciler).reconcileHealthMonitoring
	IsReloaderEnabled                  = isReloaderEnabled
	RemoveHealthMonitoring             = (*ClusterSummaryReconciler).removeHealthMonitoring
	DefaultHealthCheckLivenessName     = defaultHealthCheckLivenessName
	HealthMonitoringFlappingEvaluation = healthMonitoringFlappingEvaluations
)

// NewHelmReleases returns helm releases for tests, from "<namespace>/<name>" strings
func NewHelmReleases(namespaceAndNames ...string) []helmRelease {
	releases := make([]helmRelease, 0, len(namespaceAndNames))
	for _, namespaceAndName := range namespaceAndNames {
		parts := strings.SplitN(namespaceAndName, "/", 2)
		releases = append(releases, helmRelease{namespace: parts[0], name: parts[1]})
	}
	return releases
}

// RenderHealthMonitoringLua renders the health monitoring script for tests
func RenderHealthMonitoringLua(ownerKind, ownerName string, releases []helmRelease) string {
	return renderHealthMonitoringLua(&healthMonitoringLuaConfig{
		ownerKind: ownerKind, ownerName: ownerName, helmReleases: releases,
	})
}

// CollectedHelmChartKey identifies a chart the outdated Helm chart check fetches the versions of
type CollectedHelmChartKey struct {
	ChartName      string
	RepositoryName string
	RepositoryURL  string
}

// CollectHelmChartRefs returns, for each chart the ClusterSummaries reference, the names of the
// ClusterSummaries referencing it
func CollectHelmChartRefs(clusterSummaries ...*configv1beta1.ClusterSummary) map[CollectedHelmChartKey][]string {
	refs := map[helmChartKey][]helmChartRef{}
	for i := range clusterSummaries {
		collectHelmChartRefs(clusterSummaries[i], refs, logr.Discard())
	}

	result := map[CollectedHelmChartKey][]string{}
	for key, keyRefs := range refs {
		collectedKey := CollectedHelmChartKey{
			ChartName: key.chartName, RepositoryName: key.repositoryName, RepositoryURL: key.repositoryURL,
		}
		for i := range keyRefs {
			result[collectedKey] = append(result[collectedKey], keyRefs[i].clusterSummaryName)
		}
	}

	return result
}

// HelmChartVersionDiff returns the latest version and the latest patch version of the same minor, as
// strings, empty when there is none
func HelmChartVersionDiff(current string, available []string) (latest, latestPatch string, err error) {
	latestVersion, latestPatchVersion, err := helmChartVersionDiff(current, available)
	if err != nil {
		return "", "", err
	}

	if latestVersion != nil {
		latest = latestVersion.String()
	}
	if latestPatchVersion != nil {
		latestPatch = latestPatchVersion.String()
	}

	return latest, latestPatch, nil
}

// SetResolvedHelmChartIdentity updates the HelmChartSummary of a release after a deployment of
// deployedChartVersion
func SetResolvedHelmChartIdentity(clusterSummary *configv1beta1.ClusterSummary, helmChartSummary *configv1beta1.HelmChartSummary,
	requestedChart *configv1beta1.HelmChart, deployedChartVersion string) {

	currentRelease := &releaseInfo{ChartVersion: deployedChartVersion}
	setResolvedHelmChartIdentity(context.TODO(), nil, clusterSummary, helmChartSummary, requestedChart, currentRelease,
		logr.Discard())
}

// OutdatedHelmChart identifies the outdated_helm_chart series of one Helm release
type OutdatedHelmChart struct {
	ProfileKind      string
	ProfileNamespace string
	ProfileName      string
	ClusterType      string
	ClusterNamespace string
	ClusterName      string
	ChartName        string
	ReleaseNamespace string
	ReleaseName      string
}

func (o *OutdatedHelmChart) metricKey() outdatedHelmChartMetricKey {
	return outdatedHelmChartMetricKey{
		profileKind: o.ProfileKind, profileNamespace: o.ProfileNamespace, profileName: o.ProfileName,
		clusterType: o.ClusterType, clusterNamespace: o.ClusterNamespace, clusterName: o.ClusterName,
		chartName: o.ChartName, releaseNamespace: o.ReleaseNamespace, releaseName: o.ReleaseName,
	}
}

func (o *OutdatedHelmChart) clear() {
	clearOutdatedHelmChart(o.ProfileKind, o.ProfileNamespace, o.ProfileName, o.ClusterType, o.ClusterNamespace,
		o.ClusterName, o.ChartName, o.ReleaseNamespace, o.ReleaseName)
}

// SetOutdatedByPreviousPass leaves the outdated Helm chart check as a previous pass does when it found
// the chart outdated. It returns the function restoring the check.
func SetOutdatedByPreviousPass(chart *OutdatedHelmChart) (restore func()) {
	saved := previouslyOutdatedHelmCharts

	previouslyOutdatedHelmCharts = map[outdatedHelmChartMetricKey]struct{}{chart.metricKey(): {}}
	trackOutdatedHelmChart(chart.ProfileKind, chart.ProfileNamespace, chart.ProfileName, chart.ClusterType,
		chart.ClusterNamespace, chart.ClusterName, chart.ChartName, chart.ReleaseNamespace, chart.ReleaseName,
		logr.Discard())

	return func() {
		previouslyOutdatedHelmCharts = saved
		chart.clear()
	}
}

// CheckOutdatedHelmCharts runs one pass of the outdated Helm chart check
func CheckOutdatedHelmCharts(ctx context.Context, c client.Client) {
	checkOutdatedHelmCharts(ctx, c, logr.Discard())
}

// IsOutdatedHelmChartTracked returns true if the outdated Helm chart check still tracks the chart as outdated
func IsOutdatedHelmChartTracked(chart *OutdatedHelmChart) bool {
	_, tracked := previouslyOutdatedHelmCharts[chart.metricKey()]
	return tracked
}

// IsOutdatedHelmChartExposed returns true if the outdated_helm_chart series of the chart is still exposed
func IsOutdatedHelmChartExposed(chart *OutdatedHelmChart) (bool, error) {
	want := map[string]string{
		metricProfileKindLabel: chart.ProfileKind, metricProfileNamespaceLabel: chart.ProfileNamespace,
		metricProfileNameLabel: chart.ProfileName, metricClusterTypeLabel: chart.ClusterType,
		metricClusterNamespaceLabel: chart.ClusterNamespace, metricClusterNameLabel: chart.ClusterName,
		metricChartNameLabel: chart.ChartName, metricReleaseNamespaceLabel: chart.ReleaseNamespace,
		metricReleaseNameLabel: chart.ReleaseName,
	}

	families, err := metrics.Registry.Gather()
	if err != nil {
		return false, err
	}

	for _, family := range families {
		if family.GetName() != metricNamespace+"_outdated_helm_chart" {
			continue
		}
		for _, metric := range family.GetMetric() {
			matched := 0
			for _, label := range metric.GetLabel() {
				if value, ok := want[label.GetName()]; ok && value == label.GetValue() {
					matched++
				}
			}
			if matched == len(want) {
				return true, nil
			}
		}
	}

	return false, nil
}

// KeyedLock is exposed to tests with an exported Lock.
type KeyedLock = keyedLock

var NewKeyedLock = newKeyedLock

func (k *keyedLock) Lock(ctx context.Context, key string) (unlock func(), err error) {
	return k.lock(ctx, key)
}

var (
	GetManagedClusterServiceAccountNamespace = getManagedClusterServiceAccountNamespace
	GetDynamicResourceInterface              = getDynamicResourceInterface
	IsNamespaceNotFound                      = isNamespaceNotFound
	UpdateResourceCreatingNamespace          = updateResourceCreatingNamespace
	EnableFastSSAUpgrade                     = enableFastSSAUpgrade
	UseParallelApply                         = useParallelApply
	SplitSameKindWaves                       = splitSameKindWaves
	WrapActionConfigSkipReachable            = wrapActionConfigSkipReachable
)

// TestWatcherManager exposes an isolated watcher manager for tests.
type TestWatcherManager struct{ m *manager }

func NewTestWatcherManager() *TestWatcherManager {
	return &TestWatcherManager{m: &manager{
		log:                                     logr.Discard(),
		watchMu:                                 &sync.RWMutex{},
		watchers:                                make(map[schema.GroupVersionKind]context.CancelFunc),
		requestorForMgmtResourcesKustomizeRef:   make(map[schema.GroupVersionKind]*libsveltosset.Set),
		requestorForMgmtResourcesPolicyRef:      make(map[schema.GroupVersionKind]*libsveltosset.Set),
		requestorForTemplateResourceRefs:        make(map[schema.GroupVersionKind]*libsveltosset.Set),
		mgmtResourcesWatchedKustomizeRef:        make(map[corev1.ObjectReference]*libsveltosset.Set),
		mgmtResourcesWatchedPolicyRef:           make(map[corev1.ObjectReference]*libsveltosset.Set),
		templateResourceRefsWatched:             make(map[corev1.ObjectReference]*libsveltosset.Set),
		templateResourceRefsWatchedIgnoreStatus: make(map[corev1.ObjectReference]*libsveltosset.Set),
	}}
}

func (w *TestWatcherManager) RegisterMgmtWatch(gvk schema.GroupVersionKind, resource *corev1.ObjectReference,
	cs *configv1beta1.ClusterSummary, fID libsveltosv1beta1.FeatureID, cancel context.CancelFunc) {

	consumer := &corev1.ObjectReference{
		APIVersion: configv1beta1.GroupVersion.Group,
		Kind:       configv1beta1.ClusterSummaryKind,
		Namespace:  cs.Namespace,
		Name:       cs.Name,
	}
	if cancel != nil {
		w.m.watchers[gvk] = cancel
	}
	w.m.getGVKMapEntryForFeatureID(gvk, fID).Insert(consumer)
	w.m.getResourceMapEntryForFeatureID(resource, fID).Insert(consumer)
}

func (w *TestWatcherManager) StopStaleWatchForMgmtResource(current map[corev1.ObjectReference]bool,
	cs *configv1beta1.ClusterSummary, fID libsveltosv1beta1.FeatureID) {

	w.m.stopStaleWatchForMgmtResource(current, cs, fID)
}

func (w *TestWatcherManager) WatcherState(gvk schema.GroupVersionKind) (watching, hasPolicy, hasKustomize bool) {
	_, watching = w.m.watchers[gvk]
	_, hasPolicy = w.m.requestorForMgmtResourcesPolicyRef[gvk]
	_, hasKustomize = w.m.requestorForMgmtResourcesKustomizeRef[gvk]
	return watching, hasPolicy, hasKustomize
}

// SetConsumer is a ClusterProfile or a Profile referencing a (Cluster)Set
type SetConsumer = setConsumer

// NewSetConsumer returns a SetConsumer for tests, which cannot set the unexported fields
func NewSetConsumer(kind, namespace, name string, creationTimestamp metav1.Time) SetConsumer {
	return setConsumer{kind: kind, namespace: namespace, name: name, creationTimestamp: creationTimestamp}
}

// ClusterAccessChecker is the interface an access checker must implement (tests inject their own)
type ClusterAccessChecker = clusterAccessChecker

var (
	FilterAccessibleClusters         = filterAccessibleClusters
	RestrictClustersToServiceAccount = restrictClustersToServiceAccount
	GetClusterAccessReconcileResult  = getClusterAccessReconcileResult
	GetClusterGroupAndResource       = getClusterGroupAndResource
)

// SetClusterAccessChecker makes controllers use checker to verify what a ServiceAccount can get, and
// returns a function restoring the previous one.
func SetClusterAccessChecker(checker ClusterAccessChecker) (restore func()) {
	clusterAccessCheckerMutex.Lock()
	defer clusterAccessCheckerMutex.Unlock()

	previous := currentClusterAccessCheck
	currentClusterAccessCheck = checker

	return func() {
		clusterAccessCheckerMutex.Lock()
		defer clusterAccessCheckerMutex.Unlock()
		currentClusterAccessCheck = previous
	}
}

// NewSubjectAccessReviewChecker returns the checker asking the kube-apiserver of c
func NewSubjectAccessReviewChecker(c client.Client) ClusterAccessChecker {
	return &subjectAccessReviewChecker{client: c}
}

// NewCachedClusterAccessChecker returns a checker remembering for ttl the answers of checker. now is
// the clock the cache uses.
func NewCachedClusterAccessChecker(checker ClusterAccessChecker, ttl time.Duration,
	now func() time.Time) ClusterAccessChecker {

	cached := newCachedClusterAccessChecker(checker, ttl)
	cached.now = now
	return cached
}
