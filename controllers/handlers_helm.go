/*
Copyright 2022-26. projectsveltos.io. All rights reserved.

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
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"dario.cat/mergo"
	"github.com/Masterminds/semver/v3"
	dockerconfig "github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/config/credentials"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	"github.com/hexops/gotextdiff"
	"github.com/hexops/gotextdiff/myers"
	"github.com/hexops/gotextdiff/span"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"helm.sh/helm/v4/pkg/action"
	chartbase "helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/chart/common"
	chartloader "helm.sh/helm/v4/pkg/chart/loader"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/downloader"
	"helm.sh/helm/v4/pkg/getter"
	"helm.sh/helm/v4/pkg/helmpath"
	"helm.sh/helm/v4/pkg/kube"
	"helm.sh/helm/v4/pkg/registry"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	repo "helm.sh/helm/v4/pkg/repo/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers/chartmanager"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	sveltosotel "github.com/projectsveltos/addon-controller/pkg/otel"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/patcher"
	"github.com/projectsveltos/libsveltos/lib/pullmode"
	libsveltostemplate "github.com/projectsveltos/libsveltos/lib/template"
)

var (
	storage   = repo.File{}
	storageMu sync.Mutex
)

const (
	notInstalledMessage                    = "Not installed yet and action is uninstall"
	defaultMaxHistory                      = 2
	defaultRecoverAfterConsecutiveFailures = 5
	defaultDeletionPropagation             = "background"
	defaultChartVersion                    = "0.1.0"
	conditionStatusTrue                    = "True"
)

type registryClientOptions struct {
	credentialsPath string
	caPath          string
	skipTLSVerify   bool
	plainHTTP       bool
	username        string
	password        string
	hostname        string
}

type releaseInfo struct {
	ReleaseName      string                 `json:"releaseName"`
	ReleaseNamespace string                 `json:"releaseNamespace"`
	Revision         string                 `json:"revision"`
	Updated          metav1.Time            `json:"updated"`
	Status           string                 `json:"status"`
	Chart            string                 `json:"chart"`
	ChartVersion     string                 `json:"chart_version"`
	AppVersion       string                 `json:"app_version"`
	ReleaseLabels    map[string]string      `json:"release_labels"`
	Icon             string                 `json:"icon"`
	Values           map[string]interface{} `json:"values"`
	// FullValues is the coalesced result of chart defaults and user-supplied Config values.
	// Used to check whether Sveltos's desired values are already reflected in the deployed release.
	FullValues  map[string]interface{} `json:"-"`
	ApplyMethod string                 `json:"-"`

	// The two fields below are only set in pull mode, when the chart is staged for sveltos-applier.
	// applyHash is the hash of what is staged for the chart: see getChartApplyHash. Empty when
	// there is nothing to track (DryRun, uninstall).
	applyHash []byte
	// skipApply is true when sveltos-applier has been told not to apply the chart: it is
	// already deployed with this exact content.
	skipApply bool
}

func deployHelmCharts(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant, _ string,
	clusterType libsveltosv1beta1.ClusterType,
	o deployer.Options, logger logr.Logger) (retErr error) {

	ctx, otelSpan := sveltosotel.StartSpan(ctx, "feature.helm.deploy",
		attribute.String("sveltos.cluster", clusterNamespace+"/"+clusterName),
		attribute.String("sveltos.applicant", applicant))
	defer func() { sveltosotel.EndSpan(otelSpan, retErr) }()

	// Get ClusterSummary that requested this
	clusterSummary, remoteClient, err := getClusterSummaryAndClusterClient(ctx, clusterNamespace, applicant, c, logger)
	if err != nil {
		return err
	}

	isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	logger = logger.WithValues("cluster", fmt.Sprintf("%s/%s", clusterNamespace, clusterName))
	logger = logger.WithValues("clusterSummary", clusterSummary.Name)
	logger.V(logs.LogDebug).Info(fmt.Sprintf("deployHelmCharts (pullMode %t)", isPullMode))

	var kubeconfig string
	if !isPullMode {
		adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
		// Kubeconfig Secret read: must bypass any Secret-cache scoping, so use the
		// direct client rather than c.
		remoteRestConfig, restErr := clustercache.GetManager().GetKubernetesRestConfig(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			adminNamespace, adminName, clusterSummary.Spec.ClusterType, logger)
		if restErr != nil {
			return restErr
		}
		if remoteRestConfig != nil {
			ctx = withRestConfig(ctx, remoteRestConfig)
		}
	} else {
		// If SveltosCluster is in pull mode, discard all previous staged resources. Those will be regenerated now.
		err = pullmode.DiscardStagedResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace,
			clusterName, configv1beta1.ClusterSummaryKind, applicant, string(libsveltosv1beta1.FeatureHelm), logger)
		if err != nil {
			return err
		}
	}

	startInMgmtCluster := startDriftDetectionInMgmtCluster(o)
	err = manageDriftDetectionManagerDeploymentForHelm(ctx, c, clusterSummary, clusterNamespace, clusterName, clusterType,
		isPullMode, startInMgmtCluster, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to manage DriftDetectionManager for helm")
		return err
	}

	mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		return err
	}

	if !isPullMode {
		// In pullMode this is validated by the agent
		err = validatePreDeployChecks(ctx, c, clusterSummary, libsveltosv1beta1.FeatureHelm, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to validate preDeployChecks: %v")
			return errors.Wrapf(err, "failed to validate preDeployChecks")
		}
	}

	configurationHash, _ := o.HandlerOptions[configurationHash].([]byte)
	err = handleCharts(ctx, clusterSummary, c, remoteClient, kubeconfig, isPullMode, configurationHash, mgmtResources, logger)
	if err != nil {
		return err
	}

	if isPullMode {
		return nil
	}

	err = postProcessDeployedHelmCharts(ctx, clusterSummary, kubeconfig, mgmtResources, logger)
	if err != nil {
		logger.V(logs.LogDebug).Error(err, "failed to deploy helmCharts")
	}
	return err
}

func postProcessDeployedHelmCharts(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	kubeconfig string, mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) error {

	c := getManagementClusterClient()

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	clusterNamespace := clusterSummary.Spec.ClusterNamespace
	clusterName := clusterSummary.Spec.ClusterName
	clusterType := clusterSummary.Spec.ClusterType

	var helmResources []libsveltosv1beta1.HelmResources
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection ||
		isReloaderEnabled(clusterSummary) {

		var err error
		helmResources, err = collectResourcesFromManagedHelmChartsForDriftDetection(ctx, c, clusterSummary, kubeconfig,
			mgmtResources, logger)
		if err != nil {
			return err
		}
	}

	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection {
		clusterClient, err := getResourceSummaryClient(ctx, clusterNamespace, clusterName, clusterType, logger)
		if err != nil {
			return err
		}

		resourceSummaryNameInfo := getResourceSummaryNameInfo(clusterNamespace, clusterSummary.Name)

		// Deploy resourceSummary
		err = deployer.DeployResourceSummaryInCluster(ctx, clusterClient, resourceSummaryNameInfo, clusterNamespace, clusterName,
			clusterSummary.Name, clusterType, nil, nil, helmResources, clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			logger)
		if err != nil {
			return err
		}
		t := true
		if fs := getFeatureSummaryForFeatureID(clusterSummary, libsveltosv1beta1.FeatureHelm); fs != nil {
			fs.ResourceSummaryDeployed = &t
		}
	}

	profileRef, err := configv1beta1.GetProfileRef(clusterSummary)
	if err != nil {
		return err
	}

	// Update Reloader instance. If ClusterProfile Reloader knob is set to true, sveltos will
	// start a rolling upgrade for all Deployment/StatefulSet/DaemonSet instances deployed by Sveltos
	// in the managed cluster when a mounted ConfigMap/Secret is updated. In order to do so, sveltos-agent
	// needs to be instructed which Deployment/StatefulSet/DaemonSet instances require this behavior.
	// Update corresponding Reloader instance (instance will be deleted if Reloader is set to false)
	resources := clusterops.ConvertHelmResourcesToObjectReference(helmResources)
	err = updateReloaderWithDeployedResources(ctx, clusterSummary, profileRef, libsveltosv1beta1.FeatureHelm,
		resources, !isReloaderEnabled(clusterSummary), logger)
	if err != nil {
		return err
	}

	// Kubeconfig Secret read: must bypass any Secret-cache scoping, so use the
	// direct client rather than c.
	cacheMgr := clustercache.GetManager()
	remoteRestConfig, err := cacheMgr.GetKubernetesRestConfig(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
		adminNamespace, adminName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return err
	}
	referenceClient, err := getReferenceClient(c, clusterSummary)
	if err != nil {
		return err
	}

	return clusterops.ValidateHealthPolicies(ctx, referenceClient, clusterSummary, getSveltosNamespace(), remoteRestConfig,
		clusterSummary.Spec.ClusterProfileSpec.ValidateHealths, libsveltosv1beta1.FeatureHelm, false, logger)
}

func manageDriftDetectionManagerDeploymentForHelm(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode, startInMgmtCluster bool, logger logr.Logger) error {

	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection {
		// Deploy drift detection manager first. Have manager up by the time resourcesummary is created
		err := deployDriftDetectionManagerInCluster(ctx, c, clusterNamespace, clusterName, clusterSummary.Name,
			string(libsveltosv1beta1.FeatureHelm), clusterType, isPullMode, startInMgmtCluster, logger)
		if err != nil {
			return err
		}

		// If SveltosCLuster is in pull mode, do nothing. A knob will notify agent about DriftDetection being set
		// and agent will manage the ResourceSummary life cycle in the managed cluster
		if isPullMode {
			return nil
		}

		clusterClient, err := getResourceSummaryClient(ctx, clusterNamespace, clusterName, clusterType, logger)
		if err != nil {
			return err
		}

		resourceSummaryNameInfo := getResourceSummaryNameInfo(clusterNamespace, clusterSummary.Name)

		// Since we are updating resources to watch for drift, remove helm section in ResourceSummary to eliminate
		// un-needed reconciliation (Sveltos is updating those resources so we don't want drift-detection to think
		// a configuration drift is happening)
		err = deployer.DeployResourceSummaryInCluster(ctx, clusterClient, resourceSummaryNameInfo, clusterNamespace, clusterName,
			clusterSummary.Name, clusterType, nil, nil, []libsveltosv1beta1.HelmResources{}, clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to remove ResourceSummary.")
			return err
		}
	}

	return nil
}

func undeployHelmCharts(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant, _ string,
	clusterType libsveltosv1beta1.ClusterType,
	o deployer.Options, logger logr.Logger) error {

	// Get ClusterSummary that requested this
	clusterSummary := &configv1beta1.ClusterSummary{}
	err := c.Get(ctx, types.NamespacedName{Namespace: clusterNamespace, Name: applicant}, clusterSummary)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	logger = logger.WithValues("cluster", fmt.Sprintf("%s/%s", clusterNamespace, clusterName))
	logger = logger.WithValues("clusterSummary", clusterSummary.Name)
	logger = logger.WithValues("admin", fmt.Sprintf("%s/%s", adminNamespace, adminName))

	isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	if isPullMode {
		mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
		}

		return undeployHelmChartsInPullMode(ctx, c, clusterSummary, mgmtResources, logger)
	}

	skipRemote, err := skipRemoteAccessToUndeployHelm(ctx, getManagementClusterClient(), clusterSummary)
	if err != nil {
		return err
	}

	var kubeconfig string
	if !skipRemote {
		// Kubeconfig Secret read: must bypass any Secret-cache scoping, so use the
		// direct client rather than c.
		remoteRestConfig, restErr := clustercache.GetManager().GetKubernetesRestConfig(ctx, getManagementClusterClient(),
			clusterNamespace, clusterName, adminNamespace, adminName, clusterSummary.Spec.ClusterType, logger)
		if restErr != nil {
			return restErr
		}
		if remoteRestConfig != nil {
			ctx = withRestConfig(ctx, remoteRestConfig)
		}
	}

	mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	}

	err = undeployHelmChartResources(ctx, c, clusterSummary, kubeconfig, mgmtResources, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to undeploy HelmCharts")
	}
	return err
}

// handleProvisionedStatusInPullMode is called when the deployment status of a ClusterSummary's
// Helm feature is Provisioned and the ClusterSummary is being undeployed.
func handleProvisionedStatusInPullMode(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	setters []pullmode.Option, logger logr.Logger) error {

	if isLeavePolicies(clusterSummary, logger) {
		logger.V(logs.LogInfo).Info("ClusterProfile StopMatchingBehavior set to LeavePolicies")
	}

	if err := clearRegisteredChartVersions(ctx, clusterSummary); err != nil {
		return err
	}

	return pullmode.RemoveDeployedResources(ctx, getManagementClusterClient(), clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, configv1beta1.ClusterSummaryKind, clusterSummary.Name,
		string(libsveltosv1beta1.FeatureHelm), logger, setters...)
}

func undeployHelmChartsInPullMode(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("undeployHelmCharts in pullmode")

	// Discard all previous staged resources. Those will be regenerated now.
	err := pullmode.DiscardStagedResourcesForDeployment(ctx, getManagementClusterClient(), clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, configv1beta1.ClusterSummaryKind, clusterSummary.Name,
		string(libsveltosv1beta1.FeatureHelm), logger)
	if err != nil {
		return err
	}

	profileRef, err := configv1beta1.GetProfileRef(clusterSummary)
	if err != nil {
		return err
	}
	setters, err := prepareSetters(ctx, clusterSummary, libsveltosv1beta1.FeatureHelm, profileRef, nil, false, true, logger)
	if err != nil {
		return err
	}

	// If charts have pre/post delete hooks, those need to be deployed. A ConfigurationGroup to deploy those
	// is created. If this does not exist yet assume we still have to deploy those.
	status, err := pullmode.GetDeploymentStatus(ctx, c, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, configv1beta1.ClusterSummaryKind, clusterSummary.Name,
		string(libsveltosv1beta1.FeatureHelm), logger)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			if pullmode.IsActionNotSetToDeploy(err) {
				// CG is already in ActionRemove state — RemoveDeployedResources was called in a previous
				// cycle. processUndeployResultInPullMode monitors completion via GetRemoveStatus and will
				// call TerminateDeploymentTracking once the agent finishes. Nothing to do here.
				return nil
			}
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to GetDeploymentStatus: %v", err))
			return err
		}
	} else {
		// if the status is deployed it means pre/post delete hooks have been deployed. So proceed undeploying
		if status != nil && status.DeploymentStatus != nil && *status.DeploymentStatus == libsveltosv1beta1.FeatureStatusProvisioned {
			return handleProvisionedStatusInPullMode(ctx, clusterSummary, setters, logger)
		} else if status != nil && status.DeploymentStatus != nil && *status.DeploymentStatus == libsveltosv1beta1.FeatureStatusProvisioning {
			logger.V(logs.LogInfo).Info("Applier is handling delete hooks")
			return nil
		} else if status != nil && status.DeploymentStatus != nil && *status.DeploymentStatus == libsveltosv1beta1.FeatureStatusFailed {
			msg := "Applier failed."
			if status.FailureMessage != nil {
				msg += fmt.Sprintf("Failure message: %s", *status.FailureMessage)
			}
			logger.V(logs.LogInfo).Info(msg)
		}
	}

	// Walks all helm charts, if any pre/post delete hook is present, Sveltos asks applier to deploy those
	err = walkAndUndeployHelmChartsInPullMode(ctx, c, clusterSummary, mgmtResources, logger)
	if err != nil {
		return err
	}

	return nil
}

func clearRegisteredChartVersions(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary) error {
	chartManager, err := chartmanager.GetChartManagerInstance(ctx, getManagementClusterClient())
	if err != nil {
		return err
	}
	managedReleases := chartManager.GetManagedHelmReleases(clusterSummary)

	for i := range managedReleases {
		chartManager.UnregisterVersionForChart(clusterSummary.Spec.ClusterNamespace,
			clusterSummary.Spec.ClusterName, managedReleases[i].Namespace, managedReleases[i].Name)
	}

	return nil
}

func walkAndUndeployHelmChartsInPullMode(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) error {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return err
	}

	clusterObjects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to fetch resources")
		return err
	}
	dCtx := &deploymentContext{
		clusterSummary: clusterSummary,
		clusterObjects: clusterObjects,
		mgmtResources:  mgmtResources,
	}

	// If this ClusterSummary is currently managing Helm charts that other ClusterProfiles are also attempting to
	// manage, it should not uninstall them. Instead, it should change its tier to allow the other ClusterProfiles to take
	// over management.
	requeued := false
	for i := range clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		currentChart := &clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]

		instantiatedChart, err := getInstantiatedChartIdentity(ctx, dCtx, currentChart, logger)
		if err != nil {
			return err
		}

		l := logger.WithValues("chart", fmt.Sprintf("%s/%s", instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName))
		l.V(logs.LogDebug).Info(fmt.Sprintf("Undeploying chart: %v", instantiatedChart))

		canManage, err := determineChartOwnership(ctx, c, clusterSummary, instantiatedChart, l)
		if err != nil {
			return err
		}
		if canManage {
			// If another ClusterSummary is queued to manage this chart in this cluster, do not uninstall.
			// Let the other ClusterSummary take it over.
			otherRegisteredClusterSummaries := chartManager.GetRegisteredClusterSummariesForChart(
				clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
				clusterSummary.Spec.ClusterType, instantiatedChart)
			if len(otherRegisteredClusterSummaries) > 1 {
				// Set an artificial high tier. this allows other ClusterSummary to take over the
				// management of helm chart
				logger.V(logs.LogInfo).Info("can manage but other profiles wants to take it over")
				if clusterSummary.Spec.ClusterProfileSpec.Tier != math.MaxInt32 {
					l.V(logs.LogDebug).Info("adjust tier for chart")
					clusterSummary.Spec.ClusterProfileSpec.Tier = math.MaxInt32
					err = c.Update(ctx, clusterSummary)
					if err != nil {
						l.V(logs.LogInfo).Error(err, "Failed to update adjust tier")
						return err
					}
				}

				_, _, err = handleChart(ctx, dCtx, instantiatedChart, "", true, false, l)
				if err != nil {
					l.V(logs.LogInfo).Error(err, "Failed to handle charts after tier adjustment")
					return err
				}

				l.V(logs.LogDebug).Info("unregister as chart manager")
				// Immediately unregister so next inline ClusterSummary can take this over
				chartManager.UnregisterClusterSummaryForChart(clusterSummary, instantiatedChart)

				// Requeue all other ClusterSummaries
				l.V(logs.LogDebug).Info("requeue conflicting clusterSummaries for this chart")
				err = requeueAllOtherClusterSummaries(ctx, c, clusterSummary.Spec.ClusterNamespace,
					otherRegisteredClusterSummaries, l)
				if err != nil {
					// Log but do not abort: the staged CG must still be committed so sveltos-applier
					// sees the MaxInt32 tier and allows challengers to take over.
					l.V(logs.LogInfo).Error(err, "Failed to requeue other ClusterSummaries during conflict resolution")
				}
				requeued = true
			} else {
				l.V(logs.LogDebug).Info("prepare delete hook resources")
				_, _, err = handleChart(ctx, dCtx, instantiatedChart, "", true, false, l)
				if err != nil {
					l.V(logs.LogInfo).Error(err, "Failed to handle chart delete")
					return err
				}
			}
		}
	}

	return finalizeHelmUndeploy(ctx, clusterSummary, mgmtResources, requeued, logger)
}

// finalizeHelmUndeploy commits the staged CG and, when the current ClusterSummary has yielded
// chart ownership, returns HandOverError so sveltos-applier processes the MaxInt32-tier CG before
// any challenger takes over.
func finalizeHelmUndeploy(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, requeued bool, logger logr.Logger) error {

	if requeued {
		msg := "ClusterSummary tier adjusted to yield Helm chart management. Conflicting ClusterSummaries requeued."
		logger.V(logs.LogInfo).Info(msg, "newTier", clusterSummary.Spec.ClusterProfileSpec.Tier)
		// Commit staged resources before returning HandOverError so sveltos-applier receives the CG
		// with the updated MaxInt32 tier. Without this, sveltos-applier never updates owner-tier on
		// the managed resources, blocking challengers from taking over.
		if err := commitStagedResourcesForDeployment(ctx, clusterSummary, nil, mgmtResources, false, logger); err != nil {
			return err
		}
		return &configv1beta1.HandOverError{Message: msg}
	}

	return commitStagedResourcesForDeployment(ctx, clusterSummary, nil, mgmtResources, false, logger)
}

func undeployHelmChartResources(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	kubeconfig string, mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("undeployHelmChartResources")

	err := validatePreDeleteChecks(ctx, clusterSummary, libsveltosv1beta1.FeatureHelm, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "pre delete checks failed")
		return err
	}

	releaseReports, err := uninstallHelmCharts(ctx, c, clusterSummary, kubeconfig, logger)
	if err != nil {
		return err
	}

	err = validatePostDeleteChecks(ctx, clusterSummary, libsveltosv1beta1.FeatureHelm, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "post delete checks failed")
		return err
	}

	// First get the helm releases currently managed and uninstall all the ones
	// not referenced anymore. Only if this operation succeeds, removes all stale
	// helm release registration for this clusterSummary.
	var undeployedReports []configv1beta1.ReleaseReport
	undeployedReports, err = undeployStaleReleases(ctx, c, clusterSummary, kubeconfig, mgmtResources, logger)
	if err != nil {
		return err
	}
	releaseReports = append(releaseReports, undeployedReports...)

	profileRef, err := configv1beta1.GetProfileRef(clusterSummary)
	if err != nil {
		return err
	}

	err = updateReloaderWithDeployedResources(ctx, clusterSummary, profileRef, libsveltosv1beta1.FeatureHelm,
		nil, true, logger)
	if err != nil {
		return err
	}

	isDrynRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
	clean := !clusterSummary.DeletionTimestamp.IsZero()
	err = clusterops.UpdateClusterConfiguration(ctx, c, isDrynRun, clean, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, profileRef, libsveltosv1beta1.FeatureHelm,
		nil, []configv1beta1.Chart{})
	if err != nil {
		return err
	}

	err = updateClusterReportWithHelmReports(ctx, c, clusterSummary, releaseReports)
	if err != nil {
		return err
	}

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return err
	}

	csCopy, err := getClusterSummaryWithInstantiatedCharts(ctx, clusterSummary,
		mgmtResources, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get instantiated charts")
		return err
	}

	// In dry-run mode nothing gets deployed/undeployed. So if this instance used to manage
	// an helm release and it is now not referencing anymore, do not unsubscribe.
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun {
		waiting := chartManager.RemoveStaleRegistrations(csCopy)
		requeueWaitingClusterSummaries(ctx, c, clusterSummary, waiting, logger)
		return nil
	}

	return &configv1beta1.DryRunReconciliationError{}
}

// canUninstallHelmChart verifies whether a ClusterSummary can remove an helm chart.
// A ClusterSummary can only uninstall a Helm chart if it's the designated manager for that chart and no
// other ClusterSummary is attempting to manage it. If another ClusterSummary is trying to take control
// of the same chart, the current ClusterSummary should not uninstall it, allowing the other to assume
// management.
func canUninstallHelmChart(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	instantiatedChart *configv1beta1.HelmChart, logger logr.Logger) (bool, error) {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return false, err
	}

	canManage, err := determineChartOwnership(ctx, c, clusterSummary, instantiatedChart, logger)
	if err != nil {
		return false, err
	}
	if canManage {
		// If another ClusterSummary is queued to manage this chart in this cluster, do not uninstall.
		// Let the other ClusterSummary take it over.
		otherRegisteredClusterSummaries := chartManager.GetRegisteredClusterSummariesForChart(
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			clusterSummary.Spec.ClusterType, instantiatedChart)
		if len(otherRegisteredClusterSummaries) > 1 {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("Requeuing other ClusterSummary for chart %s from repo %s %s)",
				instantiatedChart.ChartName, instantiatedChart.RepositoryURL, instantiatedChart.RepositoryName))

			// Immediately unregister so next inline ClusterSummary can take this over
			chartManager.UnregisterClusterSummaryForChart(clusterSummary, instantiatedChart)
			err = requeueAllOtherClusterSummaries(ctx, c, clusterSummary.Spec.ClusterNamespace,
				otherRegisteredClusterSummaries, logger)
			if err != nil {
				// TODO: Handle errors to prevent bad state. ClusterSummary no longer manage the chart,
				// but no other ClusterSummary instance has been requeued.
				return false, err
			}
			return false, nil
		}
		// No other ClusterSummary is registered yet, but a ClusterProfile/Profile that
		// just started matching this cluster may not have run its reconciler and
		// registered with the chart manager. Wait until every matching profile has
		// fully processed its charts so the len > 1 check above is authoritative.
		allProcessed, err := allMatchingProfilesProcessed(ctx, c, clusterSummary, logger)
		if err != nil {
			return false, err
		}
		if !allProcessed {
			return false, &configv1beta1.WaitForProfileProcessingError{
				Message: fmt.Sprintf("waiting for other profiles to process charts for cluster %s/%s",
					clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName),
			}
		}
		return true, nil
	}

	return false, nil
}

// allMatchingProfilesProcessed returns true when every ClusterProfile and Profile
// (other than the one that owns clusterSummary) that currently matches the cluster
// and declares at least one HelmChart has had its ClusterSummary fully registered
// with the chart manager. "Fully registered" means the ClusterSummary exists and
// GetRegisteredChartsCount equals the number of HelmCharts in the profile spec.
//
// Profiles created after the ClusterSummary's DeletionTimestamp are excluded: they
// were not present when the deletion started, so waiting for them would block
// deletion indefinitely.
func allMatchingProfilesProcessed(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) (bool, error) {

	cluster, err := clusterproxy.GetCluster(ctx, c,
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil // cluster gone, nothing to wait for
		}
		return false, err
	}
	if !cluster.GetDeletionTimestamp().IsZero() {
		// Cluster is being removed (possibly still present for a while, e.g.
		// SveltosCluster.Spec.CleanupGracePeriod). No other ClusterSummary can take
		// over management of a chart on a cluster that is going away, so there is
		// nothing to wait for.
		return true, nil
	}
	clusterLabels := labels.Set(cluster.GetLabels())

	hasDeletionTimestamp := clusterSummary.DeletionTimestamp != nil && !clusterSummary.DeletionTimestamp.IsZero()
	var deletionTime time.Time
	if hasDeletionTimestamp {
		deletionTime = clusterSummary.DeletionTimestamp.Time
	}

	ownerCPName := clusterSummary.Labels[clusterops.ClusterProfileLabelName]
	clusterProfiles := &configv1beta1.ClusterProfileList{}
	if err := c.List(ctx, clusterProfiles); err != nil {
		return false, err
	}
	for i := range clusterProfiles.Items {
		cp := &clusterProfiles.Items[i]
		if cp.Spec.SyncMode == configv1beta1.SyncModeDryRun {
			continue
		}
		processed, err := isClusterProfileProcessed(ctx, c, cp, ownerCPName,
			hasDeletionTimestamp, deletionTime, clusterSummary, clusterLabels, logger)
		if err != nil {
			return false, err
		}
		if !processed {
			return false, nil
		}
	}

	ownerProfileName := clusterSummary.Labels[clusterops.ProfileLabelName]
	profiles := &configv1beta1.ProfileList{}
	if err := c.List(ctx, profiles); err != nil {
		return false, err
	}
	for i := range profiles.Items {
		p := &profiles.Items[i]
		processed, err := isProfileProcessed(ctx, c, p, ownerProfileName,
			hasDeletionTimestamp, deletionTime, clusterSummary, clusterLabels, logger)
		if err != nil {
			return false, err
		}
		if !processed {
			return false, nil
		}
	}

	return true, nil
}

func isClusterProfileProcessed(ctx context.Context, c client.Client,
	cp *configv1beta1.ClusterProfile, ownerName string,
	hasDeletionTimestamp bool, deletionTime time.Time,
	clusterSummary *configv1beta1.ClusterSummary, clusterLabels labels.Set,
	logger logr.Logger) (bool, error) {

	if cp.Name == ownerName || len(cp.Spec.HelmCharts) == 0 {
		return true, nil
	}
	if cp.DeletionTimestamp != nil && !cp.DeletionTimestamp.IsZero() {
		return true, nil
	}
	if hasDeletionTimestamp && cp.CreationTimestamp.After(deletionTime) {
		return true, nil
	}
	if !selectorMatchesCluster(cp.Spec.ClusterSelector, cp.Spec.ClusterRefs, clusterSummary, clusterLabels) {
		return true, nil
	}
	processed, err := isProfileFullyProcessed(ctx, c,
		cp.Name, clusterops.ClusterProfileLabelName, clusterSummary, len(cp.Spec.HelmCharts))
	if err != nil {
		return false, err
	}
	if !processed {
		logger.V(logs.LogInfo).Info(fmt.Sprintf(
			"ClusterProfile %s matches cluster %s/%s but ClusterSummary not fully processed yet",
			cp.Name, clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName))
	}
	return processed, nil
}

func isProfileProcessed(ctx context.Context, c client.Client,
	p *configv1beta1.Profile, ownerName string,
	hasDeletionTimestamp bool, deletionTime time.Time,
	clusterSummary *configv1beta1.ClusterSummary, clusterLabels labels.Set,
	logger logr.Logger) (bool, error) {

	if p.Name == ownerName || len(p.Spec.HelmCharts) == 0 {
		return true, nil
	}
	if p.DeletionTimestamp != nil && !p.DeletionTimestamp.IsZero() {
		return true, nil
	}
	if hasDeletionTimestamp && p.CreationTimestamp.After(deletionTime) {
		return true, nil
	}
	if !selectorMatchesCluster(p.Spec.ClusterSelector, p.Spec.ClusterRefs, clusterSummary, clusterLabels) {
		return true, nil
	}
	processed, err := isProfileFullyProcessed(ctx, c,
		p.Name, clusterops.ProfileLabelName, clusterSummary, len(p.Spec.HelmCharts))
	if err != nil {
		return false, err
	}
	if !processed {
		logger.V(logs.LogInfo).Info(fmt.Sprintf(
			"Profile %s matches cluster %s/%s but ClusterSummary not fully processed yet",
			p.Name, clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName))
	}
	return processed, nil
}

// selectorMatchesCluster returns true if the given selector/clusterRefs currently
// matches the cluster identified by clusterSummary.
func selectorMatchesCluster(clusterSelector libsveltosv1beta1.Selector,
	clusterRefs []corev1.ObjectReference,
	clusterSummary *configv1beta1.ClusterSummary,
	clusterLabels labels.Set) bool {

	selector, err := clusterSelector.ToSelector()
	if err == nil && !selector.Empty() && selector.Matches(clusterLabels) {
		return true
	}
	for _, ref := range clusterRefs {
		if ref.Namespace == clusterSummary.Spec.ClusterNamespace &&
			ref.Name == clusterSummary.Spec.ClusterName {

			return true
		}
	}
	return false
}

// isProfileFullyProcessed returns true if the ClusterSummary owned by the given
// profile for this cluster exists and has registered all its HelmCharts with the
// chart manager (GetRegisteredChartsCount >= expectedCount).
func isProfileFullyProcessed(ctx context.Context, c client.Client,
	profileName, profileLabelKey string,
	clusterSummary *configv1beta1.ClusterSummary,
	expectedCount int) (bool, error) {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return false, err
	}

	csList := &configv1beta1.ClusterSummaryList{}
	if err := c.List(ctx, csList,
		client.InNamespace(clusterSummary.Spec.ClusterNamespace),
		client.MatchingLabels{
			profileLabelKey:                profileName,
			configv1beta1.ClusterNameLabel: clusterSummary.Spec.ClusterName,
			configv1beta1.ClusterTypeLabel: string(clusterSummary.Spec.ClusterType),
		},
	); err != nil {
		return false, err
	}

	// The label filter uniquely identifies at most one ClusterSummary.
	if len(csList.Items) == 0 {
		// ClusterSummary not created yet — profile reconciler hasn't run.
		return false, nil
	}

	// For every profile/cluster pair there is only one clusterSummary
	cs := &csList.Items[0]
	// ignore paused clusterSummary instances
	if annotations.HasPaused(cs) {
		return true, nil
	}
	return chartManager.GetRegisteredChartsCount(cs) >= expectedCount, nil
}

func uninstallHelmCharts(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	kubeconfig string, logger logr.Logger) ([]configv1beta1.ReleaseReport, error) {

	mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return nil, err
	}
	if len(chartManager.GetManagedHelmReleases(clusterSummary)) == 0 {
		chartManager.RemoveAllRegistrations(clusterSummary)
		return nil, nil
	}

	clusterObjects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to fetch resources")
		return nil, err
	}
	dCtx := &deploymentContext{
		clusterSummary: clusterSummary,
		clusterObjects: clusterObjects,
		mgmtResources:  mgmtResources,
	}

	releaseReports := make([]configv1beta1.ReleaseReport, 0)
	// Uninstall in the reverse of install order (handled by walkChartsAndDeploy): a chart
	// installed later in the list may depend on one installed earlier (e.g. a controller on a
	// CRD chart), so tearing the whole profile down should undo that dependency last.
	helmCharts := clusterSummary.Spec.ClusterProfileSpec.HelmCharts
	for i := len(helmCharts) - 1; i >= 0; i-- {
		currentChart := &helmCharts[i]

		instantiatedChart, err := getInstantiatedChartIdentity(ctx, dCtx, currentChart, logger)
		if err != nil {
			return nil, err
		}

		canUninstall, err := canUninstallHelmChart(ctx, c, clusterSummary, instantiatedChart, logger)
		if err != nil {
			return nil, err
		}
		if canUninstall {
			// If StopMatchingBehavior is LeavePolicies, do not uninstall helm charts
			if isLeavePolicies(clusterSummary, logger) {
				logger.V(logs.LogInfo).Info("ClusterProfile StopMatchingBehavior set to LeavePolicies")
			} else {
				credentialsPath, caPath, err := getCredentialsAndCAFiles(ctx, c, clusterSummary, instantiatedChart)
				if err != nil {
					logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to process credentials %v", err))
					return nil, err
				}

				registryOptions := &registryClientOptions{
					credentialsPath: credentialsPath, caPath: caPath,
					skipTLSVerify: getInsecureSkipTLSVerify(instantiatedChart),
					plainHTTP:     getPlainHTTP(instantiatedChart),
				}

				currentRelease, err := getReleaseInfo(ctx, instantiatedChart.ReleaseName, instantiatedChart.ReleaseNamespace,
					kubeconfig, registryOptions, getEnableClientCacheValue(instantiatedChart.Options))
				if err != nil && !errors.Is(err, driver.ErrReleaseNotFound) {
					return nil, err
				}

				if currentRelease != nil && currentRelease.Status != string(releasecommon.StatusUninstalled) {
					// ClusterProfile/Profile deleted or stopped matching this cluster: an admin
					// lifecycle decision, not an internal recovery heuristic. Respect the chart's
					// own hook settings.
					err = doUninstallRelease(ctx, clusterSummary, instantiatedChart, kubeconfig, registryOptions,
						false, logger)
					if err != nil {
						if !errors.Is(err, driver.ErrReleaseNotFound) {
							return nil, err
						}
					}
				}
			}

			releaseReports = append(releaseReports, configv1beta1.ReleaseReport{
				ReleaseNamespace: instantiatedChart.ReleaseNamespace, ReleaseName: instantiatedChart.ReleaseName,
				Action: string(configv1beta1.UninstallHelmAction),
			})
		} else {
			releaseReports = append(releaseReports, configv1beta1.ReleaseReport{
				ReleaseNamespace: instantiatedChart.ReleaseNamespace, ReleaseName: instantiatedChart.ReleaseName,
				Action: string(configv1beta1.NoHelmAction), Message: "Currently managed by another ClusterProfile",
			})
		}
	}

	return releaseReports, nil
}

// helmConfiguration returns the hash of the ClusterSummary HelmCharts. No ReferenceHash is returned: for
// the Helm feature what changed is established comparing with ClusterSummary Status.HelmReleaseSummaries.
func helmConfiguration(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) ([]byte, []configv1beta1.ReferenceHash, error) {

	hash, err := helmHash(ctx, c, clusterSummary, logger)
	return hash, nil, err
}

func helmHash(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) ([]byte, error) {

	config, err := getClusterProfileSpecHash(ctx, clusterSummary, logger)
	if err != nil {
		return nil, err
	}

	h := sha256.New()

	if clusterSummary.Spec.ClusterProfileSpec.HelmCharts == nil {
		return h.Sum(nil), nil
	}

	mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}

	sortedHelmCharts := getSortedHelmCharts(clusterSummary.Spec.ClusterProfileSpec.HelmCharts)

	for i := range sortedHelmCharts {
		currentChart := &sortedHelmCharts[i]
		helmChartHash, err := getHelmChartHash(ctx, c, clusterSummary, currentChart, mgmtResources, logger)
		if err != nil {
			return nil, err
		}

		config += helmChartHash
	}

	for i := range clusterSummary.Spec.ClusterProfileSpec.ValidateHealths {
		h := &clusterSummary.Spec.ClusterProfileSpec.ValidateHealths[i]
		if h.FeatureID == libsveltosv1beta1.FeatureHelm {
			raw, err := json.Marshal(h)
			if err != nil {
				return nil, err
			}

			hash := sha256.Sum256(raw)
			config += hex.EncodeToString((hash[:]))
		}
	}

	h.Write([]byte(config))
	return h.Sum(nil), nil
}

func getHelmChartHash(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	currentChart *configv1beta1.HelmChart, mgmtResources map[string]*unstructured.Unstructured,
	logger logr.Logger) (string, error) {

	config := ""

	raw, err := json.Marshal(*currentChart)
	if err != nil {
		return "", err
	}

	hash := sha256.Sum256(raw)
	config += hex.EncodeToString((hash[:]))

	c, err = getReferenceClient(c, clusterSummary)
	if err != nil {
		return "", err
	}

	clusterNamespace := clusterSummary.Spec.ClusterNamespace
	clusterName := clusterSummary.Spec.ClusterName
	clusterType := clusterSummary.Spec.ClusterType

	if isReferencingFluxSource(currentChart) {
		sourceRef, repoPath, err := getReferencedFluxSourceFromURL(currentChart)
		if err != nil {
			return "", err
		}

		namespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, c,
			clusterNamespace, clusterName, sourceRef.Namespace, clusterType)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to instantiate namespace for %s: %v",
				sourceRef.Namespace, err))
			// Ignore template instantiation error
			return config, nil
		}

		name, err := libsveltostemplate.GetReferenceResourceName(ctx, c,
			clusterNamespace, clusterName, sourceRef.Name, clusterType)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to instantiate name for %s: %v",
				sourceRef.Name, err))
			// Ignore template instantiation error
			return config, nil
		}

		source, err := getSource(ctx, c, namespace, name, sourceRef.Kind)
		if err != nil {
			return "", err
		}
		if source == nil {
			return config, nil
		}
		s := source.(sourcev1.Source)
		if s.GetArtifact() != nil {
			config += s.GetArtifact().Revision
			config += repoPath
		}
	}

	valuesHash, err := getHelmChartInstantiatedValues(ctx, clusterSummary,
		mgmtResources, currentChart, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("failed to get hash from referenced ConfigMap/Secret in ValuesFrom %v", err))
		return "", err
	}
	valuesAsString, err := valuesHash.YAML()
	if err != nil {
		return "", err
	}
	config += valuesAsString

	return config, nil
}

func getHelmRefs(clusterSummary *configv1beta1.ClusterSummary) []configv1beta1.PolicyRef {
	return nil
}

func handleCharts(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary, c, remoteClient client.Client,
	kubeconfig string, isPullMode bool, configurationHash []byte, mgmtResources map[string]*unstructured.Unstructured,
	logger logr.Logger) error {

	var err error
	// Before any helm release, managed by this ClusterSummary, is deployed, update ClusterSummary
	// Status. Order is important. If pod is restarted, it needs to rebuild internal state keeping
	// track of which ClusterSummary was managing which helm release.
	// Here only currently referenced helm releases are considered. If ClusterSummary was managing
	// an helm release and it is not referencing it anymore, such entry will be removed from ClusterSummary.Status
	// only after helm release is successfully undeployed.
	clusterSummary, _, err = updateStatusForReferencedHelmReleases(ctx, c, clusterSummary, mgmtResources, logger)
	if err != nil {
		return err
	}

	clusterObjects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to fetch resources")
		return err
	}
	dCtx := &deploymentContext{
		clusterSummary: clusterSummary,
		clusterObjects: clusterObjects,
		mgmtResources:  mgmtResources,
	}

	releaseReports, chartDeployed, deployError := walkChartsAndDeploy(ctx, c, dCtx, kubeconfig, isPullMode, logger)
	// Even if there is a deployment error do not return just yet. Update various status and clean stale resources.

	// If there was an helm release previous managed by this ClusterSummary and currently not referenced
	// anymore, such helm release has been successfully remove at this point. So
	clusterSummary, err = updateStatusForNonReferencedHelmReleases(ctx, c, dCtx, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("handleCharts failed %v", err))
		return err
	}

	if isPullMode {
		// In DryRun mode, commit staged resources even on error (e.g. helm conflict) so the
		// sveltos-applier agent processes them and populates ClusterReport.HelmResourceReports.
		// No action will be performed by the applier in DryRun except generating the reports.
		if deployError == nil || clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
			if err := commitStagedResourcesForDeployment(ctx, clusterSummary, configurationHash, mgmtResources, true, logger); err != nil {
				return err
			}
		} else {
			_ = pullmode.DiscardStagedResourcesForDeployment(ctx, c, clusterSummary.Spec.ClusterNamespace,
				clusterSummary.Spec.ClusterName, configv1beta1.ClusterSummaryKind, clusterSummary.Name,
				string(libsveltosv1beta1.FeatureHelm), logger)
		}

		// deployError might contain conflicts so continue. So create clusterReports irrespective
		if err := updateClusterReportWithHelmReports(ctx, c, clusterSummary, releaseReports); err != nil {
			return err
		}
	} else {
		// First get the helm releases currently managed and uninstall all the ones
		// not referenced anymore. Only if this operation succeeds, removes all stale
		// helm release registration for this clusterSummary.
		var undeployedReports []configv1beta1.ReleaseReport
		undeployedReports, err = undeployStaleReleases(ctx, c, clusterSummary, kubeconfig, mgmtResources, logger)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("undeployStaleReleases failed %v", err))
			return err
		}
		releaseReports = append(releaseReports, undeployedReports...)
		if clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun {
			chartManager, mgrErr := chartmanager.GetChartManagerInstance(ctx, c)
			if mgrErr != nil {
				return mgrErr
			}

			csCopy, err := getClusterSummaryWithInstantiatedCharts(ctx, clusterSummary,
				mgmtResources, logger)
			if err != nil {
				logger.V(logs.LogInfo).Error(err, "failed to get instantiated charts")
				return err
			}

			waiting := chartManager.RemoveStaleRegistrations(csCopy)
			requeueWaitingClusterSummaries(ctx, c, clusterSummary, waiting, logger)
		}

		err = updateChartsInClusterConfiguration(ctx, c, clusterSummary, chartDeployed, logger)
		if err != nil {
			return err
		}

		err = updateClusterReportWithHelmReports(ctx, c, clusterSummary, releaseReports)
		if err != nil {
			return err
		}
	}
	// In DryRun mode always return an error.
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return &configv1beta1.DryRunReconciliationError{}
	}

	if deployError != nil {
		return deployError
	}

	return nil
}

// chartStepResult carries the outcome of deploying a single Helm chart within the walk loop.
// A nil pointer means the caller should return the accompanying error immediately.
type chartStepResult struct {
	report        *configv1beta1.ReleaseReport
	deployedChart *configv1beta1.Chart
	conflictMsg   string // non-empty when this chart is in conflict (ContinueOnConflict path)
	accumErr      string // non-empty when handleChart failed and ContinueOnError is set
}

// deploySingleChart processes one Helm chart entry from the ClusterSummary spec.
// It returns (nil, err) for any fatal condition that should abort the outer loop,
// or (step, nil) when the outer loop should accumulate the result and continue.
func deploySingleChart(ctx context.Context, c client.Client, dCtx *deploymentContext,
	currentChart *configv1beta1.HelmChart, kubeconfig string, isPullMode bool,
	logger logr.Logger) (*chartStepResult, error) {

	instantiatedChart, err := getInstantiatedChartIdentity(ctx, dCtx, currentChart, logger)
	if err != nil {
		return nil, err
	}

	l := logger.WithValues("chart", fmt.Sprintf("%s/%s", instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName))
	l.V(logs.LogDebug).Info(fmt.Sprintf("Deploying chart: %v", instantiatedChart))

	// Eventual conflicts are already resolved before this method is called
	// So it is safe to call CanManageChart here
	canManage, err := canManageChart(ctx, c, dCtx.clusterSummary, instantiatedChart, logger)
	if err != nil {
		return nil, err
	}

	if !canManage {
		report, err := createReportForUnmanagedHelmRelease(ctx, c, dCtx.clusterSummary, instantiatedChart, logger)
		if err != nil {
			return nil, err
		}
		conflictMsg := generateConflictForHelmChart(ctx, dCtx.clusterSummary, instantiatedChart)
		// error is reported above, in updateStatusForReferencedHelmReleases.
		if dCtx.clusterSummary.Spec.ClusterProfileSpec.ContinueOnConflict ||
			dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {

			return &chartStepResult{report: report, conflictMsg: conflictMsg}, nil
		}
		// for helm chart a conflict is a non retriable error.
		// when profile currently managing the helm chart is removed, all
		// conflicting profiles will be automatically reconciled.
		return nil, &configv1beta1.NonRetriableError{Message: conflictMsg}
	}

	// We are the current manager for this chart. If our tier has risen above a waiting
	// challenger's tier, requeue that challenger and yield immediately — there is no point
	// deploying a chart we are about to hand over. The challenger will call
	// determineChartOwnership on its next reconciliation, win the tier comparison, and
	// requeue us at that point.
	requeued, err := requeueLowerTierChallengers(ctx, c, dCtx.clusterSummary, instantiatedChart, false, l)
	if err != nil {
		return nil, err
	}
	if requeued {
		if isPullMode {
			// In pull mode fall through: stage this chart as part of the normal deploy so
			// sveltos-applier updates OwnerTier on all resources.  The yield check happens
			// after the ConfigurationGroup is marked Provisioned (see proceedDeployingFeature).
		} else {
			return nil, fmt.Errorf("chart %s/%s yielded to lower-tier profile; will re-evaluate ownership after handover",
				instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName)
		}
	}

	// The hashes recorded in the status are taken before handleChart reads the values and patches it
	// deploys. If a ConfigMap or Secret changes while the upgrade is running, the stored hashes are
	// then older than the current ones and the next reconciliation upgrades again. Taking them after
	// the deployment would record a hash for values the release never received, and that change
	// would be lost.
	valueHash, patchesHash, err := getHelmChartHashes(ctx, instantiatedChart, dCtx, logger)

	var currentRelease *releaseInfo
	var report *configv1beta1.ReleaseReport
	if err == nil {
		// A chart staged because it yielded to a lower tier profile must always be applied: applying it is
		// how sveltos-applier updates the owner tier on its resources.
		currentRelease, report, err = handleChart(ctx, dCtx, instantiatedChart, kubeconfig, isPullMode, !requeued, logger)
	}
	setHelmFailureMessageOnHelmChartSummary(dCtx.clusterSummary, instantiatedChart, err)
	if err != nil {
		err = fmt.Errorf("chart=%s, releaseNamespace=%s, releaseName=%s: %w",
			instantiatedChart.ChartName, instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName, err)
		if dCtx.clusterSummary.Spec.ClusterProfileSpec.ContinueOnError {
			return &chartStepResult{accumErr: err.Error() + "\n"}, nil
		}
		return nil, err
	}

	err = updateValueHashOnHelmChartSummary(ctx, instantiatedChart, currentRelease, valueHash, patchesHash, dCtx, logger)
	if err != nil {
		return nil, err
	}

	step := &chartStepResult{report: report}
	if currentRelease != nil {
		if valueHash != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("release %s/%s (version %s) (value hash %x) status: %s",
				currentRelease.ReleaseNamespace, currentRelease.ReleaseName, currentRelease.ChartVersion,
				valueHash, currentRelease.Status))
		} else {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("release %s/%s (version %s) status: %s",
				currentRelease.ReleaseNamespace, currentRelease.ReleaseName, currentRelease.ChartVersion,
				currentRelease.Status))
		}
		if currentRelease.Status == releasecommon.StatusDeployed.String() {
			// Deployed chart is used for updating ClusterConfiguration. There is no ClusterConfiguration
			// for mgmt cluster
			step.deployedChart = &configv1beta1.Chart{
				RepoURL:         instantiatedChart.RepositoryURL,
				Namespace:       currentRelease.ReleaseNamespace,
				ReleaseName:     currentRelease.ReleaseName,
				ChartVersion:    currentRelease.ChartVersion,
				AppVersion:      currentRelease.AppVersion,
				LastAppliedTime: &currentRelease.Updated,
				Icon:            currentRelease.Icon,
			}
		}
	}

	return step, nil
}

// walkChartsAndDeploy walks all referenced helm charts. Deploys (install or upgrade) any chart
// this clusterSummary is registered to manage.
func walkChartsAndDeploy(ctx context.Context, c client.Client, dCtx *deploymentContext,
	kubeconfig string, isPullMode bool, logger logr.Logger) ([]configv1beta1.ReleaseReport, []configv1beta1.Chart, error) {

	errorMsg := ""
	conflictErrorMessage := ""
	releaseReports := make([]configv1beta1.ReleaseReport, 0, len(dCtx.clusterSummary.Spec.ClusterProfileSpec.HelmCharts))
	chartDeployed := make([]configv1beta1.Chart, 0, len(dCtx.clusterSummary.Spec.ClusterProfileSpec.HelmCharts))

	for i := range dCtx.clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		currentChart := &dCtx.clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]
		step, err := deploySingleChart(ctx, c, dCtx, currentChart, kubeconfig, isPullMode, logger)
		if err != nil {
			return releaseReports, chartDeployed, err
		}
		if step.report != nil {
			releaseReports = append(releaseReports, *step.report)
		}
		if step.deployedChart != nil {
			chartDeployed = append(chartDeployed, *step.deployedChart)
		}
		conflictErrorMessage += step.conflictMsg
		errorMsg += step.accumErr
	}

	// This has to come before conflictErrorMessage as conflictErrorMessage is not retriable
	// while any other generic error is
	if errorMsg != "" {
		return releaseReports, chartDeployed, fmt.Errorf("%s", errorMsg)
	}

	if conflictErrorMessage != "" {
		// for helm chart a conflict is a non retriable error.
		// when profile currently managing the helm chart is removed, all
		// conflicting profiles will be automatically reconciled.
		return releaseReports, chartDeployed, &configv1beta1.NonRetriableError{Message: conflictErrorMessage}
	}

	return releaseReports, chartDeployed, nil
}

func setHelmFailureMessageOnHelmChartSummary(clusterSummary *configv1beta1.ClusterSummary,
	instantiatedChart *configv1beta1.HelmChart, err error) {

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		hr := &clusterSummary.Status.HelmReleaseSummaries[i]
		if hr.ReleaseNamespace == instantiatedChart.ReleaseNamespace &&
			hr.ReleaseName == instantiatedChart.ReleaseName {

			if err == nil {
				clusterSummary.Status.HelmReleaseSummaries[i].FailureMessage = nil
			} else {
				failureMessage := err.Error()
				clusterSummary.Status.HelmReleaseSummaries[i].FailureMessage = &failureMessage
			}
			return
		}
	}
}

// getFailureMessageFromHelmChartSummary returns the failureMessage stored for this chart
// in the ClusterSummary
func getFailureMessageFromHelmChartSummary(requestedChart *configv1beta1.HelmChart,
	clusterSummary *configv1beta1.ClusterSummary) *string {

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		rs := &clusterSummary.Status.HelmReleaseSummaries[i]
		if rs.ReleaseName == requestedChart.ReleaseName &&
			rs.ReleaseNamespace == requestedChart.ReleaseNamespace {

			return rs.FailureMessage
		}
	}

	return nil
}

// getValuesHashFromHelmChartSummary returns the valueHash stored for this chart
// in the ClusterSummary
func getValuesHashFromHelmChartSummary(requestedChart *configv1beta1.HelmChart,
	clusterSummary *configv1beta1.ClusterSummary) []byte {

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		rs := &clusterSummary.Status.HelmReleaseSummaries[i]
		if rs.ReleaseName == requestedChart.ReleaseName &&
			rs.ReleaseNamespace == requestedChart.ReleaseNamespace {

			return rs.ValuesHash
		}
	}

	return nil
}

// getNeedsRedeployFromHelmChartSummary returns the NeedsRedeploy flag stored for this chart in
// clusterSummary. buildReferencedHelmReleaseSummaries rebuilds Status.HelmReleaseSummaries from
// scratch on every reconcile, before shouldUpgrade ever runs, so NeedsRedeploy (set by
// markDriftedHelmCharts when drift-detection reports this chart changed out of band) must be
// carried forward explicitly here, the same way ValuesHash already is, or it gets silently reset
// to false before shouldUpgrade gets a chance to read it.
func getNeedsRedeployFromHelmChartSummary(requestedChart *configv1beta1.HelmChart,
	clusterSummary *configv1beta1.ClusterSummary) bool {

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		rs := &clusterSummary.Status.HelmReleaseSummaries[i]
		if rs.ReleaseName == requestedChart.ReleaseName &&
			rs.ReleaseNamespace == requestedChart.ReleaseNamespace {

			return rs.NeedsRedeploy
		}
	}

	return false
}

// getPatchesHashFromHelmChartSummary returns the patchesHash stored for this chart
// in the ClusterSummary
func getPatchesHashFromHelmChartSummary(requestedChart *configv1beta1.HelmChart,
	clusterSummary *configv1beta1.ClusterSummary) []byte {

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		rs := &clusterSummary.Status.HelmReleaseSummaries[i]
		if rs.ReleaseName == requestedChart.ReleaseName &&
			rs.ReleaseNamespace == requestedChart.ReleaseNamespace {

			return rs.PatchesHash
		}
	}

	return nil
}

func generateConflictForHelmChart(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	instantiatedChart *configv1beta1.HelmChart) string {

	c := getManagementClusterClient()

	message := fmt.Sprintf("cannot manage chart %s/%s.",
		instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName)
	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return message
	}

	var managerName string
	managerName, err = chartManager.GetManagerForChart(clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, instantiatedChart)
	if err != nil {
		return message
	}
	message += fmt.Sprintf(" ClusterSummary %s managing it.\n", managerName)
	return message
}

// determineChartOwnership determines whether the provided cluster summary (`claimingHelmManager`) has the authority to manage
// the given Helm chart (`currentChart`).
//
// It achieves this by first checking if any other cluster summary is currently responsible for managing the chart.
// If no other manager exists, then this cluster summary is eligible and the function returns true.
//
// However, if another cluster summary is already managing the chart, a tier-based comparison is performed to determine
// which cluster summary has higher ownership priority.
// The cluster summary with the higher tier level is authorized to manage the chart.
//
// If this cluster summary wins the ownership competition, the previously managing cluster summary is re-queued for
// reconciliation to ensure it updates its state.
func determineChartOwnership(ctx context.Context, c client.Client, claimingHelmManager *configv1beta1.ClusterSummary,
	instantiatedChart *configv1beta1.HelmChart, logger logr.Logger) (canManage bool, err error) {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return false, err
	}

	l := logger.WithValues("release", fmt.Sprintf("%s:%s",
		instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName))

	if !chartManager.CanManageChart(claimingHelmManager, instantiatedChart) {
		// Another ClusterSummay is already managing this chart. Get the:
		// 1. ClusterSummary managing the chart
		// 2. Use the ClusterSummary's tiers to decide who should managed it
		l.V(logs.LogDebug).Info("conflict detected")
		clusterSummaryManaging, err := chartManager.GetManagerForChart(claimingHelmManager.Spec.ClusterNamespace, claimingHelmManager.Spec.ClusterName,
			claimingHelmManager.Spec.ClusterType, instantiatedChart)
		if err != nil {
			return false, err
		}

		currentHelmManager := &configv1beta1.ClusterSummary{}
		err = c.Get(ctx, types.NamespacedName{Namespace: claimingHelmManager.Spec.ClusterNamespace, Name: clusterSummaryManaging}, currentHelmManager)
		if err != nil {
			l.V(logs.LogDebug).Info(fmt.Sprintf("failed to fetch ClusterSummary %s/%s currently managing the chart",
				claimingHelmManager.Spec.ClusterNamespace, clusterSummaryManaging))
			return false, err
		}

		if deployer.HasHigherOwnershipPriority(currentHelmManager.Spec.ClusterProfileSpec.Tier, claimingHelmManager.Spec.ClusterProfileSpec.Tier) ||
			isChartTransitioningFrom(currentHelmManager, claimingHelmManager) {

			if claimingHelmManager.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
				return true, nil
			}
			// New ClusterSummary is taking over managing this chart. So reset helmReleaseSummaries for this chart
			// This needs to happen immediately. helmReleaseSummaries are used by Sveltos to rebuild list of which
			// clusterSummary is managing an helm chart if pod restarts
			err = resetHelmReleaseSummaries(ctx, c, currentHelmManager, instantiatedChart, logger)
			if err != nil {
				return false, err
			}
			// Reset Status of the ClusterSummary previously managing this resource
			err = requeueClusterSummary(ctx, c, libsveltosv1beta1.FeatureHelm, currentHelmManager, logger)
			if err != nil {
				return false, err
			}
			// Set current ClusterSummary as the new manager
			chartManager.SetManagerForChart(claimingHelmManager, instantiatedChart)
			return true, nil
		}
		return false, nil
	}

	return true, nil
}

func resetHelmReleaseSummaries(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	currentChart *configv1beta1.HelmChart, logger logr.Logger) error {

	for i := range clusterSummary.Status.HelmReleaseSummaries {
		hr := clusterSummary.Status.HelmReleaseSummaries[i]
		if hr.ReleaseNamespace == currentChart.ReleaseNamespace &&
			hr.ReleaseName == currentChart.ReleaseName {

			logger.V(logs.LogDebug).Info("removing entry for chart %s/%s in ClusterSummary..Status.HelmReleaseSummaries %s/%s",
				currentChart.ReleaseNamespace, currentChart.ReleaseName, clusterSummary.Namespace, clusterSummary.Name)
			length := len(clusterSummary.Status.HelmReleaseSummaries)
			if i < length-1 {
				clusterSummary.Status.HelmReleaseSummaries[i] = clusterSummary.Status.HelmReleaseSummaries[length-1]
			}
			clusterSummary.Status.HelmReleaseSummaries = clusterSummary.Status.HelmReleaseSummaries[:length-1]
			break
		}
	}

	return c.Status().Update(ctx, clusterSummary)
}

func handleInstall(ctx context.Context, dCtx *deploymentContext,
	currentChart *configv1beta1.HelmChart, kubeconfig string,
	registryOptions *registryClientOptions, isPullMode, templateOnly bool, logger logr.Logger,
) (*releasev1.Release, *configv1beta1.ReleaseReport, error) {

	logger.V(logs.LogDebug).Info("install helm release")

	recoverAfter := getRecoverAfterConsecutiveFailuresValue(currentChart.Options)

	if !isPullMode {
		if fs := getFeatureSummaryForFeatureID(dCtx.clusterSummary, libsveltosv1beta1.FeatureHelm); fs != nil {
			if fs.ConsecutiveFailures%recoverAfter == 0 && fs.FailureMessage != nil {
				// Internal recovery heuristic, not an admin decision: nothing validated that
				// this release's recorded Hooks reflect what Sveltos itself last deployed, so
				// they must not run. See getHelmUninstallClient.
				err := doUninstallRelease(ctx, dCtx.clusterSummary, currentChart, kubeconfig, registryOptions,
					true, logger)
				if err != nil {
					// Ignore release not found error
					if errors.Is(err, driver.ErrReleaseNotFound) || strings.Contains(err.Error(), "release: not found") {
						logger.V(logs.LogInfo).Info("Release not found, ignoring error")
					} else {
						logger.V(logs.LogInfo).Info(fmt.Sprintf("handleInstall failed %v", err))
						return nil, nil, err
					}
				}
			}
		}
	}

	var report *configv1beta1.ReleaseReport

	helmRelease, err := doInstallRelease(ctx, dCtx, currentChart, kubeconfig, registryOptions, templateOnly, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("doInstallRelease error %v", err))
		return nil, nil, err
	}
	report = &configv1beta1.ReleaseReport{
		ReleaseNamespace: currentChart.ReleaseNamespace, ReleaseName: currentChart.ReleaseName,
		ChartVersion: currentChart.ChartVersion, Action: string(configv1beta1.InstallHelmAction),
	}
	return helmRelease, report, nil
}

func handleUpgrade(ctx context.Context, dCtx *deploymentContext,
	currentChart *configv1beta1.HelmChart,
	currentRelease *releaseInfo, kubeconfig string, registryOptions *registryClientOptions,
	logger logr.Logger) (*releasev1.Release, *configv1beta1.ReleaseReport, error) {

	var report *configv1beta1.ReleaseReport
	logger.V(logs.LogDebug).Info("upgrade helm release")
	helmRelease, err := doUpgradeRelease(ctx, dCtx, currentChart, currentRelease.ApplyMethod, kubeconfig, registryOptions, logger)
	if err != nil {
		return nil, nil, err
	}

	var message string
	current, err := semver.NewVersion(currentRelease.ChartVersion)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("chartVersion: %s failed to get semantic version. Err: %v",
			currentRelease.ChartVersion, err))
		return helmRelease, nil, err
	}
	expected, err := semver.NewVersion(currentChart.ChartVersion)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("currentVersion: %s failed to get semantic version. Err: %v",
			currentChart.ChartVersion, err))
		return helmRelease, nil, err
	}
	if current.Compare(expected) != 0 {
		message = fmt.Sprintf("Current version: %q. Would move to version: %q",
			currentRelease.ChartVersion, currentChart.ChartVersion)
	} else {
		message = fmt.Sprintf("No op, already at version: %s", currentRelease.ChartVersion)
	}
	report = &configv1beta1.ReleaseReport{
		ReleaseNamespace: currentChart.ReleaseNamespace, ReleaseName: currentChart.ReleaseName,
		ChartVersion: currentChart.ChartVersion, Action: string(configv1beta1.UpgradeHelmAction),
		Message: message,
	}
	return helmRelease, report, nil
}

func handleUninstall(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	currentChart *configv1beta1.HelmChart, kubeconfig string, registryOptions *registryClientOptions,
	logger logr.Logger) (*configv1beta1.ReleaseReport, error) {

	var report *configv1beta1.ReleaseReport
	logger.V(logs.LogDebug).Info("uninstall helm release")
	// Explicit HelmChartActionUninstall: an admin decision. Respect the chart's own hook settings.
	err := doUninstallRelease(ctx, clusterSummary, currentChart, kubeconfig, registryOptions, false, logger)
	if err != nil {
		return nil, err
	}
	report = &configv1beta1.ReleaseReport{
		ReleaseNamespace: currentChart.ReleaseNamespace, ReleaseName: currentChart.ReleaseName,
		Action: string(configv1beta1.UninstallHelmAction),
	}
	return report, nil
}

func createRegistryClientOptions(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	currentChart *configv1beta1.HelmChart, logger logr.Logger) (*registryClientOptions, error) {

	registryOptions := &registryClientOptions{}
	if currentChart.RegistryCredentialsConfig == nil {
		return registryOptions, nil
	}

	credentialsPath, caPath, err := getCredentialsAndCAFiles(ctx, getManagementClusterClient(), clusterSummary,
		currentChart)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to process credentials %v", err))
		return registryOptions, err
	}

	registryOptions.credentialsPath = credentialsPath
	registryOptions.caPath = caPath
	registryOptions.plainHTTP = getPlainHTTP(currentChart)
	registryOptions.skipTLSVerify = getInsecureSkipTLSVerify(currentChart)

	parsedURL, err := url.Parse(currentChart.RepositoryURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse registry URL '%s': %w", currentChart.RepositoryURL, err)
	}
	registryOptions.hostname = parsedURL.Host

	if currentChart.RegistryCredentialsConfig.CredentialsSecretRef != nil {
		credentialSecretNamespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			currentChart.RegistryCredentialsConfig.CredentialsSecretRef.Namespace, clusterSummary.Spec.ClusterType)
		if err != nil {
			return nil, err
		}

		referenceClient, err := getReferenceClient(getManagementClusterClient(), clusterSummary)
		if err != nil {
			return registryOptions, err
		}

		secret := &corev1.Secret{}
		err = referenceClient.Get(ctx,
			types.NamespacedName{
				Namespace: credentialSecretNamespace,
				Name:      currentChart.RegistryCredentialsConfig.CredentialsSecretRef.Name,
			},
			secret)
		if err != nil {
			return registryOptions, err
		}

		username, password, err := getUsernameAndPasswordFromSecret(parsedURL.Host, secret)
		if err != nil {
			return registryOptions, err
		}

		registryOptions.username = username
		registryOptions.password = password
	}

	return registryOptions, nil
}

// allowSkipApply is only used in pull mode: when false, sveltos-applier is always asked to apply the chart.
func handleChart(ctx context.Context, dCtx *deploymentContext,
	instantiatedChart *configv1beta1.HelmChart,
	kubeconfig string, isPullMode, allowSkipApply bool, logger logr.Logger) (*releaseInfo, *configv1beta1.ReleaseReport, error) {

	registryOptions, err := createRegistryClientOptions(ctx, dCtx.clusterSummary, instantiatedChart, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to parse credentials info: %v", err))
		return nil, nil, err
	}

	if registryOptions.credentialsPath != "" {
		defer os.Remove(registryOptions.credentialsPath)
	}
	if registryOptions.caPath != "" {
		defer os.Remove(registryOptions.caPath)
	}

	logger = logger.WithValues("releaseNamespace", instantiatedChart.ReleaseNamespace, "releaseName",
		instantiatedChart.ReleaseName, "version", instantiatedChart.ChartVersion)

	if instantiatedChart.RegistryCredentialsConfig != nil &&
		instantiatedChart.RegistryCredentialsConfig.CredentialsSecretRef != nil {

		err = doLogin(registryOptions, instantiatedChart.ReleaseNamespace, instantiatedChart.RepositoryURL)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to login %v", err))
			return nil, nil, err
		}
	}

	if isPullMode {
		releaseInfo, releaseReport, err := prepareChartForAgent(ctx, dCtx, instantiatedChart,
			registryOptions, allowSkipApply, logger)
		if err != nil {
			return nil, nil, err
		}
		chartManager, err := chartmanager.GetChartManagerInstance(ctx, getManagementClusterClient())
		if err != nil {
			return nil, nil, err
		}
		chartManager.RegisterVersionForChart(dCtx.clusterSummary.Spec.ClusterNamespace, dCtx.clusterSummary.Spec.ClusterName,
			instantiatedChart)

		return releaseInfo, releaseReport, nil
	}

	return deployHelmChart(ctx, dCtx, instantiatedChart, kubeconfig, registryOptions, logger)
}

func deployHelmChart(ctx context.Context, dCtx *deploymentContext,
	instantiatedChart *configv1beta1.HelmChart,
	kubeconfig string, registryOptions *registryClientOptions, logger logr.Logger,
) (*releaseInfo, *configv1beta1.ReleaseReport, error) {

	currentRelease, err := getReleaseInfo(ctx, instantiatedChart.ReleaseName,
		instantiatedChart.ReleaseNamespace, kubeconfig, registryOptions,
		getEnableClientCacheValue(instantiatedChart.Options))
	if err != nil && !errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, nil, err
	}
	var report *configv1beta1.ReleaseReport
	deployed := false

	if shouldInstall(currentRelease, instantiatedChart) {
		_, report, err = handleInstall(ctx, dCtx, instantiatedChart, kubeconfig,
			registryOptions, false, false, logger)
		if err != nil {
			return nil, nil, err
		}
		deployed = true
	} else if shouldUpgrade(ctx, currentRelease, instantiatedChart, dCtx, logger) {
		_, report, err = handleUpgrade(ctx, dCtx, instantiatedChart, currentRelease, kubeconfig,
			registryOptions, logger)
		if err != nil {
			return nil, nil, err
		}
		deployed = true
	} else if shouldUninstall(currentRelease, instantiatedChart) {
		report, err = handleUninstall(ctx, dCtx.clusterSummary, instantiatedChart, kubeconfig, registryOptions, logger)
		if err != nil {
			return nil, nil, err
		}
		report.ChartVersion = currentRelease.ChartVersion
	} else if currentRelease == nil {
		logger.V(logs.LogDebug).Info("no action for helm release")
		report = &configv1beta1.ReleaseReport{
			ReleaseNamespace: instantiatedChart.ReleaseNamespace, ReleaseName: instantiatedChart.ReleaseName,
			ChartVersion: instantiatedChart.ChartVersion, Action: string(configv1beta1.NoHelmAction),
		}
		report.Message = notInstalledMessage
	} else {
		logger.V(logs.LogDebug).Info("no action for helm release")

		report, err = generateReportForSameVersion(ctx, currentRelease.Values, dCtx,
			instantiatedChart, kubeconfig, registryOptions, logger)
		if err != nil {
			return nil, nil, err
		}
	}

	if deployed && getRunTestsValue(instantiatedChart.Options) &&
		dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun {

		err = runHelmTests(ctx, instantiatedChart, kubeconfig, registryOptions, logger)
		if err != nil {
			return nil, nil, err
		}
	}

	currentRelease, err = getReleaseInfo(ctx, instantiatedChart.ReleaseName, instantiatedChart.ReleaseNamespace,
		kubeconfig, registryOptions, getEnableClientCacheValue(instantiatedChart.Options))
	if err != nil && !errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, nil, err
	}

	return currentRelease, report, nil
}

// repoAddOrUpdate adds/updates repo with given name and url
func repoAddOrUpdate(settings *cli.EnvSettings, name, repoURL string, registryOptions *registryClientOptions,
	logger logr.Logger) error {

	logger = logger.WithValues("repoURL", repoURL, "repoName", name)

	entry := &repo.Entry{Name: name, URL: repoURL, Username: registryOptions.username, Password: registryOptions.password,
		InsecureSkipTLSVerify: registryOptions.skipTLSVerify}
	chartRepo, err := repo.NewChartRepository(entry, getter.All(settings))
	if err != nil {
		return err
	}

	chartRepo.CachePath = settings.RepositoryCache

	storageMu.Lock()
	has := storage.Has(entry.Name)
	storageMu.Unlock()

	if has {
		logger.V(logs.LogDebug).Info("repository name already exists")
		return nil
	}

	if !registry.IsOCI(entry.URL) {
		logger.V(logs.LogInfo).Info("non OCI. Download index file.")
		type downloadResult struct{ err error }
		done := make(chan downloadResult, 1)
		go func() {
			_, e := chartRepo.DownloadIndexFile()
			done <- downloadResult{e}
		}()
		const indexDownloadTimeout = 90 * time.Second
		select {
		case r := <-done:
			if r.err != nil {
				logger.V(logs.LogDebug).Info(
					fmt.Sprintf("Failed to download repository index: %v", r.err))
				return r.err
			}
		case <-time.After(indexDownloadTimeout):
			return fmt.Errorf("timed out downloading index for repository %s", repoURL)
		}
	}

	storageMu.Lock()
	storage.Update(entry)
	const permissions = 0o644
	err = storage.WriteFile(settings.RepositoryConfig, permissions)
	storageMu.Unlock()
	if err != nil {
		return err
	}

	return nil
}

func getChartVersion(requestedChart *configv1beta1.HelmChart, chartRequested chartbase.Charter) string {
	if requestedChart.ChartVersion == "" && isReferencingFluxSource(requestedChart) {
		if ac, err := chartbase.NewAccessor(chartRequested); err == nil {
			if meta := ac.MetadataAsMap(); meta != nil {
				if appVersion, ok := meta["AppVersion"].(string); ok {
					return appVersion
				}
			}
		}
	}

	return requestedChart.ChartVersion
}

// installRelease installs helm release in the Cluster.
// No action in DryRun mode.
func installRelease(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary, settings *cli.EnvSettings,
	requestedChart *configv1beta1.HelmChart, kubeconfig string, registryOptions *registryClientOptions,
	values map[string]interface{}, mgmtResources map[string]*unstructured.Unstructured, templateOnly bool, logger logr.Logger,
) (*releasev1.Release, error) {

	if !isReferencingFluxSource(requestedChart) && requestedChart.ChartName == "" {
		return nil, fmt.Errorf("chart name can not be empty")
	}

	logger = logger.WithValues("release", requestedChart.ReleaseName, "releaseNamespace",
		requestedChart.ReleaseNamespace, "chart", requestedChart.ChartName, "chartVersion", requestedChart.ChartVersion)

	tmpDir, chartName, repoURL, err := getHelmChartAndRepoName(ctx, clusterSummary, requestedChart, logger)
	if err != nil {
		return nil, err
	}

	if tmpDir != "" {
		defer os.RemoveAll(tmpDir)
		chartName = filepath.Join(tmpDir, chartName)
	}

	if needsCosignVerification(requestedChart) {
		if verifyErr := verifyCosignSignature(ctx, requestedChart, chartName, clusterSummary, logger); verifyErr != nil {
			return nil, verifyErr
		}
	}

	logger = logger.WithValues("repositoryURL", repoURL, "chart", chartName,
		"credentials", registryOptions.credentialsPath, "ca",
		registryOptions.caPath, "insecure", registryOptions.skipTLSVerify)
	logger.V(logs.LogDebug).Info("installing release")

	patches, err := instantiatedPatches(ctx, clusterSummary, requestedChart.ChartName, mgmtResources, logger)
	if err != nil {
		return nil, err
	}

	installClient, err := getHelmInstallClient(ctx, requestedChart, kubeconfig, registryOptions, patches,
		templateOnly, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get helm install client: %v", err))
		return nil, err
	}

	if needsProvenanceVerification(requestedChart) {
		keyringPath, keyErr := createFileWithKeyring(ctx, clusterSummary, requestedChart)
		if keyErr != nil {
			return nil, keyErr
		}
		if keyringPath != "" {
			defer os.Remove(keyringPath)
			installClient.Verify = true
			installClient.Keyring = keyringPath
		}
	}

	chartRequested, err := locateLoadAndValidateChart(chartName, settings, requestedChart, registryOptions,
		installClient, logger)
	if err != nil {
		return nil, err
	}

	if !templateOnly && clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		installClient.DryRunStrategy = action.DryRunServer
	}

	ctxWithTimeout, cancel := context.WithTimeout(ctx, getTimeoutValue(requestedChart.Options).Duration)
	defer cancel()

	if err := prepareCRDsForInstall(ctxWithTimeout, clusterSummary, requestedChart, installClient,
		chartRequested, kubeconfig, templateOnly, logger); err != nil {
		return nil, err
	}

	r, err := installClient.RunWithContext(ctxWithTimeout, chartRequested, values)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to install: %v", err))
		// This condition should never occur.  A previous check ensures that only one
		// ClusterProfile/Profile can manage a Helm Chart with a given name in a
		// specific namespace within a managed cluster.  If this code is reached,
		// that check has already passed.  Therefore, the "cannot reuse a name that
		// is still in use" error should be impossible.
		// There is no constant defined in the helm library but this is an error seen more than once.
		if strings.Contains(err.Error(), "cannot reuse a name that is still in use") {
			_, err = upgradeRelease(ctx, clusterSummary, settings, requestedChart, "", kubeconfig, registryOptions,
				values, mgmtResources, logger)
			return nil, err
		}
		return nil, err
	}

	logger.V(logs.LogDebug).Info("installing release done")

	rel, ok := r.(*releasev1.Release)
	if !ok {
		return nil, fmt.Errorf("unexpected release type %T", r)
	}
	return rel, nil
}

const (
	// locateChartTimeout bounds a single LocateChart call. Like repo.ChartRepository.DownloadIndexFile,
	// action.Install/Upgrade's LocateChart takes no context.Context - it downloads the chart tarball with
	// its own HTTP client, so nothing here can cancel a stalled call. Without this timeout, a repository
	// that accepts the connection but never completes the response wedges the deployer worker processing
	// this request forever: the request only leaves the deployer's inProgress tracking once the handler
	// call returns, so a call that never returns permanently occupies one of the worker pool's fixed
	// slots and its ClusterSummary/feature is stuck reporting "still being provisioned" with no further
	// retries, indefinitely.
	locateChartTimeout = 90 * time.Second
)

func locateChartWithTimeout(locateFn func(string, *cli.EnvSettings) (string, error),
	chartName string, settings *cli.EnvSettings) (string, error) {

	type locateResult struct {
		path string
		err  error
	}

	done := make(chan locateResult, 1)
	go func() {
		cp, err := locateFn(chartName, settings)
		done <- locateResult{cp, err}
	}()

	select {
	case r := <-done:
		return r.path, r.err
	case <-time.After(locateChartTimeout):
		return "", fmt.Errorf("timed out locating chart %s", chartName)
	}
}

// locateChartWithCacheRetry calls locateFn to resolve the chart path. If the call fails (e.g.
// because the local repository index is stale and does not yet contain a newly published version),
// the cache is cleared and the call is retried once so that the current reconciliation can succeed
// without waiting for the next cycle.
func locateChartWithCacheRetry(
	locateFn func(string, *cli.EnvSettings) (string, error),
	chartName string, settings *cli.EnvSettings,
	requestedChart *configv1beta1.HelmChart, registryOptions *registryClientOptions,
	logger logr.Logger) (string, error) {

	cp, err := locateChartWithTimeout(locateFn, chartName, settings)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("LocateChart failed: %v; refreshing cache and retrying", err))
		removeCachedData(settings, requestedChart.RepositoryName, requestedChart.RepositoryURL,
			registryOptions, logger)
		cp, err = locateChartWithTimeout(locateFn, chartName, settings)
	}
	return cp, err
}

func locateLoadAndValidateChart(chartName string, settings *cli.EnvSettings, requestedChart *configv1beta1.HelmChart,
	registryOptions *registryClientOptions, installClient *action.Install, logger logr.Logger,
) (chartbase.Charter, error) {

	cp, err := locateChartWithCacheRetry(installClient.LocateChart, chartName, settings,
		requestedChart, registryOptions, logger)
	if err != nil {
		return nil, err
	}

	chartRequested, err := chartloader.Load(cp)
	if err != nil {
		logger.V(logs.LogDebug).Info("Load failed")
		return nil, err
	}

	requestedChart.ChartVersion = getChartVersion(requestedChart, chartRequested)

	if !isChartInstallable(chartRequested) {
		return nil, fmt.Errorf("chart is not installable")
	}

	if getDependenciesUpdateValue(requestedChart.Options) {
		err = checkDependencies(chartRequested, installClient, cp, settings)
		if err != nil {
			return nil, err
		}
	}

	// Reload the chart with the updated Chart.lock file.
	if chartRequested, err = chartloader.Load(cp); err != nil {
		return nil, fmt.Errorf("%w: failed reloading chart after repo update", err)
	}

	return chartRequested, nil
}

func checkDependencies(chartRequested chartbase.Charter, installClient *action.Install, cp string, settings *cli.EnvSettings) error {
	ac, err := chartbase.NewAccessor(chartRequested)
	if err != nil {
		return err
	}
	if req := ac.MetaDependencies(); len(req) > 0 {
		err := action.CheckDependencies(chartRequested, req)
		if err != nil {
			if installClient.DependencyUpdate {
				man := &downloader.Manager{
					ChartPath:        cp,
					Keyring:          installClient.Keyring,
					SkipUpdate:       false,
					Getters:          getter.All(settings),
					RepositoryConfig: settings.RepositoryConfig,
					RepositoryCache:  settings.RepositoryCache,
					ContentCache:     settings.ContentCache,
				}
				err = man.Update()
				if err != nil {
					return err
				}
			} else {
				return nil
			}
		}
	}

	return nil
}

// uninstallRelease removes helm release from a managed Cluster.
// No action in DryRun mode.
// uninstallRelease uninstalls a Helm release. forceDisableHooks is documented on
// getHelmUninstallClient: pass true only when recovering from a release whose stored
// state (and so whose Hooks) cannot be trusted.
func uninstallRelease(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	releaseName, releaseNamespace, kubeconfig string, registryOptions *registryClientOptions,
	helmChart *configv1beta1.HelmChart, forceDisableHooks bool, logger logr.Logger) error {

	// No-op in DryRun mode
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return nil
	}

	cluster, err := clusterproxy.GetCluster(ctx, getManagementClusterClient(), clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	if !cluster.GetDeletionTimestamp().IsZero() {
		return nil
	}

	logger = logger.WithValues("release", releaseName, "releaseNamespace", releaseNamespace)
	logger.V(logs.LogDebug).Info("uninstalling release")

	err = validatePreDeleteChecks(ctx, clusterSummary, libsveltosv1beta1.FeatureHelm, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "pre delete checks failed")
		return err
	}

	enableClientCache := false
	if helmChart != nil {
		enableClientCache = getEnableClientCacheValue(helmChart.Options)
	}

	actionConfig, err := actionConfigInit(ctx, releaseNamespace, kubeconfig, registryOptions, enableClientCache)
	if err != nil {
		return err
	}

	uninstallClient := getHelmUninstallClient(helmChart, actionConfig, forceDisableHooks)

	_, err = uninstallClient.Run(releaseName)
	if err != nil {
		return err
	}

	err = validatePostDeleteChecks(ctx, clusterSummary, libsveltosv1beta1.FeatureHelm, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "post delete checks failed")
		return err
	}

	logger.V(logs.LogDebug).Info("uninstalling release done")

	return nil
}

// upgradeRelease upgrades helm release in managed cluster.
// No action in DryRun mode.
// locateLoadAndPrepareCRDs locates the chart, loads it, resolves its version, prepares
// dependencies, and upgrades any bundled CRDs before the main Helm release upgrade runs.
func locateLoadAndPrepareCRDs(ctx context.Context, upgradeClient *action.Upgrade,
	requestedChart *configv1beta1.HelmChart, chartName string, settings *cli.EnvSettings,
	registryOptions *registryClientOptions, kubeconfig string, logger logr.Logger) (chartbase.Charter, error) {

	cp, err := locateChartWithCacheRetry(upgradeClient.LocateChart, chartName, settings,
		requestedChart, registryOptions, logger)
	if err != nil {
		return nil, err
	}

	chartRequested, err := chartloader.Load(cp)
	if err != nil {
		return nil, err
	}

	requestedChart.ChartVersion = getChartVersion(requestedChart, chartRequested)

	chartRequested, err = prepareChartAndDependencies(chartRequested, requestedChart, chartName,
		settings, registryOptions, logger)
	if err != nil {
		return nil, err
	}

	crds := getCRDObjects(chartRequested)
	if err = upgradeCRDs(ctx, requestedChart, kubeconfig, crds, logger); err != nil {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("failed to upgrade crds: %v", err))
		return nil, err
	}

	return chartRequested, nil
}

func upgradeRelease(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	settings *cli.EnvSettings, requestedChart *configv1beta1.HelmChart, prevApplyMethod,
	kubeconfig string, registryOptions *registryClientOptions, values map[string]interface{},
	mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) (*releasev1.Release, error) {

	// No-op in DryRun mode
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return nil, nil
	}

	if !isReferencingFluxSource(requestedChart) && requestedChart.ChartName == "" {
		return nil, fmt.Errorf("chart name can not be empty")
	}

	logger = logger.WithValues("release", requestedChart.ReleaseName, "releaseNamespace", requestedChart.ReleaseNamespace,
		"chartVersion", requestedChart.ChartVersion)

	tmpDir, chartName, repoURL, err := getHelmChartAndRepoName(ctx, clusterSummary, requestedChart, logger)
	if err != nil {
		return nil, err
	}
	if tmpDir != "" {
		defer os.RemoveAll(tmpDir)
		chartName = filepath.Join(tmpDir, chartName)
	}

	if needsCosignVerification(requestedChart) {
		if verifyErr := verifyCosignSignature(ctx, requestedChart, chartName, clusterSummary, logger); verifyErr != nil {
			return nil, verifyErr
		}
	}

	logger = logger.WithValues("repositoryURL", repoURL, "chart", chartName,
		"credentials", registryOptions.credentialsPath, "ca",
		registryOptions.caPath, "insecure", registryOptions.skipTLSVerify)
	logger.V(logs.LogDebug).Info("upgrading release")

	actionConfig, err := actionConfigInit(ctx, requestedChart.ReleaseNamespace, kubeconfig, registryOptions,
		getEnableClientCacheValue(requestedChart.Options))
	if err != nil {
		return nil, err
	}

	driftExclusionPatches := deployer.TransformDriftExclusionsToPatches(clusterSummary.Spec.ClusterProfileSpec.DriftExclusions)

	patches, err := instantiatedPatches(ctx, clusterSummary, requestedChart.ChartName, mgmtResources, logger)
	if err != nil {
		return nil, err
	}

	patches = append(patches, driftExclusionPatches...)

	if useParallelApply(requestedChart.Options, prevApplyMethod) {
		defer enableFastSSAUpgrade(actionConfig)()
	}

	upgradeClient := getHelmUpgradeClient(requestedChart, actionConfig, registryOptions, patches)

	if needsProvenanceVerification(requestedChart) {
		keyringPath, keyErr := createFileWithKeyring(ctx, clusterSummary, requestedChart)
		if keyErr != nil {
			return nil, keyErr
		}
		if keyringPath != "" {
			defer os.Remove(keyringPath)
			upgradeClient.Verify = true
			upgradeClient.Keyring = keyringPath
		}
	}

	chartRequested, err := locateLoadAndPrepareCRDs(ctx, upgradeClient, requestedChart, chartName,
		settings, registryOptions, kubeconfig, logger)
	if err != nil {
		return nil, err
	}

	ctxWithTimeout, cancel := context.WithTimeout(ctx, getTimeoutValue(requestedChart.Options).Duration)
	defer cancel()

	helmRelease, err := upgradeClient.RunWithContext(ctxWithTimeout, requestedChart.ReleaseName, chartRequested, values)
	if err != nil {
		return nil, handleUpgradeError(ctx, err, clusterSummary, requestedChart, kubeconfig, registryOptions, logger)
	}

	logger.V(logs.LogDebug).Info("upgrading release done")

	rel, ok := helmRelease.(*releasev1.Release)
	if !ok {
		return nil, fmt.Errorf("unexpected release type %T", helmRelease)
	}
	return rel, nil
}

func handleUpgradeError(ctx context.Context, err error, clusterSummary *configv1beta1.ClusterSummary,
	requestedChart *configv1beta1.HelmChart, kubeconfig string, registryOptions *registryClientOptions,
	logger logr.Logger) error {

	logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to upgrade: %v", err))

	currentRelease, getErr := getCurrentRelease(ctx, requestedChart.ReleaseName, requestedChart.ReleaseNamespace,
		kubeconfig, registryOptions, getEnableClientCacheValue(requestedChart.Options))
	if getErr == nil {
		status := currentRelease.Info.Status

		if status.IsPending() ||
			status == releasecommon.StatusUninstalling ||
			strings.Contains(err.Error(), "has no deployed releases") {

			logger.V(logs.LogInfo).Info(fmt.Sprintf("Release in %s state or inconsistent. Triggering recovery.", status))
			// This error: "another operation (install/upgrade/rollback) is in progress"
			// With Sveltos this error should never happen. A previous check ensures that only one
			// ClusterProfile/Profile can manage a Helm Chart with a given name in a specific namespace within
			// a managed cluster.
			// Ignore the recoverRelease result. Always return an error as we must install this release back
			_ = recoverRelease(ctx, clusterSummary, requestedChart, kubeconfig, registryOptions, logger)
			return fmt.Errorf("tried recovering by uninstalling first")
		}
	}
	return err
}

// prepareChartAndDependencies ensures chart dependencies are present and metadata is valid.
func prepareChartAndDependencies(
	chartRequested chartbase.Charter,
	requestedChart *configv1beta1.HelmChart,
	chartPath string,
	settings *cli.EnvSettings,
	registryOptions *registryClientOptions,
	logger logr.Logger,
) (chartbase.Charter, error) {

	ac, err := chartbase.NewAccessor(chartRequested)
	if err != nil {
		return nil, err
	}

	req := ac.MetaDependencies()
	if len(req) == 0 {
		return chartRequested, nil
	}

	regClient, err := getRegistryClient(requestedChart.ReleaseNamespace, registryOptions,
		getEnableClientCacheValue(requestedChart.Options))
	if err != nil {
		return nil, fmt.Errorf("failed to get registry client: %w", err)
	}

	if err := action.CheckDependencies(chartRequested, req); err != nil {
		logger.V(logs.LogInfo).Info("Dependencies missing or out of date, attempting to fetch")

		man := &downloader.Manager{
			Out:              os.Stdout,
			ChartPath:        chartPath,
			Getters:          getter.All(settings),
			RepositoryConfig: settings.RepositoryConfig,
			RepositoryCache:  settings.RepositoryCache,
			RegistryClient:   regClient,
			ContentCache:     settings.ContentCache,
		}

		if err := man.Update(); err != nil {
			return nil, fmt.Errorf("failed to update dependencies: %w", err)
		}

		chartRequested, err = chartloader.Load(chartPath)
		if err != nil {
			logger.V(logs.LogDebug).Info("standard loader failed, trying LoadDir", "err", err)
			chartRequested, err = chartloader.LoadDir(chartPath)
			if err != nil {
				return nil, fmt.Errorf("failed to reload chart: %w", err)
			}
		}

		// Refresh accessor after reload.
		ac, err = chartbase.NewAccessor(chartRequested)
		if err != nil {
			return nil, err
		}
	}

	version, _ := ac.MetadataAsMap()["Version"].(string)
	if version == "" || !isValidSemver(version) {
		logger.V(logs.LogInfo).Info("fixing invalid or empty chart version", "oldVersion", version)
		// For v2 charts, mutate version in-place so the release uses the corrected value.
		if v2ch, ok := chartRequested.(*chart.Chart); ok {
			v2ch.Metadata.Version = defaultChartVersion
		}
		version = defaultChartVersion
	}

	requestedChart.ChartVersion = version

	return chartRequested, nil
}

// getCRDsToUpgrade returns the CRDs defined in the crds/ files of the chart.
func getCRDsToUpgrade(crds []chart.CRD, logger logr.Logger) ([]*unstructured.Unstructured, error) {
	var chartCRDs []*unstructured.Unstructured

	for i := range crds {
		objects, err := deployer.GetUnstructured(crds[i].File.Data, logger)
		if err != nil {
			return nil, err
		}
		chartCRDs = append(chartCRDs, objects...)
	}

	return chartCRDs, nil
}

// applyCRD applies the CRD with server side apply. With dryRun set, nothing is persisted and the
// CRD as it would be stored is returned.
func applyCRD(ctx context.Context, dr dynamic.ResourceInterface, crd *unstructured.Unstructured,
	dryRun bool) (*unstructured.Unstructured, error) {

	crdData, err := runtime.Encode(unstructured.UnstructuredJSONScheme, crd)
	if err != nil {
		return nil, err
	}

	forceConflict := true
	options := metav1.PatchOptions{
		FieldManager: applyPatchFieldManager,
		Force:        &forceConflict,
	}
	if dryRun {
		options.DryRun = []string{metav1.DryRunAll}
	}

	return dr.Patch(ctx, crd.GetName(), types.ApplyPatchType, crdData, options)
}

// applyCRDs applies the CRDs and returns the names of the ones applied. It stops at the first error.
func applyCRDs(ctx context.Context, dr dynamic.ResourceInterface,
	crds []*unstructured.Unstructured) ([]string, error) {

	var appliedCRDs []string

	for i := range crds {
		if _, err := applyCRD(ctx, dr, crds[i], false); err != nil {
			return appliedCRDs, err
		}

		appliedCRDs = append(appliedCRDs, crds[i].GetName())
	}

	return appliedCRDs, nil
}

// preflightCRDs applies all the CRDs with a server side dry run before any of them is really applied.
// If the API server refuses any of them, an error is returned and no CRD has been modified, so the
// cluster is never left with only some of the CRDs of the chart upgraded.
// For each CRD that would drop or stop serving a version, a message is logged. Removed schema fields
// are not detected.
func preflightCRDs(ctx context.Context, dr dynamic.ResourceInterface, crds []*unstructured.Unstructured,
	logger logr.Logger) error {

	for _, crd := range crds {
		proposed, err := applyCRD(ctx, dr, crd, true)
		if err != nil {
			return fmt.Errorf("CRD %s can not be applied. No CRD has been modified: %w", crd.GetName(), err)
		}

		existing, err := dr.Get(ctx, crd.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}

		for _, removal := range findRemovedCRDVersions(existing, proposed) {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("CRD %s: %s", crd.GetName(), removal))
		}
	}

	return nil
}

type crdVersion struct {
	name   string
	served bool
}

// getCRDVersions returns the versions of a CRD in the order they are defined.
func getCRDVersions(crd *unstructured.Unstructured) []crdVersion {
	versions, _, err := unstructured.NestedSlice(crd.Object, "spec", "versions")
	if err != nil {
		return nil
	}

	result := make([]crdVersion, 0, len(versions))
	for i := range versions {
		version, ok := versions[i].(map[string]interface{})
		if !ok {
			continue
		}
		name, _, _ := unstructured.NestedString(version, "name")
		served, _, _ := unstructured.NestedBool(version, "served")
		result = append(result, crdVersion{name: name, served: served})
	}

	return result
}

// findRemovedCRDVersions describes the versions of the existing CRD that the proposed CRD drops
// or stops serving.
func findRemovedCRDVersions(existing, proposed *unstructured.Unstructured) []string {
	proposedVersions := make(map[string]crdVersion)
	for _, version := range getCRDVersions(proposed) {
		proposedVersions[version.name] = version
	}

	var removals []string
	for _, version := range getCRDVersions(existing) {
		newVersion, found := proposedVersions[version.name]
		if !found {
			removals = append(removals, fmt.Sprintf("version %s would be removed", version.name))
			continue
		}
		if version.served && !newVersion.served {
			removals = append(removals, fmt.Sprintf("version %s would no longer be served", version.name))
		}
	}

	return removals
}

// isCRDEstablished returns true when the CRD has both Established and NamesAccepted conditions set to True.
func isCRDEstablished(obj *unstructured.Unstructured) bool {
	conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	established := false
	namesAccepted := false
	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		condType, _, _ := unstructured.NestedString(cond, "type")
		condStatus, _, _ := unstructured.NestedString(cond, "status")
		switch condType {
		case "Established":
			established = condStatus == conditionStatusTrue
		case "NamesAccepted":
			namesAccepted = condStatus == conditionStatusTrue
		}
	}
	return established && namesAccepted
}

// waitForCRDsEstablished polls each named CRD until Established=True and NamesAccepted=True,
// returning immediately for CRDs that are already established (no-op upgrades pay no delay).
func waitForCRDsEstablished(ctx context.Context, dr dynamic.ResourceInterface, crdNames []string,
	logger logr.Logger) error {

	const pollInterval = 2 * time.Second

	pending := make(map[string]struct{}, len(crdNames))
	for _, name := range crdNames {
		pending[name] = struct{}{}
	}

	for len(pending) > 0 {
		for name := range pending {
			obj, err := dr.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if isCRDEstablished(obj) {
				delete(pending, name)
			} else {
				logger.V(logs.LogDebug).Info(fmt.Sprintf("CRD %s not established yet", name))
			}
		}
		if len(pending) == 0 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
	return nil
}

// upgradeCRDs upgrades CRDs
func upgradeCRDs(ctx context.Context, requestedChart *configv1beta1.HelmChart, kubeconfig string,
	crds []chart.CRD, logger logr.Logger) error {

	if !getUpgradeCRDs(requestedChart.Options) {
		return nil
	}

	logger.V(logs.LogDebug).Info("upgrade crds")

	dr, err := getCRDResourceInterface(ctx, kubeconfig)
	if err != nil {
		return err
	}

	chartCRDs, err := getCRDsToUpgrade(crds, logger)
	if err != nil {
		return err
	}

	if err := preflightCRDs(ctx, dr, chartCRDs, logger); err != nil {
		return err
	}

	appliedCRDs, err := applyCRDs(ctx, dr, chartCRDs)
	if err != nil {
		return err
	}

	if len(appliedCRDs) > 0 {
		if err := waitForCRDsEstablished(ctx, dr, appliedCRDs, logger); err != nil {
			return err
		}
	}
	logger.V(logs.LogDebug).Info(fmt.Sprintf("CRDs upgraded: %d", len(appliedCRDs)))
	return nil
}

// getCRDResourceInterface returns a dynamic client for the CustomResourceDefinitions of the managed cluster.
func getCRDResourceInterface(ctx context.Context, kubeconfig string) (dynamic.ResourceInterface, error) {
	destConfig := restConfigFromContext(ctx)
	if destConfig == nil {
		var err error
		destConfig, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return nil, err
		}
	}

	return k8s_utils.GetDynamicResourceInterface(destConfig,
		apiextensionsv1.SchemeGroupVersion.WithKind(customResourceDefinitionKind), "")
}

// prepareCRDsForInstall installs the CRDs of the chart ahead of the Helm release, honoring the
// ExistingCRDs policy, and tells Helm to skip them when they have been dealt with.
// No action in DryRun mode or when only templating.
func prepareCRDsForInstall(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	requestedChart *configv1beta1.HelmChart, installClient *action.Install, chartRequested chartbase.Charter,
	kubeconfig string, templateOnly bool, logger logr.Logger) error {

	if templateOnly || clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return nil
	}

	crdsInstalled, err := installChartCRDs(ctx, requestedChart, kubeconfig, getCRDObjects(chartRequested), logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to install crds: %v", err))
		return err
	}

	// Helm must not apply again the CRDs already dealt with
	if crdsInstalled {
		installClient.SkipCRDs = true
	}

	return nil
}

// installChartCRDs installs the CRDs of a chart before the Helm release is installed, honoring the
// ExistingCRDs policy. It returns true when the CRDs have been dealt with and Helm must skip them.
// It returns false when Helm has to deal with the CRDs itself: SkipCRDs is set (Helm skips them
// anyway), the policy is Overwrite, or the chart has no CRDs.
func installChartCRDs(ctx context.Context, requestedChart *configv1beta1.HelmChart, kubeconfig string,
	crds []chart.CRD, logger logr.Logger) (bool, error) {

	if getSkipCRDsHelmValue(requestedChart.Options) || len(crds) == 0 {
		return false, nil
	}

	policy := getExistingCRDsPolicy(requestedChart.Options)
	if policy == configv1beta1.ExistingCRDsPolicyOverwrite {
		// Retuning false here only works because the helm install client is
		// configured with ServerSideApply and ForceConflicts, so Helm applies each CRD with
		// a forced server-side apply patch instead of a create: missing CRDs are created and
		// existing ones are overwritten with the chart definition, taking ownership of any
		// conflicting fields. If ServerSideApply is ever disabled, Helm falls back to a plain
		// create that silently skips existing CRDs, and Overwrite would behave like Skip.
		return false, nil
	}

	dr, err := getCRDResourceInterface(ctx, kubeconfig)
	if err != nil {
		return false, err
	}

	if err := installMissingCRDs(ctx, dr, policy, crds, logger); err != nil {
		return false, err
	}

	return true, nil
}

// installMissingCRDs creates the CRDs of the chart that do not exist in the cluster.
// A CRD that already exists is never modified. If it differs from the one in the chart,
// it is logged (Skip policy) or the whole operation fails before anything is created (Fail policy).
func installMissingCRDs(ctx context.Context, dr dynamic.ResourceInterface,
	policy configv1beta1.ExistingCRDsPolicy, crds []chart.CRD, logger logr.Logger) error {

	chartCRDs, err := getChartCRDs(crds, logger)
	if err != nil {
		return err
	}

	var missing []*unstructured.Unstructured
	var differing []string

	for _, chartCRD := range chartCRDs {
		existing, err := dr.Get(ctx, chartCRD.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			missing = append(missing, chartCRD)
			continue
		}
		if err != nil {
			return err
		}

		changed, err := wouldChangeCRD(ctx, dr, existing, chartCRD)
		if err != nil {
			return err
		}
		if changed {
			differing = append(differing, chartCRD.GetName())
		}
	}

	if len(differing) > 0 {
		if policy == configv1beta1.ExistingCRDsPolicyFail {
			return fmt.Errorf("CRDs already exist with a different definition: %s. "+
				"Set installOptions.existingCRDs to Skip to keep them or to Overwrite to replace them",
				strings.Join(differing, ", "))
		}
		for _, name := range differing {
			logger.V(logs.LogInfo).Info(fmt.Sprintf(
				"CRD %s already exists with a different definition. Skipping it", name))
		}
	}

	return createCRDs(ctx, dr, missing, logger)
}

// getChartCRDs returns the CRDs defined in the crds/ files of a chart.
// Like Helm, only files with a manifest extension (.yaml, .yml, .json) are considered.
func getChartCRDs(crds []chart.CRD, logger logr.Logger) ([]*unstructured.Unstructured, error) {
	var chartCRDs []*unstructured.Unstructured

	for i := range crds {
		file := crds[i].File
		if file == nil || !hasManifestExtension(file.Name) {
			continue
		}

		objects, err := deployer.GetUnstructured(file.Data, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to parse %s: %w", file.Name, err)
		}

		for _, object := range objects {
			if object.GetKind() != customResourceDefinitionKind {
				return nil, fmt.Errorf("%s contains a %s. Only CustomResourceDefinitions are expected in crds/",
					file.Name, object.GetKind())
			}
			chartCRDs = append(chartCRDs, object)
		}
	}

	return chartCRDs, nil
}

func hasManifestExtension(fileName string) bool {
	extension := filepath.Ext(fileName)
	return strings.EqualFold(extension, ".yaml") || strings.EqualFold(extension, ".yml") ||
		strings.EqualFold(extension, ".json")
}

// wouldChangeCRD returns true when applying the CRD of the chart would change the existing CRD.
// The apply is a server side dry run, so defaulting done by the API server is taken into account.
func wouldChangeCRD(ctx context.Context, dr dynamic.ResourceInterface,
	existing, chartCRD *unstructured.Unstructured) (bool, error) {

	result, err := applyCRD(ctx, dr, chartCRD, true)
	if err != nil {
		// The API server refuses the change (for instance a change to an immutable field)
		if apierrors.IsInvalid(err) {
			return true, nil
		}
		return false, err
	}

	return !haveSameDefinition(existing, result), nil
}

// haveSameDefinition compares the parts of a CRD that an apply can change.
func haveSameDefinition(first, second *unstructured.Unstructured) bool {
	return apiequality.Semantic.DeepEqual(first.Object["spec"], second.Object["spec"]) &&
		apiequality.Semantic.DeepEqual(first.GetLabels(), second.GetLabels()) &&
		apiequality.Semantic.DeepEqual(first.GetAnnotations(), second.GetAnnotations())
}

// createCRDs creates the CRDs and waits for them to be established.
func createCRDs(ctx context.Context, dr dynamic.ResourceInterface, crds []*unstructured.Unstructured,
	logger logr.Logger) error {

	var createdCRDs []string

	for _, crd := range crds {
		_, err := dr.Create(ctx, crd, metav1.CreateOptions{FieldManager: applyPatchFieldManager})
		if apierrors.IsAlreadyExists(err) {
			// Created by somebody else after the check was done. Never modify it.
			continue
		}
		if err != nil {
			return err
		}

		createdCRDs = append(createdCRDs, crd.GetName())
	}

	if len(createdCRDs) == 0 {
		return nil
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("CRDs created: %d", len(createdCRDs)))
	return waitForCRDsEstablished(ctx, dr, createdCRDs, logger)
}

func getRegistryClient(namespace string, registryOptions *registryClientOptions, enableClientCache bool,
) (*registry.Client, error) {

	settings := getSettings(namespace, registryOptions)

	if registryOptions.caPath != "" || registryOptions.skipTLSVerify {
		registryClient, err :=
			newRegistryClientWithTLS("", "", registryOptions.caPath, registryOptions.skipTLSVerify, settings)
		if err != nil {
			return nil, err
		}
		return registryClient, nil
	}

	registryClient, err := newDefaultRegistryClient(registryOptions.plainHTTP, settings, enableClientCache)
	if err != nil {
		return nil, err
	}
	return registryClient, nil
}

func newDefaultRegistryClient(plainHTTP bool, settings *cli.EnvSettings,
	enableClientCache bool) (*registry.Client, error) {

	opts := []registry.ClientOption{
		registry.ClientOptDebug(settings.Debug),
		registry.ClientOptEnableCache(enableClientCache),
		registry.ClientOptWriter(os.Stderr),
		registry.ClientOptCredentialsFile(settings.RegistryConfig),
	}
	if plainHTTP {
		opts = append(opts, registry.ClientOptPlainHTTP())
	}

	registryClient, err := registry.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	return registryClient, nil
}

// newRegistryClientWithTLS creates a registry client configured with custom TLS settings.
// v4 CHANGE: registry.NewRegistryClientWithTLS was removed. We now build the TLS config
// manually and inject it via registry.ClientOptHTTPClient.
func newRegistryClientWithTLS(certFile, keyFile, caFile string, insecureSkipTLSverify bool,
	settings *cli.EnvSettings) (*registry.Client, error) {

	tlsCfg := &tls.Config{
		InsecureSkipVerify: insecureSkipTLSverify, //nolint:gosec // the parameter is set by user
	}

	if caFile != "" {
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read CA file %s: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("failed to parse CA certificates from %s", caFile)
		}
		tlsCfg.RootCAs = pool
	}

	if certFile != "" && keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load client certificate/key: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	httpClient := &http.Client{
		Transport: newTransportWithTLS(tlsCfg),
	}

	opts := []registry.ClientOption{
		registry.ClientOptDebug(settings.Debug),
		registry.ClientOptWriter(os.Stderr),
		registry.ClientOptCredentialsFile(settings.RegistryConfig),
		registry.ClientOptHTTPClient(httpClient),
	}

	registryClient, err := registry.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	return registryClient, nil
}

func actionConfigInit(ctx context.Context, namespace, kubeconfig string, registryOptions *registryClientOptions,
	enableClientCache bool) (*action.Configuration, error) {

	actionConfig := new(action.Configuration)

	var restGetter genericclioptions.RESTClientGetter
	if restCfg := restConfigFromContext(ctx); restCfg != nil {
		restGetter = &restConfigGetter{config: restCfg, namespace: namespace}
	} else {
		configFlags := genericclioptions.NewConfigFlags(false)
		configFlags.KubeConfig = &kubeconfig
		configFlags.Namespace = &namespace
		insecure := registryOptions.skipTLSVerify
		configFlags.Insecure = &insecure
		timeout := "5m"
		configFlags.Timeout = &timeout
		restGetter = configFlags
	}

	err := actionConfig.Init(restGetter, namespace, "secret")
	if err != nil {
		return nil, err
	}
	wrapActionConfigSkipReachable(actionConfig)

	registryClient, err := getRegistryClient(namespace, registryOptions, enableClientCache)
	if err != nil {
		return nil, err
	}

	actionConfig.RegistryClient = registryClient

	return actionConfig, nil
}

// skipReachableHelmKubeClient wraps Helm's *kube.Client to skip the /version
// pre-flight ping in IsReachable; the real API calls that follow surface
// unreachability immediately without an extra round trip. Embedding *kube.Client
// preserves optional interfaces such as kube.InterfaceWaitOptions.
type skipReachableHelmKubeClient struct {
	*kube.Client
}

func (*skipReachableHelmKubeClient) IsReachable() error {
	return nil
}

func wrapActionConfigSkipReachable(actionConfig *action.Configuration) {
	if actionConfig == nil {
		return
	}
	if kc, ok := actionConfig.KubeClient.(*kube.Client); ok {
		actionConfig.KubeClient = &skipReachableHelmKubeClient{Client: kc}
	}
}

func isChartInstallable(ch chartbase.Charter) bool {
	ac, err := chartbase.NewAccessor(ch)
	if err != nil {
		return false
	}
	return !ac.IsLibraryChart()
}

func getCurrentRelease(ctx context.Context, releaseName, releaseNamespace, kubeconfig string,
	registryOptions *registryClientOptions, enableClientCache bool) (*releasev1.Release, error) {

	actionConfig, err := actionConfigInit(ctx, releaseNamespace, kubeconfig, registryOptions, enableClientCache)

	if err != nil {
		return nil, err
	}

	// Callers only need what Helm stores in the release Secret (status, revision, chart, values,
	// manifest). action.Get returns exactly that. action.Status would in addition GET every object
	// of the release from the managed cluster, one round trip per object, just to fill
	// Info.Resources, which nothing here reads.
	getObject := action.NewGet(actionConfig)
	r, err := getObject.Run(releaseName)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, nil
	}
	rel, ok := r.(*releasev1.Release)
	if !ok {
		return nil, fmt.Errorf("unexpected release type %T", r)
	}
	return rel, nil
}

func getReleaseInfo(ctx context.Context, releaseName, releaseNamespace, kubeconfig string,
	registryOptions *registryClientOptions, enableClientCache bool) (*releaseInfo, error) {

	currentRelease, err := getCurrentRelease(ctx, releaseName, releaseNamespace, kubeconfig, registryOptions, enableClientCache)
	if err != nil {
		return nil, err
	}

	// Coalesce chart defaults with user-supplied Config so FullValues represents
	// everything the chart is actually running with.
	fullValues := make(map[string]interface{})
	for k, v := range currentRelease.Chart.Values {
		fullValues[k] = v
	}
	if err := mergo.Merge(&fullValues, currentRelease.Config, mergo.WithOverride); err != nil {
		fullValues = currentRelease.Config
	}

	element := &releaseInfo{
		ReleaseName:      currentRelease.Name,
		ReleaseNamespace: currentRelease.Namespace,
		Revision:         strconv.Itoa(currentRelease.Version),
		Status:           currentRelease.Info.Status.String(),
		Chart:            currentRelease.Chart.Metadata.Name,
		ChartVersion:     currentRelease.Chart.Metadata.Version,
		AppVersion:       currentRelease.Chart.AppVersion(),
		ReleaseLabels:    currentRelease.Labels,
		Icon:             currentRelease.Chart.Metadata.Icon,
		Values:           currentRelease.Config,
		FullValues:       fullValues,
		ApplyMethod:      currentRelease.ApplyMethod,
	}

	var t metav1.Time
	if lastDeployed := currentRelease.Info.LastDeployed; !lastDeployed.IsZero() {
		t = metav1.Time{Time: lastDeployed}
	}
	element.Updated = t

	return element, nil
}

func recoverRelease(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	requestedChart *configv1beta1.HelmChart, kubeconfig string, registryOptions *registryClientOptions,
	logger logr.Logger) error {

	actionConfig, err := actionConfigInit(ctx, requestedChart.ReleaseNamespace, kubeconfig, registryOptions, true)
	if err != nil {
		return err
	}

	statusObject := action.NewStatus(actionConfig)
	r, err := statusObject.Run(requestedChart.ReleaseName)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			return nil
		}
		return err
	}
	lastRelease, ok := r.(*releasev1.Release)
	if !ok {
		return fmt.Errorf("unexpected release type %T", r)
	}

	status := lastRelease.Info.Status
	logger.V(logs.LogInfo).Info("Attempting recovery for stuck release", "status", status, "version", lastRelease.Version)

	if status == releasecommon.StatusUninstalling || status.IsPending() {
		secretName := fmt.Sprintf("sh.helm.release.v1.%s.v%d",
			requestedChart.ReleaseName, lastRelease.Version)

		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("Forcing metadata purge to break deadlock %s/%s",
				requestedChart.ReleaseNamespace, secretName))

		cacheMgr := clustercache.GetManager()
		remoteClient, err := cacheMgr.GetKubernetesClient(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			"", "", clusterSummary.Spec.ClusterType, logger)
		if err != nil {
			return err
		}

		err = remoteClient.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: requestedChart.ReleaseNamespace,
			},
		})
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to force delete helm secret")
			return fmt.Errorf("failed to force delete helm secret: %w", err)
		}

		return nil
	}

	// This release's state was just found inconsistent (status), so its stored Hooks
	// cannot be trusted: forceDisableHooks=true. See getHelmUninstallClient.
	return uninstallRelease(ctx, clusterSummary, requestedChart.ReleaseName,
		requestedChart.ReleaseNamespace, kubeconfig, registryOptions, requestedChart, true, logger)
}

// shouldInstall returns true if action is not uninstall and there is no release to manage
// the lifecycle of: either none was ever created, or the last one was cleanly uninstalled.
// Any other state (deployed at a different version, failed, pending-*, superseded, ...) is
// an existing release that shouldUpgrade must handle instead. In particular, a release whose
// last upgrade/install attempt failed still has a release record (Helm keeps history for
// failed attempts too, stamped with the version that attempt tried to reach) — that must not
// be mistaken for "nothing to do here but install", since it goes through handleInstall's
// own uninstall-on-repeated-failure recovery, which is destructive and must stay reserved for
// the case where there is genuinely nothing deployed to lose.
func shouldInstall(currentRelease *releaseInfo, requestedChart *configv1beta1.HelmChart) bool {
	if requestedChart.HelmChartAction == configv1beta1.HelmChartActionUninstall {
		return false
	}

	if currentRelease == nil {
		return true
	}

	return currentRelease.Status == releasecommon.StatusUninstalled.String()
}

// shouldUpgrade returns true if action is not uninstall and current installed chart is different
// than what currently requested by customer
func shouldUpgrade(ctx context.Context, currentRelease *releaseInfo, instantiatedChart *configv1beta1.HelmChart,
	dCtx *deploymentContext, logger logr.Logger) bool {

	if instantiatedChart.HelmChartAction == configv1beta1.HelmChartActionUninstall {
		return false
	}

	currentPatchesHash, err := getHelmChartPatchesHash(ctx, dCtx.clusterSummary, dCtx.mgmtResources, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get current patches hash: %v", err))
		currentPatchesHash = []byte("")
	}

	if dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeContinuousWithDriftDetection {
		return shouldUpgradeForContinuousMode(ctx, currentRelease, instantiatedChart, dCtx, currentPatchesHash, logger)
	}

	// ContinuousWithDriftDetection: upgrade if drift-detection reported this specific chart's
	// deployed resources changed out of band (NeedsRedeploy, set by markDriftedHelmCharts in
	// resourcesummary_collection.go), or if the desired chart spec itself changed, same check
	// Continuous mode uses. A chart that neither drifted nor changed is left alone, instead of
	// being upgraded on every single reconcile regardless of whether anything needs it.
	// ResourceSummary is deployed by postProcessDeployedHelmCharts regardless of this decision.
	if needsRedeployForDrift(instantiatedChart, dCtx.clusterSummary) {
		return true
	}
	return shouldUpgradeForContinuousMode(ctx, currentRelease, instantiatedChart, dCtx, currentPatchesHash, logger)
}

// needsRedeployForDrift returns true if drift-detection has flagged this chart's deployed
// resources as changed out of band since the last successful deploy of this chart.
func needsRedeployForDrift(instantiatedChart *configv1beta1.HelmChart, clusterSummary *configv1beta1.ClusterSummary) bool {
	for i := range clusterSummary.Status.HelmReleaseSummaries {
		summary := &clusterSummary.Status.HelmReleaseSummaries[i]
		if summary.ReleaseName == instantiatedChart.ReleaseName &&
			summary.ReleaseNamespace == instantiatedChart.ReleaseNamespace {

			return summary.NeedsRedeploy
		}
	}
	return false
}

// shouldUpgradeForContinuousMode handles the upgrade decision for Continuous and DryRun modes.
func shouldUpgradeForContinuousMode(ctx context.Context, currentRelease *releaseInfo,
	instantiatedChart *configv1beta1.HelmChart, dCtx *deploymentContext,
	currentPatchesHash []byte, logger logr.Logger) bool {

	if dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun {
		oldValueHash := getValuesHashFromHelmChartSummary(instantiatedChart, dCtx.clusterSummary)
		oldPatchesHash := getPatchesHashFromHelmChartSummary(instantiatedChart, dCtx.clusterSummary)

		c := getManagementClusterClient()
		currentValueHash, err := getHelmChartValuesHash(ctx, c, instantiatedChart, dCtx.clusterSummary, dCtx.mgmtResources, logger)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get current values hash: %v", err))
			currentValueHash = []byte("")
		}

		// No stored state yet (first reconciliation or controller restart). Avoid a
		// spurious upgrade by checking whether the desired values are already reflected
		// in the deployed release. Compare against FullValues (chart defaults + Config)
		// so values that match chart defaults are not missed — helm stores no Config
		// entry when the desired value equals the default.
		// We cannot infer whether patches were previously applied from the release
		// alone, so only skip when no patches are configured now.
		if oldValueHash == nil && currentRelease != nil &&
			currentRelease.Status == releasecommon.StatusDeployed.String() {

			desiredValues, desiredErr := getHelmChartInstantiatedValues(ctx, dCtx.clusterSummary,
				dCtx.mgmtResources, instantiatedChart, logger)
			if desiredErr == nil && desiredValuesAreSubset(desiredValues, currentRelease.FullValues) {
				oldValueHash = currentValueHash
			}
		}
		if oldPatchesHash == nil {
			// getHelmChartPatchesHash returns an empty []byte when no patches are configured
			// (getPatchesHash short-circuits to "" before hashing anything).
			if len(currentPatchesHash) == 0 {
				oldPatchesHash = currentPatchesHash
			}
		}

		if !reflect.DeepEqual(oldValueHash, currentValueHash) {
			return true
		}
		if !reflect.DeepEqual(oldPatchesHash, currentPatchesHash) {
			return true
		}
	}

	if currentRelease != nil {
		if currentRelease.Status != releasecommon.StatusDeployed.String() {
			return true
		}
		current, err := semver.NewVersion(currentRelease.ChartVersion)
		if err != nil {
			return true
		}
		expected, err := semver.NewVersion(instantiatedChart.ChartVersion)
		if err != nil {
			return true
		}
		return !current.Equal(expected)
	}
	return false
}

// shouldUninstall returns true if action is uninstall there is a release installed currently
func shouldUninstall(currentRelease *releaseInfo, requestedChart *configv1beta1.HelmChart) bool {
	if currentRelease == nil {
		return false
	}

	if currentRelease.Status == string(releasecommon.StatusUninstalled) {
		return false
	}

	if requestedChart.HelmChartAction != configv1beta1.HelmChartActionUninstall {
		return false
	}

	return true
}

// doInstallRelease installs helm release in the Cluster.
// No action in DryRun mode.
func doInstallRelease(ctx context.Context, dCtx *deploymentContext,
	requestedChart *configv1beta1.HelmChart,
	kubeconfig string, registryOptions *registryClientOptions, templateOnly bool, logger logr.Logger,
) (*releasev1.Release, error) {

	if !templateOnly && dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return nil, nil
	}

	logger.V(logs.LogInfo).Info(fmt.Sprintf("Installing chart %s from repo %s %s)",
		requestedChart.ChartName,
		requestedChart.RepositoryURL,
		requestedChart.RepositoryName))
	settings := getSettings(requestedChart.ReleaseNamespace, registryOptions)

	if !isReferencingFluxSource(requestedChart) {
		err := repoAddOrUpdate(settings, requestedChart.RepositoryName,
			requestedChart.RepositoryURL, registryOptions, logger)
		if err != nil {
			return nil, err
		}
	}

	values, err := getHelmChartInstantiatedValues(ctx, dCtx.clusterSummary, dCtx.mgmtResources, requestedChart, logger)
	if err != nil {
		return nil, err
	}

	helmRelease, err := installRelease(ctx, dCtx.clusterSummary, settings, requestedChart, kubeconfig,
		registryOptions, values, dCtx.mgmtResources, templateOnly, logger)
	if err != nil {
		return nil, err
	}

	return helmRelease, nil
}

// doUninstallRelease uninstalls helm release from the Cluster.
// No action in DryRun mode.
// doUninstallRelease uninstalls a Helm release that an admin decision (not an internal
// recovery heuristic) determined should go away: an explicit HelmChartActionUninstall, or a
// whole ClusterSummary being torn down because its ClusterProfile/Profile was deleted or
// stopped matching. forceDisableHooks is documented on getHelmUninstallClient; it must stay
// false here so the chart's own Options.DisableHooks (the admin's own choice for this chart)
// is respected, same as any other admin-intended uninstall.
func doUninstallRelease(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	requestedChart *configv1beta1.HelmChart, kubeconfig string, registryOptions *registryClientOptions,
	forceDisableHooks bool, logger logr.Logger) error {

	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return nil
	}

	logger.V(logs.LogInfo).Info(fmt.Sprintf("Uninstalling chart %s from repo %s %s)",
		requestedChart.ChartName,
		requestedChart.RepositoryURL,
		requestedChart.RepositoryName))

	return uninstallRelease(ctx, clusterSummary, requestedChart.ReleaseName, requestedChart.ReleaseNamespace,
		kubeconfig, registryOptions, requestedChart, forceDisableHooks, logger)
}

// doUpgradeRelease upgrades helm release in the Cluster.
// No action in DryRun mode.
func doUpgradeRelease(ctx context.Context, dCtx *deploymentContext,
	requestedChart *configv1beta1.HelmChart, prevApplyMethod,
	kubeconfig string, registryOptions *registryClientOptions, logger logr.Logger) (*releasev1.Release, error) {

	if dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return nil, nil
	}

	logger.V(logs.LogInfo).Info(fmt.Sprintf("Upgrading chart %s from repo %s %s)",
		requestedChart.ChartName,
		requestedChart.RepositoryURL,
		requestedChart.RepositoryName))

	settings := getSettings(requestedChart.ReleaseNamespace, registryOptions)

	if !isReferencingFluxSource(requestedChart) {
		err := repoAddOrUpdate(settings, requestedChart.RepositoryName,
			requestedChart.RepositoryURL, registryOptions, logger)
		if err != nil {
			return nil, err
		}
	}

	values, err := getHelmChartInstantiatedValues(ctx, dCtx.clusterSummary, dCtx.mgmtResources, requestedChart, logger)
	if err != nil {
		return nil, err
	}

	return upgradeRelease(ctx, dCtx.clusterSummary, settings, requestedChart, prevApplyMethod, kubeconfig, registryOptions,
		values, dCtx.mgmtResources, logger)
}

// updateChartsInClusterConfiguration updates deployed chart info on ClusterConfiguration
// No action in DryRun mode.
func updateChartsInClusterConfiguration(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	chartDeployed []configv1beta1.Chart, logger logr.Logger) error {

	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return nil
	}

	logger.V(logs.LogInfo).Info(fmt.Sprintf("update deployed chart info. Number of deployed helm chart: %d",
		len(chartDeployed)))
	profileRef, err := configv1beta1.GetProfileRef(clusterSummary)
	if err != nil {
		return err
	}

	isDryRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
	clean := !clusterSummary.DeletionTimestamp.IsZero()
	return clusterops.UpdateClusterConfiguration(ctx, c, isDryRun, clean, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, profileRef, libsveltosv1beta1.FeatureHelm,
		nil, chartDeployed)
}

// undeployStaleReleases uninstalls all helm charts previously managed and not referenced anymore
func undeployStaleReleases(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	kubeconfig string, mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger,
) ([]configv1beta1.ReleaseReport, error) {

	staleReleases, err := getStaleReleases(ctx, c, clusterSummary, mgmtResources, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get list of stale helm releases")
		return nil, err
	}

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return nil, err
	}

	reports := make([]configv1beta1.ReleaseReport, 0)

	for i := range staleReleases {
		_, err := getReleaseInfo(ctx, staleReleases[i].Name,
			staleReleases[i].Namespace, kubeconfig, &registryClientOptions{}, false)
		if err != nil {
			if errors.Is(err, driver.ErrReleaseNotFound) {
				continue
			}
			return nil, err
		}

		if clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun {
			currentChart := &configv1beta1.HelmChart{
				ReleaseNamespace: staleReleases[i].Namespace,
				ReleaseName:      staleReleases[i].Name,
			}
			otherRegisteredClusterSummaries := chartManager.GetRegisteredClusterSummariesForChart(
				clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
				clusterSummary.Spec.ClusterType, currentChart)
			if len(otherRegisteredClusterSummaries) > 1 {
				chartManager.UnregisterClusterSummaryForChart(clusterSummary, currentChart)
				err = requeueAllOtherClusterSummaries(ctx, c, clusterSummary.Spec.ClusterNamespace,
					otherRegisteredClusterSummaries, logger)
				if err != nil {
					return nil, err
				}

				continue
			}
		}

		if err := uninstallRelease(ctx, clusterSummary, staleReleases[i].Name,
			staleReleases[i].Namespace, kubeconfig, &registryClientOptions{}, nil, false, logger); err != nil {
			return nil, err
		}

		reports = append(reports, configv1beta1.ReleaseReport{
			ReleaseNamespace: staleReleases[i].Namespace, ReleaseName: staleReleases[i].Name,
			Action: string(configv1beta1.UninstallHelmAction),
		})
	}

	return reports, nil
}

// updateStatusForReferencedHelmReleases considers helm releases ClusterSummary currently
// references. For each of those helm releases, adds an entry in ClusterSummary.Status reporting
// whether such helm release is managed by this ClusterSummary or not.
// No action in DryRun mode.
// getManagerForChart is a function type used to look up which ClusterSummary owns a given chart.
type getManagerForChart func(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, chart *configv1beta1.HelmChart) (string, error)

// buildReferencedHelmReleaseSummaries constructs the HelmChartSummary slice for all charts
// currently referenced by the ClusterSummary, determining ownership for each one.
func buildReferencedHelmReleaseSummaries(ctx context.Context, c client.Client,
	getManager getManagerForChart, clusterSummary *configv1beta1.ClusterSummary,
	currentClusterSummary *configv1beta1.ClusterSummary, dCtx *deploymentContext,
	logger logr.Logger,
) (summaries []configv1beta1.HelmChartSummary, conflict bool, err error) {

	helmInfo := func(releaseNamespace, releaseName string) string {
		return fmt.Sprintf("%s/%s", releaseNamespace, releaseName)
	}

	currentlyReferenced := make(map[string]bool)
	summaries = make([]configv1beta1.HelmChartSummary, len(currentClusterSummary.Spec.ClusterProfileSpec.HelmCharts))

	for i := range currentClusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		currentChart := &currentClusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]

		instantiatedChart, err := getInstantiatedChartIdentity(ctx, dCtx, currentChart, logger)
		if err != nil {
			return nil, false, err
		}
		var canManage bool
		canManage, err = determineChartOwnership(ctx, c, clusterSummary, instantiatedChart, logger)
		if err != nil {
			return nil, false, err
		}
		if canManage {
			summaries[i] = configv1beta1.HelmChartSummary{
				ReleaseName:      instantiatedChart.ReleaseName,
				ReleaseNamespace: instantiatedChart.ReleaseNamespace,
				Status:           configv1beta1.HelmChartStatusManaging,
				FailureMessage:   getFailureMessageFromHelmChartSummary(instantiatedChart, clusterSummary),
				// Carried forward, not recomputed: shouldUpgradeForContinuousMode compares this
				// against a freshly computed value to detect a real patches change. Overwriting
				// it with the fresh value here, before that comparison ever runs, would make the
				// comparison structurally unable to see a difference (old and current would
				// always match, since both come from the same current state). PatchesHash is
				// only advanced to the current value on a successful deploy, in
				// updateValueHashOnHelmChartSummary, the same point ValuesHash is.
				PatchesHash:   getPatchesHashFromHelmChartSummary(instantiatedChart, clusterSummary),
				ValuesHash:    getValuesHashFromHelmChartSummary(instantiatedChart, clusterSummary),
				NeedsRedeploy: getNeedsRedeployFromHelmChartSummary(instantiatedChart, clusterSummary),
			}
			// Pull mode apply tracking is carried forward for the same reason as NeedsRedeploy
			if current := getHelmChartSummary(instantiatedChart, clusterSummary); current != nil {
				summaries[i].AppliedContentHash = current.AppliedContentHash
				summaries[i].StagedContentHash = current.StagedContentHash
			}
			currentlyReferenced[helmInfo(instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName)] = true
		} else {
			managerName, err := getManager(currentClusterSummary.Spec.ClusterNamespace,
				currentClusterSummary.Spec.ClusterName, currentClusterSummary.Spec.ClusterType, instantiatedChart)
			if err != nil {
				return nil, false, err
			}
			summaries[i] = configv1beta1.HelmChartSummary{
				ReleaseName:      instantiatedChart.ReleaseName,
				ReleaseNamespace: instantiatedChart.ReleaseNamespace,
				Status:           configv1beta1.HelmChartStatusConflict,
				ConflictMessage:  fmt.Sprintf("ClusterSummary %s managing it", managerName),
			}
			conflict = true
		}
	}

	// Preserve entries for releases that were managed but are no longer referenced.
	for i := range currentClusterSummary.Status.HelmReleaseSummaries {
		summary := &currentClusterSummary.Status.HelmReleaseSummaries[i]
		if summary.Status == configv1beta1.HelmChartStatusManaging {
			if _, ok := currentlyReferenced[helmInfo(summary.ReleaseNamespace, summary.ReleaseName)]; !ok {
				summaries = append(summaries, *summary)
			}
		}
	}

	return summaries, conflict, nil
}

func updateStatusForReferencedHelmReleases(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary, mgmtResources map[string]*unstructured.Unstructured,
	logger logr.Logger) (*configv1beta1.ClusterSummary, bool, error) {

	// No-op in DryRun mode
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return clusterSummary, false, nil
	}

	if len(clusterSummary.Spec.ClusterProfileSpec.HelmCharts) == 0 &&
		len(clusterSummary.Status.HelmReleaseSummaries) == 0 {

		return clusterSummary, false, nil
	}

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return clusterSummary, false, nil
	}

	conflict := false

	currentClusterSummary := &configv1beta1.ClusterSummary{}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		err = c.Get(ctx,
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, currentClusterSummary)
		if err != nil {
			return err
		}

		clusterObjects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to fetch resources")
			return err
		}
		innerDCtx := &deploymentContext{
			clusterSummary: clusterSummary,
			clusterObjects: clusterObjects,
			mgmtResources:  mgmtResources,
		}

		var summaries []configv1beta1.HelmChartSummary
		summaries, conflict, err = buildReferencedHelmReleaseSummaries(ctx, c, chartManager.GetManagerForChart,
			clusterSummary, currentClusterSummary, innerDCtx, logger)
		if err != nil {
			return err
		}

		currentClusterSummary.Status.HelmReleaseSummaries = summaries
		return c.Status().Update(ctx, currentClusterSummary)
	})
	return currentClusterSummary, conflict, err
}

// updateStatusForNonReferencedHelmReleases walks ClusterSummary.Status entries.
// Removes any entry pointing to a helm release currently not referenced by ClusterSummary.
// No action in DryRun mode.
func updateStatusForNonReferencedHelmReleases(ctx context.Context, c client.Client,
	dCtx *deploymentContext, logger logr.Logger) (*configv1beta1.ClusterSummary, error) {

	// No-op in DryRun mode
	if dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return dCtx.clusterSummary, nil
	}

	helmInfo := func(releaseNamespace, releaseName string) string {
		return fmt.Sprintf("%s/%s", releaseNamespace, releaseName)
	}

	currentlyReferenced := make(map[string]bool)

	for i := range dCtx.clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		currentChart := dCtx.clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]
		instantiatedChart, err := getInstantiatedChartIdentity(ctx, dCtx, &currentChart, logger)
		if err != nil {
			return dCtx.clusterSummary, err
		}
		currentlyReferenced[helmInfo(instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName)] = true
	}

	// Index the in-memory FailureMessages written by walkChartsAndDeploy so they are
	// not lost when we overwrite the status from the freshly fetched currentClusterSummary.
	inMemoryFailure := make(map[string]*string, len(dCtx.clusterSummary.Status.HelmReleaseSummaries))
	for i := range dCtx.clusterSummary.Status.HelmReleaseSummaries {
		s := &dCtx.clusterSummary.Status.HelmReleaseSummaries[i]
		inMemoryFailure[helmInfo(s.ReleaseNamespace, s.ReleaseName)] = s.FailureMessage
	}

	currentClusterSummary := &configv1beta1.ClusterSummary{}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		err := c.Get(ctx,
			types.NamespacedName{Namespace: dCtx.clusterSummary.Namespace, Name: dCtx.clusterSummary.Name}, currentClusterSummary)
		if err != nil {
			return err
		}

		helmReleaseSummaries := make([]configv1beta1.HelmChartSummary, 0, len(currentClusterSummary.Status.HelmReleaseSummaries))
		for i := range currentClusterSummary.Status.HelmReleaseSummaries {
			summary := &currentClusterSummary.Status.HelmReleaseSummaries[i]
			if _, ok := currentlyReferenced[helmInfo(summary.ReleaseNamespace, summary.ReleaseName)]; ok {
				entry := *summary
				if msg, exists := inMemoryFailure[helmInfo(summary.ReleaseNamespace, summary.ReleaseName)]; exists {
					entry.FailureMessage = msg
				}
				helmReleaseSummaries = append(helmReleaseSummaries, entry)
			}
		}

		currentClusterSummary.Status.HelmReleaseSummaries = helmReleaseSummaries

		return c.Status().Update(ctx, currentClusterSummary)
	})
	if err != nil {
		return dCtx.clusterSummary, err
	}

	return currentClusterSummary, nil
}

// getHelmChartConflictManager returns a message listing ClusterProfile managing an helm chart.
// - clusterSummaryManagerName is the name of the ClusterSummary currently managing the helm chart
// (essentially what chartManager.GetManagerForChart returns, given registrations are done using ClusterSummaries)
// - clusterNamespace is the namespace of the cluster
func getHelmChartConflictManager(ctx context.Context, c client.Client,
	clusterNamespace, clusterSummaryManagerName string, logger logr.Logger) string {

	defaultMessage := "Cannot manage it. Currently managed by different ClusterProfile"
	clusterSummaryManager, err := configv1beta1.GetClusterSummary(ctx, c, clusterNamespace, clusterSummaryManagerName)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get ClusterSummary. Err: %v", clusterSummaryManagerName))
		return defaultMessage
	}

	profileOwnerRef, err := configv1beta1.GetProfileOwnerReference(clusterSummaryManager)
	if err != nil || profileOwnerRef == nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get ClusterProfile. Err: %v", clusterSummaryManagerName))
		return defaultMessage
	}

	return fmt.Sprintf("Cannot manage it. Currently managed by %s %s", profileOwnerRef.Kind, profileOwnerRef.Name)
}

// createReportForUnmanagedHelmRelease creates ReleaseReport for an un-managed (by this instance) helm release
func createReportForUnmanagedHelmRelease(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	currentChart *configv1beta1.HelmChart, logger logr.Logger) (*configv1beta1.ReleaseReport, error) {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return nil, err
	}

	report := &configv1beta1.ReleaseReport{
		ReleaseNamespace: currentChart.ReleaseNamespace, ReleaseName: currentChart.ReleaseName,
		ChartVersion: currentChart.ChartVersion, Action: string(configv1beta1.NoHelmAction),
	}
	if clusterSummaryManagerName, err := chartManager.GetManagerForChart(clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, currentChart); err == nil {
		report.Message = getHelmChartConflictManager(ctx, c, clusterSummary.Spec.ClusterNamespace,
			clusterSummaryManagerName, logger)
		report.Action = string(configv1beta1.ConflictHelmAction)
	} else if currentChart.HelmChartAction == configv1beta1.HelmChartActionInstall {
		report.Action = string(configv1beta1.InstallHelmAction)
	} else {
		report.Message = notInstalledMessage
	}

	return report, nil
}

// updateClusterReportWithHelmReports updates ClusterReport Status with HelmReports.
// This is no-op unless mode is DryRun.
func updateClusterReportWithHelmReports(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary,
	releaseReports []configv1beta1.ReleaseReport) error {

	// This is no-op unless in DryRun mode
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun {
		return nil
	}

	profileOwnerRef, err := configv1beta1.GetProfileOwnerReference(clusterSummary)
	if err != nil {
		return err
	}

	clusterReportName := clusterops.GetClusterReportName(profileOwnerRef.Kind, profileOwnerRef.Name,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType)

	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		clusterReport := &configv1beta1.ClusterReport{}
		err = c.Get(ctx,
			types.NamespacedName{Namespace: clusterSummary.Spec.ClusterNamespace, Name: clusterReportName}, clusterReport)
		if err != nil {
			return err
		}

		clusterReport.Status.ReleaseReports = releaseReports
		return c.Status().Update(ctx, clusterReport)
	})

	return err
}

func getHelmChartInstantiatedValues(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, requestedChart *configv1beta1.HelmChart,
	logger logr.Logger) (common.Values, error) {

	// Get management cluster resources once
	mgmtConfig := getManagementClusterConfig()
	mgmtClient := getManagementClusterClient()

	objects, err := fetchClusterObjects(ctx, mgmtConfig, mgmtClient, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return nil, err
	}

	instantiatedValues, err := instantiateTemplateValues(ctx, mgmtConfig, mgmtClient,
		clusterSummary, requestedChart.ChartName, requestedChart.Values, objects, mgmtResources, logger)
	if err != nil {
		return nil, err
	}

	// Create result map
	var result map[string]any
	if instantiatedValues != "" {
		err = yaml.Unmarshal([]byte(instantiatedValues), &result)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal main chart values (check if it's a valid YAML map): %w", err)
		}
	} else {
		result = make(map[string]any)
	}

	valuesFromToInstantiate, valuesFrom, err := getHelmChartValuesFrom(ctx, mgmtClient, clusterSummary,
		requestedChart, logger)
	if err != nil {
		return nil, err
	}

	for k := range valuesFrom {
		// Parse to map
		var instantiatedValuesMap map[string]any
		err = yaml.Unmarshal([]byte(valuesFrom[k]), &instantiatedValuesMap)
		if err != nil {
			return nil, err
		}

		err = mergo.Merge(&result, instantiatedValuesMap, mergo.WithOverride)
		if err != nil {
			return nil, err
		}
	}

	for k := range valuesFromToInstantiate {
		instantiatedValuesFrom, err := instantiateTemplateValues(ctx, mgmtConfig, mgmtClient,
			clusterSummary, requestedChart.ChartName, valuesFromToInstantiate[k], objects, mgmtResources, logger)
		if err != nil {
			return nil, err
		}

		// Parse to map
		var instantiatedValuesMap map[string]any
		err = yaml.Unmarshal([]byte(instantiatedValuesFrom), &instantiatedValuesMap)
		if err != nil {
			return nil, err
		}

		err = mergo.Merge(&result, instantiatedValuesMap, mergo.WithOverride)
		if err != nil {
			return nil, err
		}
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("Deploying helm charts with values %#v", result))

	return common.Values(result), nil
}

// getHelmChartValuesFrom return key-value pair from referenced ConfigMap/Secret.
// order is
func getHelmChartValuesFrom(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	helmChart *configv1beta1.HelmChart, logger logr.Logger) (valuesToInstantiate, valuesToUse []string, err error) {

	return getValuesFrom(ctx, c, clusterSummary, helmChart.ValuesFrom, logger)
}

// chartNameForResourceSummary returns the chart name to report in the ResourceSummary, where it
// must not be empty. ChartName is optional when the chart comes from a Flux source, so in that
// case fall back to the last segment of the path within the source, and then to the release name.
// The value is informational only: drift is matched to a chart by release name and namespace.
func chartNameForResourceSummary(requestedChart *configv1beta1.HelmChart) string {
	if requestedChart.ChartName != "" {
		return requestedChart.ChartName
	}

	if isReferencingFluxSource(requestedChart) {
		_, sourcePath, err := getReferencedFluxSourceFromURL(requestedChart)
		if err == nil {
			// path.Base returns "." for an empty path and "/" for a root path: neither is a name
			name := path.Base(sourcePath)
			if name != "." && name != "/" {
				return name
			}
		}
	}

	return requestedChart.ReleaseName
}

// collectResourcesFromManagedHelmChartsForDriftDetection collects resources considering all
// helm charts contained in a ClusterSummary that are currently managed by the
// ClusterProfile instance.
// Resources with "projectsveltos.io/driftDetectionIgnore" annotation won't be included
func collectResourcesFromManagedHelmChartsForDriftDetection(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary, kubeconfig string, mgmtResources map[string]*unstructured.Unstructured,
	logger logr.Logger) ([]libsveltosv1beta1.HelmResources, error) {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return nil, err
	}

	helmResources := make([]libsveltosv1beta1.HelmResources, 0, len(clusterSummary.Spec.ClusterProfileSpec.HelmCharts))

	clusterObjects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to fetch resources")
		return nil, err
	}
	innerDCtx := &deploymentContext{
		clusterSummary: clusterSummary,
		clusterObjects: clusterObjects,
		mgmtResources:  mgmtResources,
	}

	for i := range clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		currentChart := &clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]

		instantiatedChart, err := getInstantiatedChartIdentity(ctx, innerDCtx, currentChart, logger)
		if err != nil {
			return nil, err
		}

		l := logger.WithValues("chart", instantiatedChart.ChartName, "releaseNamespace", instantiatedChart.ReleaseNamespace)
		l.V(logs.LogDebug).Info("collecting resources for helm chart")
		// Conflicts are already resolved by the time this is invoked. So it is safe to call CanManageChart
		if chartManager.CanManageChart(clusterSummary, instantiatedChart) {
			credentialsPath, caPath, err := getCredentialsAndCAFiles(ctx, c, clusterSummary, instantiatedChart)
			if err != nil {
				logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to process credentials %v", err))
				return nil, err
			}

			registryOptions := &registryClientOptions{
				credentialsPath: credentialsPath, caPath: caPath,
				skipTLSVerify: getInsecureSkipTLSVerify(instantiatedChart),
				plainHTTP:     getPlainHTTP(instantiatedChart),
			}

			actionConfig, err := actionConfigInit(ctx, instantiatedChart.ReleaseNamespace, kubeconfig, registryOptions,
				getEnableClientCacheValue(instantiatedChart.Options))
			if credentialsPath != "" {
				os.Remove(credentialsPath)
			}
			if caPath != "" {
				os.Remove(caPath)
			}
			if err != nil {
				return nil, err
			}

			statusObject := action.NewStatus(actionConfig)
			rawResults, err := statusObject.Run(instantiatedChart.ReleaseName)
			if err != nil {
				return nil, err
			}
			results, ok := rawResults.(*releasev1.Release)
			if !ok {
				return nil, fmt.Errorf("unexpected release type %T", rawResults)
			}

			resources, err := collectHelmContent(results, install, false, false, logger)
			if err != nil {
				return nil, err
			}

			l.V(logs.LogDebug).Info(fmt.Sprintf("found %d resources", len(resources)))

			helmInfo := libsveltosv1beta1.HelmResources{
				ChartName:        chartNameForResourceSummary(instantiatedChart),
				ReleaseName:      instantiatedChart.ReleaseName,
				ReleaseNamespace: instantiatedChart.ReleaseNamespace,
				Resources:        unstructuredToSveltosResources(resources),
			}

			helmResources = append(helmResources, helmInfo)
		}
	}

	return helmResources, nil
}

func isHookRelevantForPreInstall(hook *releasev1.Hook) bool {
	for _, event := range hook.Events {
		switch event {
		case releasev1.HookPreInstall:
			return true
		case releasev1.HookTest,
			releasev1.HookPreUpgrade,
			releasev1.HookPreDelete,
			releasev1.HookPostDelete,
			releasev1.HookPreRollback,
			releasev1.HookPostRollback,
			releasev1.HookPostInstall,
			releasev1.HookPostUpgrade:
			return false
		}
	}
	return false
}

func isHookRelevantForPreUpgrade(hook *releasev1.Hook) bool {
	for _, event := range hook.Events {
		switch event {
		case releasev1.HookPreUpgrade:
			return true
		case releasev1.HookTest,
			releasev1.HookPreInstall,
			releasev1.HookPreDelete,
			releasev1.HookPostDelete,
			releasev1.HookPreRollback,
			releasev1.HookPostRollback,
			releasev1.HookPostInstall,
			releasev1.HookPostUpgrade:
			return false
		}
	}
	return false
}

func isHookRelevantForPostInstall(hook *releasev1.Hook) bool {
	for _, event := range hook.Events {
		switch event {
		case releasev1.HookPostInstall:
			return true
		case releasev1.HookTest,
			releasev1.HookPostUpgrade,
			releasev1.HookPreDelete,
			releasev1.HookPostDelete,
			releasev1.HookPreRollback,
			releasev1.HookPostRollback,
			releasev1.HookPreInstall,
			releasev1.HookPreUpgrade:
			return false
		}
	}
	return false
}

func isHookRelevantForPostUpgrade(hook *releasev1.Hook) bool {
	for _, event := range hook.Events {
		switch event {
		case releasev1.HookPostUpgrade:
			return true
		case releasev1.HookTest,
			releasev1.HookPostInstall,
			releasev1.HookPreDelete,
			releasev1.HookPostDelete,
			releasev1.HookPreRollback,
			releasev1.HookPostRollback,
			releasev1.HookPreInstall,
			releasev1.HookPreUpgrade:
			return false
		}
	}
	return false
}

func isHookRelevantForPreRollback(hook *releasev1.Hook) bool {
	for _, event := range hook.Events {
		switch event {
		case releasev1.HookPreRollback:
			return true
		case releasev1.HookTest,
			releasev1.HookPostInstall,
			releasev1.HookPostUpgrade,
			releasev1.HookPostDelete,
			releasev1.HookPreDelete,
			releasev1.HookPostRollback,
			releasev1.HookPreInstall,
			releasev1.HookPreUpgrade:
			return false
		}
	}
	return false
}

func isHookRelevantForPostRollback(hook *releasev1.Hook) bool {
	for _, event := range hook.Events {
		switch event {
		case releasev1.HookPostRollback:
			return true
		case releasev1.HookTest,
			releasev1.HookPreDelete,
			releasev1.HookPostInstall,
			releasev1.HookPostUpgrade,
			releasev1.HookPreRollback,
			releasev1.HookPostDelete,
			releasev1.HookPreInstall,
			releasev1.HookPreUpgrade:
			return false
		}
	}
	return false
}

func isHookRelevantForPreDelete(hook *releasev1.Hook) bool {
	for _, event := range hook.Events {
		switch event {
		case releasev1.HookPreDelete:
			return true
		case releasev1.HookTest,
			releasev1.HookPostInstall,
			releasev1.HookPostUpgrade,
			releasev1.HookPostDelete,
			releasev1.HookPreRollback,
			releasev1.HookPostRollback,
			releasev1.HookPreInstall,
			releasev1.HookPreUpgrade:
			return false
		}
	}
	return false
}

func isHookRelevantForPostDelete(hook *releasev1.Hook) bool {
	for _, event := range hook.Events {
		switch event {
		case releasev1.HookPostDelete:
			return true
		case releasev1.HookTest,
			releasev1.HookPreDelete,
			releasev1.HookPostInstall,
			releasev1.HookPostUpgrade,
			releasev1.HookPreRollback,
			releasev1.HookPostRollback,
			releasev1.HookPreInstall,
			releasev1.HookPreUpgrade:
			return false
		}
	}
	return false
}

// hasHookAnnotation checks if the resource has the helm.sh/hook annotation.
func hasHookAnnotation(obj *unstructured.Unstructured) bool {
	annts := obj.GetAnnotations()
	if annts == nil {
		return false
	}

	_, exists := annts["helm.sh/hook "]
	return exists
}

// hasHookDeleteAnnotation checks if the resource has the helm.sh/hook-delete-policy annotation.
func hasHookDeleteAnnotation(obj *unstructured.Unstructured) bool {
	annts := obj.GetAnnotations()
	if annts == nil {
		return false
	}

	_, exists := annts["helm.sh/hook-delete-policy"]
	return exists
}

func collectHelmContent(result *releasev1.Release, helmActionVar helmAction, includeHookResources bool,
	includeTestResources bool, logger logr.Logger) ([]*unstructured.Unstructured, error) {

	resources := make([]*unstructured.Unstructured, 0)
	if helmActionVar == uninstall {
		// Parse regular manifest
		mainResources, err := parseAndAppendResources(result.Manifest, logger)
		if err != nil {
			return nil, err
		}
		for i := range mainResources {
			if !hasHookAnnotation(mainResources[i]) && hasHookDeleteAnnotation(mainResources[i]) {
				logger.V(logs.LogDebug).Info(fmt.Sprintf("resource %s %s/%s has helm.sh/hook-delete-policy",
					mainResources[i].GetKind(), mainResources[i].GetNamespace(), mainResources[i].GetName()))
				resources = append(resources, mainResources[i])
			}
		}

		// if we are uninstalling, just send pre/post delete hook.
		// when pre/post delete hook resources are present, sveltos-applier
		// will: 1. apply pre delete resources, 2. wait for those to complete,
		// 3. apply post delete resources, 4. wait for those to compete,
		// 5. remove eveything else (as those non delete hook resources are not sent)
		deleteHookResources, err := collectHelmDeleteHooks(result, logger)
		if err != nil {
			return nil, err
		}

		resources = append(resources, deleteHookResources...)
		return resources, nil
	}

	if includeHookResources {
		preHookResources, err := collectPreHooks(result, helmActionVar, logger)
		if err != nil {
			return nil, err
		}
		resources = append(resources, preHookResources...)
	}

	// Parse regular manifest
	mainResources, err := parseAndAppendResources(result.Manifest, logger)
	if err != nil {
		return nil, err
	}
	for i := range mainResources {
		if !hasHookAnnotation(mainResources[i]) && hasHookDeleteAnnotation(mainResources[i]) {
			logger.V(logs.LogDebug).Info(fmt.Sprintf("resource %s %s/%s has helm.sh/hook-delete-policy",
				mainResources[i].GetKind(), mainResources[i].GetNamespace(), mainResources[i].GetName()))
			continue
		}
		resources = append(resources, mainResources[i])
	}

	if includeHookResources {
		postHookResources, err := collectPostHooks(result, helmActionVar, logger)
		if err != nil {
			return nil, err
		}
		resources = append(resources, postHookResources...)
	}

	if includeTestResources && helmActionVar != uninstall {
		testHookResources, err := collectTestHooks(result, logger)
		if err != nil {
			return nil, err
		}
		resources = append(resources, testHookResources...)
	}

	return resources, nil
}

func collectPreHooks(result *releasev1.Release, helmActionVar helmAction, logger logr.Logger,
) ([]*unstructured.Unstructured, error) {

	resources := make([]*unstructured.Unstructured, 0)
	// Parse pre-install/pre-upgrade/pre-rollback hook manifests
	for _, hook := range result.Hooks {
		var relevant bool
		switch helmActionVar {
		case install:
			relevant = isHookRelevantForPreInstall(hook)
		case upgrade:
			relevant = isHookRelevantForPreUpgrade(hook)
		case downgrade:
			relevant = isHookRelevantForPreRollback(hook)
		case uninstall:
			// nothing to do here. uninstall is processed above separately
		default:
			continue
		}

		if !relevant {
			continue
		}

		logger.V(logs.LogDebug).Info(fmt.Sprintf("Pre %s Hook Kind: %s", helmActionVar, hook.Kind))

		hookResources, err := parseAndAppendResources(hook.Manifest, logger)
		if err != nil {
			logger.Error(err, "failed to parse hook manifest")
			return nil, err
		}
		resources = append(resources, hookResources...)
	}

	return resources, nil
}

func collectPostHooks(result *releasev1.Release, helmActionVar helmAction, logger logr.Logger,
) ([]*unstructured.Unstructured, error) {

	resources := make([]*unstructured.Unstructured, 0)
	// Parse post-install/post-upgrade/post-rollback hook manifests
	for _, hook := range result.Hooks {
		var relevant bool
		switch helmActionVar {
		case install:
			relevant = isHookRelevantForPostInstall(hook)
		case upgrade:
			relevant = isHookRelevantForPostUpgrade(hook)
		case downgrade:
			relevant = isHookRelevantForPostRollback(hook)
		case uninstall:
			// nothing to do here. uninstall is processed above separately
		default:
			continue
		}

		if !relevant {
			continue
		}

		logger.V(logs.LogDebug).Info(fmt.Sprintf("Pre %s Hook Kind: %s", helmActionVar, hook.Kind))

		hookResources, err := parseAndAppendResources(hook.Manifest, logger)
		if err != nil {
			logger.Error(err, "failed to parse hook manifest")
			return nil, err
		}
		resources = append(resources, hookResources...)
	}

	return resources, nil
}

func collectTestHooks(result *releasev1.Release, logger logr.Logger) ([]*unstructured.Unstructured, error) {
	resources := make([]*unstructured.Unstructured, 0)
	for _, hook := range result.Hooks {
		isTest := false
		for _, event := range hook.Events {
			if event == releasev1.HookTest {
				isTest = true
				break
			}
		}
		if !isTest {
			continue
		}

		logger.V(logs.LogDebug).Info(fmt.Sprintf("Test Hook Kind: %s", hook.Kind))

		hookResources, err := parseAndAppendResources(hook.Manifest, logger)
		if err != nil {
			logger.Error(err, "failed to parse test hook manifest")
			return nil, err
		}
		resources = append(resources, hookResources...)
	}
	return resources, nil
}

func collectHelmDeleteHooks(result *releasev1.Release, logger logr.Logger) ([]*unstructured.Unstructured, error) {
	resources := make([]*unstructured.Unstructured, 0)

	// Parse pre delete hook manifests
	for _, hook := range result.Hooks {
		// Skip hooks not relevant for install/upgrade
		if !isHookRelevantForPreDelete(hook) {
			continue
		}

		logger.V(logs.LogDebug).Info(fmt.Sprintf("Pre delete Hook Kind: %s", hook.Kind))

		hookResources, err := parseAndAppendResources(hook.Manifest, logger)
		if err != nil {
			logger.Error(err, "failed to parse hook manifest")
			return nil, err
		}

		resources = append(resources, hookResources...)
	}

	// Parse post delete hook manifests
	for _, hook := range result.Hooks {
		// Skip hooks not relevant for install/upgrade
		if !isHookRelevantForPostDelete(hook) {
			continue
		}

		logger.V(logs.LogDebug).Info(fmt.Sprintf("Post delete Hook Kind: %s ", hook.Kind))

		hookResources, err := parseAndAppendResources(hook.Manifest, logger)
		if err != nil {
			logger.Error(err, "failed to parse hook manifest")
			return nil, err
		}

		resources = append(resources, hookResources...)
	}

	return resources, nil
}

func parseAndAppendResources(yamlStr string, logger logr.Logger) ([]*unstructured.Unstructured, error) {
	objs, err := deployer.CustomSplit(yamlStr)
	if err != nil {
		return nil, err
	}

	var resources []*unstructured.Unstructured

	for _, obj := range objs {
		policy, err := k8s_utils.GetUnstructured([]byte(obj))
		if err != nil {
			logger.Error(err, fmt.Sprintf("failed to get policy from Data %.100s", obj))
			return nil, err
		}

		if policy.GetKind() == "List" && policy.GetAPIVersion() == coreAPIVersion {
			list := &corev1.List{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(policy.Object, list); err != nil {
				return nil, err
			}

			for _, item := range list.Items {
				unstructuredObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&item)
				if err != nil {
					logger.Error(err, fmt.Sprintf("failed to convert item from corev1.List %.100s", item))
					return nil, err
				}
				u := &unstructured.Unstructured{}
				u.SetUnstructuredContent(unstructuredObj)
				resources = append(resources, u)
			}
		} else {
			resources = append(resources, policy)
		}
	}

	return resources, nil
}

func unstructuredToSveltosResources(policies []*unstructured.Unstructured) []libsveltosv1beta1.ResourceSummaryResource {
	resources := make([]libsveltosv1beta1.ResourceSummaryResource, len(policies))

	for i := range policies {
		r := libsveltosv1beta1.ResourceSummaryResource{
			Namespace:                   policies[i].GetNamespace(),
			Name:                        policies[i].GetName(),
			Kind:                        policies[i].GetKind(),
			Group:                       policies[i].GetObjectKind().GroupVersionKind().Group,
			Version:                     policies[i].GetObjectKind().GroupVersionKind().Version,
			IgnoreForConfigurationDrift: deployer.HasIgnoreConfigurationDriftAnnotation(policies[i]),
		}

		resources[i] = r
	}

	return resources
}

func getSettings(namespace string, registryOptions *registryClientOptions) *cli.EnvSettings {
	settings := cli.New()
	settings.SetNamespace(namespace)
	settings.Debug = true
	settings.RegistryConfig = registryOptions.credentialsPath

	return settings
}

func getEnableClientCacheValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.EnableClientCache
	}

	return false
}

func getWaitHelmValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.Wait
	}

	return false
}

func getPostRenderStrategyValue(options *configv1beta1.HelmOptions) configv1beta1.PostRenderStrategy {
	if options != nil {
		return options.PostRenderStrategy
	}

	return ""
}

func getWaitForJobsHelmValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.WaitForJobs
	}

	return false
}

func getTakeOwnershipHelmValue(options *configv1beta1.HelmOptions, isUpgrade bool) bool {
	if options == nil {
		return false
	}

	if isUpgrade {
		return options.UpgradeOptions.TakeOwnership
	}

	return options.InstallOptions.TakeOwnership
}

func getExistingCRDsPolicy(options *configv1beta1.HelmOptions) configv1beta1.ExistingCRDsPolicy {
	if options == nil || options.InstallOptions.ExistingCRDs == "" {
		return configv1beta1.ExistingCRDsPolicyFail
	}

	return options.InstallOptions.ExistingCRDs
}

func getCreateNamespaceHelmValue(options *configv1beta1.HelmOptions) bool {
	if options != nil && options.InstallOptions.CreateNamespace != nil {
		return *options.InstallOptions.CreateNamespace
	}

	return true // for backward compatibility
}

func getSkipCRDsHelmValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.SkipCRDs
	}

	return false
}

func getPassCredentialsToAllValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.PassCredentialsAll
	}

	return false
}

func getAtomicHelmValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.Atomic
	}

	return false
}

func getDisableHooksHelmInstallValue(options *configv1beta1.HelmOptions) bool {
	if options == nil {
		return false
	}

	if options.InstallOptions.DisableHooks {
		return true
	}

	return options.DisableHooks
}

func getDisableHooksHelmUninstallValue(options *configv1beta1.HelmOptions) bool {
	if options == nil {
		return false
	}

	if options.UninstallOptions.DisableHooks {
		return true
	}

	return options.DisableHooks
}

func getDisableHooksHelmUpgradeValue(options *configv1beta1.HelmOptions) bool {
	if options == nil {
		return false
	}

	if options.UpgradeOptions.DisableHooks {
		return true
	}

	return options.DisableHooks
}

func getDisableOpenAPIValidationValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.DisableOpenAPIValidation
	}

	return false
}

func getSkipSchemaValidation(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.SkipSchemaValidation
	}

	return false
}

func getTimeoutValue(options *configv1beta1.HelmOptions) metav1.Duration {
	if options != nil && options.Timeout != nil {
		return *options.Timeout
	}

	const helmTimeout = 5
	return metav1.Duration{Duration: helmTimeout * time.Minute}
}

func getDependenciesUpdateValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.DependencyUpdate
	}

	return false
}

func getLabelsValue(options *configv1beta1.HelmOptions) map[string]string {
	if options != nil {
		return options.Labels
	}
	return map[string]string{}
}

func getReplaceValue(options *configv1beta1.HelmOptions) bool {
	if options != nil && options.InstallOptions.Replace != nil {
		return *options.InstallOptions.Replace
	}
	return true
}

func getForceValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UpgradeOptions.Force
	}
	return false
}

func getReuseValues(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UpgradeOptions.ReuseValues
	}
	return false
}

func getResetValues(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UpgradeOptions.ResetValues
	}
	return false
}

func getResetThenReuseValues(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UpgradeOptions.ResetThenReuseValues
	}
	return false
}

func getUpgradeCRDs(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UpgradeOptions.UpgradeCRDs
	}
	return false
}

func getDescriptionValue(options *configv1beta1.HelmOptions) string {
	if options != nil {
		return options.Description
	}

	return ""
}

func getKeepHistoryValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UninstallOptions.KeepHistory
	}

	return false
}

func getDeletionPropagation(options *configv1beta1.HelmOptions) string {
	if options != nil {
		return options.UninstallOptions.DeletionPropagation
	}

	return defaultDeletionPropagation
}

func getMaxHistoryValue(options *configv1beta1.HelmOptions) int {
	if options != nil {
		maxHistory := options.UpgradeOptions.MaxHistory
		if maxHistory <= 0 {
			maxHistory = 1
		}
		return maxHistory
	}

	return defaultMaxHistory
}

// getRecoverAfterConsecutiveFailuresValue returns the number of consecutive install failures
// handleInstall tolerates, for a release it is not currently protecting (see shouldInstall),
// before uninstalling any stale release record under that name and retrying.
func getRecoverAfterConsecutiveFailuresValue(options *configv1beta1.HelmOptions) uint {
	if options != nil && options.InstallOptions.RecoverAfterConsecutiveFailures > 0 {
		return uint(options.InstallOptions.RecoverAfterConsecutiveFailures)
	}

	return defaultRecoverAfterConsecutiveFailures
}

func getCleanupOnFailValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UpgradeOptions.CleanupOnFail
	}

	return false
}

func getParallelApplyValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UpgradeOptions.ParallelApply
	}

	return false
}

// useParallelApply returns true when the upgrade can apply resources concurrently. Force uses
// replace instead of server-side apply; cleanupOnFail deletes what Helm reports as created and
// atomic rolls back through the same client: none of them is supported by the parallel path.
func useParallelApply(options *configv1beta1.HelmOptions, prevApplyMethod string) bool {
	return getParallelApplyValue(options) &&
		!getForceValue(options) &&
		!getCleanupOnFailValue(options) &&
		!getAtomicHelmValue(options) &&
		prevApplyMethod == string(releasev1.ApplyMethodServerSideApply)
}

func getSubNotesValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.UpgradeOptions.SubNotes
	}

	return false
}

func getRunTestsValue(options *configv1beta1.HelmOptions) bool {
	if options != nil {
		return options.RunTests
	}

	return false
}

// runHelmTests executes helm test hooks for the given release using action.ReleaseTesting.
// It is called after a successful install or upgrade when RunTests is enabled in HelmOptions.
// Any test failure is returned as an error, blocking the deployment lifecycle.
func runHelmTests(ctx context.Context, requestedChart *configv1beta1.HelmChart, kubeconfig string,
	registryOptions *registryClientOptions, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("running helm tests",
		"release", requestedChart.ReleaseName,
		"namespace", requestedChart.ReleaseNamespace)

	actionConfig, err := actionConfigInit(ctx, requestedChart.ReleaseNamespace, kubeconfig, registryOptions,
		getEnableClientCacheValue(requestedChart.Options))
	if err != nil {
		return err
	}

	// Log which test hooks will be executed so operators can observe what is about to run.
	// Note: test pods with hook-delete-policy "hook-succeeded" are removed immediately on
	// success, so they may never be visible on the cluster even when tests pass.
	statusObject := action.NewStatus(actionConfig)
	rawRelease, statusErr := statusObject.Run(requestedChart.ReleaseName)
	if statusErr == nil {
		if rel, ok := rawRelease.(*releasev1.Release); ok {
			var testHookNames []string
			for _, hook := range rel.Hooks {
				for _, event := range hook.Events {
					if event == releasev1.HookTest {
						testHookNames = append(testHookNames, hook.Name)
						break
					}
				}
			}
			logger.V(logs.LogDebug).Info(fmt.Sprintf("found %d test hook(s) to execute: %v",
				len(testHookNames), testHookNames))
		}
	}

	testClient := action.NewReleaseTesting(actionConfig)
	testClient.Namespace = requestedChart.ReleaseNamespace
	testClient.Timeout = getTimeoutValue(requestedChart.Options).Duration

	_, shutdown, err := testClient.Run(requestedChart.ReleaseName)
	if shutdown != nil {
		defer func() {
			if shutdownErr := shutdown(); shutdownErr != nil {
				logger.V(logs.LogDebug).Info(fmt.Sprintf("helm test shutdown error for release %s/%s: %v",
					requestedChart.ReleaseNamespace, requestedChart.ReleaseName, shutdownErr))
			}
		}()
	}
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("helm tests failed for release %s/%s: %v",
			requestedChart.ReleaseNamespace, requestedChart.ReleaseName, err))
		return fmt.Errorf("helm test failed for release %s/%s: %w",
			requestedChart.ReleaseNamespace, requestedChart.ReleaseName, err)
	}

	logger.V(logs.LogInfo).Info(fmt.Sprintf("helm tests passed for release %s/%s",
		requestedChart.ReleaseNamespace, requestedChart.ReleaseName))
	return nil
}

func getHelmInstallClient(ctx context.Context, requestedChart *configv1beta1.HelmChart, kubeconfig string,
	registryOptions *registryClientOptions, patches []libsveltosv1beta1.Patch, templateOnly bool, logger logr.Logger,
) (*action.Install, error) {

	actionConfig, err := actionConfigInit(ctx, requestedChart.ReleaseNamespace, kubeconfig, registryOptions,
		getEnableClientCacheValue(requestedChart.Options))
	if err != nil {
		return nil, err
	}

	installClient := action.NewInstall(actionConfig)
	installClient.ReleaseName = requestedChart.ReleaseName
	installClient.Namespace = requestedChart.ReleaseNamespace
	installClient.Version = requestedChart.ChartVersion
	if getWaitHelmValue(requestedChart.Options) {
		installClient.WaitStrategy = kube.LegacyStrategy
	} else {
		installClient.WaitStrategy = kube.HookOnlyStrategy
	}
	installClient.WaitForJobs = getWaitForJobsHelmValue(requestedChart.Options)
	installClient.CreateNamespace = getCreateNamespaceHelmValue(requestedChart.Options)
	installClient.SkipCRDs = getSkipCRDsHelmValue(requestedChart.Options)
	installClient.RollbackOnFailure = getAtomicHelmValue(requestedChart.Options)
	installClient.DisableHooks = getDisableHooksHelmInstallValue(requestedChart.Options)
	installClient.DisableOpenAPIValidation = getDisableOpenAPIValidationValue(requestedChart.Options)
	installClient.Timeout = getTimeoutValue(requestedChart.Options).Duration
	installClient.SkipSchemaValidation = getSkipSchemaValidation(requestedChart.Options)
	installClient.Replace = getReplaceValue(requestedChart.Options)
	installClient.Labels = getLabelsValue(requestedChart.Options)
	installClient.Description = getDescriptionValue(requestedChart.Options)
	installClient.PassCredentialsAll = getPassCredentialsToAllValue(requestedChart.Options)
	installClient.TakeOwnership = getTakeOwnershipHelmValue(requestedChart.Options, false)
	installClient.ServerSideApply = true
	installClient.ForceConflicts = true
	if actionConfig.RegistryClient != nil {
		installClient.SetRegistryClient(actionConfig.RegistryClient)
	}
	installClient.InsecureSkipTLSVerify = registryOptions.skipTLSVerify
	installClient.PlainHTTP = registryOptions.plainHTTP
	installClient.CaFile = registryOptions.caPath

	if len(patches) > 0 {
		installClient.PostRenderer = &patcher.CustomPatchPostRenderer{Patches: patches}
		installClient.PostRenderStrategy = action.PostRenderStrategy(getPostRenderStrategyValue(requestedChart.Options))
	}

	if templateOnly {
		currentVersion, err := k8s_utils.GetKubernetesVersion(ctx, getManagementClusterConfig(), logger)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to get management cluster Kubernetes version", err)
		}
		// We simply want to get list of resources that would be deployed. This is to prepare
		// what agent for a SveltosCluster in pull mode needs to deploy
		installClient.DryRunStrategy = action.DryRunClient
		installClient.IncludeCRDs = true
		installClient.KubeVersion, err = common.ParseKubeVersion(currentVersion)
		if err != nil {
			return nil, err
		}
	}

	return installClient, nil
}

func getHelmUpgradeClient(requestedChart *configv1beta1.HelmChart, actionConfig *action.Configuration,
	registryOptions *registryClientOptions, patches []libsveltosv1beta1.Patch) *action.Upgrade {

	upgradeClient := action.NewUpgrade(actionConfig)
	upgradeClient.Install = true
	upgradeClient.Namespace = requestedChart.ReleaseNamespace
	upgradeClient.Version = requestedChart.ChartVersion
	if getWaitHelmValue(requestedChart.Options) {
		upgradeClient.WaitStrategy = kube.LegacyStrategy
	} else {
		upgradeClient.WaitStrategy = kube.HookOnlyStrategy
	}
	upgradeClient.WaitForJobs = getWaitForJobsHelmValue(requestedChart.Options)
	upgradeClient.SkipCRDs = getSkipCRDsHelmValue(requestedChart.Options)
	upgradeClient.RollbackOnFailure = getAtomicHelmValue(requestedChart.Options)
	upgradeClient.DisableHooks = getDisableHooksHelmUpgradeValue(requestedChart.Options)
	upgradeClient.DisableOpenAPIValidation = getDisableOpenAPIValidationValue(requestedChart.Options)
	upgradeClient.Timeout = getTimeoutValue(requestedChart.Options).Duration
	upgradeClient.SkipSchemaValidation = getSkipSchemaValidation(requestedChart.Options)
	upgradeClient.ResetValues = getResetValues(requestedChart.Options)
	upgradeClient.ReuseValues = getReuseValues(requestedChart.Options)
	upgradeClient.ResetThenReuseValues = getResetThenReuseValues(requestedChart.Options)
	force := getForceValue(requestedChart.Options)
	upgradeClient.ForceReplace = force
	upgradeClient.Labels = getLabelsValue(requestedChart.Options)
	upgradeClient.Description = getDescriptionValue(requestedChart.Options)
	upgradeClient.MaxHistory = getMaxHistoryValue(requestedChart.Options)
	upgradeClient.CleanupOnFail = getCleanupOnFailValue(requestedChart.Options)
	upgradeClient.SubNotes = getSubNotesValue(requestedChart.Options)
	upgradeClient.InsecureSkipTLSVerify = registryOptions.skipTLSVerify
	upgradeClient.PlainHTTP = registryOptions.plainHTTP
	upgradeClient.CaFile = registryOptions.caPath
	upgradeClient.PassCredentialsAll = getPassCredentialsToAllValue(requestedChart.Options)
	upgradeClient.TakeOwnership = getTakeOwnershipHelmValue(requestedChart.Options, true)
	if force {
		// ForceReplace (delete+recreate) is rejected by the Helm SDK when combined
		// with server-side apply or ForceConflicts; disable both in that case.
		upgradeClient.ServerSideApply = stringFalse
		upgradeClient.ForceConflicts = false
	} else {
		upgradeClient.ServerSideApply = stringTrue
		upgradeClient.ForceConflicts = true
	}

	if actionConfig.RegistryClient != nil {
		upgradeClient.SetRegistryClient(actionConfig.RegistryClient)
	}

	if len(patches) > 0 {
		upgradeClient.PostRenderer = &patcher.CustomPatchPostRenderer{Patches: patches}
		upgradeClient.PostRenderStrategy = action.PostRenderStrategy(getPostRenderStrategyValue(requestedChart.Options))
	}

	return upgradeClient
}

// getHelmUninstallClient builds the Helm uninstall client. forceDisableHooks must be true
// when the uninstall is recovering from a release whose state we do not trust (see
// recoverRelease): the release being uninstalled was found pending/uninstalling/unknown,
// meaning its Hooks come from a Secret that is not known to reflect what Sveltos actually
// deployed. Anyone able to write Secrets in the release namespace can set those Hooks, so
// running them would execute attacker-controlled manifests with Sveltos' own, usually far
// more privileged, credentials for the managed cluster. requestedChart.Options' DisableHooks
// setting must not override this: it reflects what the admin wants for a normal deploy or
// uninstall of a release whose content Sveltos itself produced, not for clearing a release
// state that cannot be trusted.
func getHelmUninstallClient(requestedChart *configv1beta1.HelmChart, actionConfig *action.Configuration,
	forceDisableHooks bool) *action.Uninstall {

	uninstallClient := action.NewUninstall(actionConfig)
	uninstallClient.DryRun = false
	uninstallClient.WaitStrategy = kube.HookOnlyStrategy
	if requestedChart != nil {
		uninstallClient.Timeout = getTimeoutValue(requestedChart.Options).Duration
		uninstallClient.Description = getDescriptionValue(requestedChart.Options)
		if getWaitHelmValue(requestedChart.Options) {
			uninstallClient.WaitStrategy = kube.LegacyStrategy
		}
		uninstallClient.DisableHooks = getDisableHooksHelmUninstallValue(requestedChart.Options)
		uninstallClient.KeepHistory = getKeepHistoryValue(requestedChart.Options)
		uninstallClient.DeletionPropagation = getDeletionPropagation(requestedChart.Options)
	}
	if forceDisableHooks {
		uninstallClient.DisableHooks = true
	}
	return uninstallClient
}

// desiredValuesAreSubset returns true when every key-value pair in desired is present
// with an equal value in full. Nested maps are checked recursively. This lets Sveltos
// confirm that the values it would set are already reflected in the deployed release's
// coalesced values (chart defaults + user Config) without requiring an exact full match.
func desiredValuesAreSubset(desired, full map[string]interface{}) bool {
	for k, dv := range desired {
		fv, ok := full[k]
		if !ok {
			return false
		}
		dm, desiredIsMap := dv.(map[string]interface{})
		fm, fullIsMap := fv.(map[string]interface{})
		if desiredIsMap && fullIsMap {
			if !desiredValuesAreSubset(dm, fm) {
				return false
			}
		} else if !reflect.DeepEqual(dv, fv) {
			return false
		}
	}
	return true
}

func getHelmChartValuesHash(ctx context.Context, c client.Client, instantiatedChart *configv1beta1.HelmChart,
	clusterSummary *configv1beta1.ClusterSummary, mgmtResources map[string]*unstructured.Unstructured,
	logger logr.Logger) ([]byte, error) {

	valuesHash, err := getHelmChartInstantiatedValues(ctx, clusterSummary, mgmtResources, instantiatedChart, logger)
	if err != nil {
		return nil, err
	}

	valuesAsString, err := valuesHash.YAML()
	if err != nil {
		return nil, err
	}

	h := sha256.New()
	h.Write([]byte(valuesAsString))
	return h.Sum(nil), nil
}

// getHelmChartHashes returns the hash of the values and the hash of the patches of the chart.
// They must be computed before the chart is deployed, so that they describe what the deployment
// reads and not what the values and patches have become by the time it completes.
func getHelmChartHashes(ctx context.Context, requestedChart *configv1beta1.HelmChart,
	dCtx *deploymentContext, logger logr.Logger) (valuesHash, patchesHash []byte, err error) {

	valuesHash, err = getHelmChartValuesHash(ctx, getManagementClusterClient(), requestedChart,
		dCtx.clusterSummary, dCtx.mgmtResources, logger)
	if err != nil {
		return nil, nil, err
	}

	patchesHash, err = getHelmChartPatchesHash(ctx, dCtx.clusterSummary, dCtx.mgmtResources, logger)
	if err != nil {
		return nil, nil, err
	}

	return valuesHash, patchesHash, nil
}

// updateValueHashOnHelmChartSummary stores valuesHash and patchesHash in the status of the chart.
// They are advanced here, on a successful deploy. buildReferencedHelmReleaseSummaries only ever
// carries the stored hashes forward, it never recomputes them, so this is the only place they catch
// up to what was actually just applied. The hashes are computed by the caller (getHelmChartHashes)
// before deploying and are not recomputed here: a values change made while the chart was being
// deployed must still be seen as a difference by the next reconciliation.
func updateValueHashOnHelmChartSummary(ctx context.Context, requestedChart *configv1beta1.HelmChart,
	currentRelease *releaseInfo, valuesHash, patchesHash []byte, dCtx *deploymentContext,
	logger logr.Logger) error {

	c := getManagementClusterClient()

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return err
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentClusterSummary := &configv1beta1.ClusterSummary{}
		getErr := c.Get(ctx,
			types.NamespacedName{Namespace: dCtx.clusterSummary.Namespace, Name: dCtx.clusterSummary.Name}, currentClusterSummary)
		if getErr != nil {
			return getErr
		}

		// Correct a Conflict left over from the start of this pass, but only while this
		// ClusterSummary really is the chart's manager. deploySingleChart checks ownership
		// before deploying; re-check it here, at the write, so the guarantee does not rest on
		// that staying the only caller. Without the correction the entry latches: the feature
		// ends Provisioned with an unchanged hash, so shouldRedeploy never runs the Helm
		// handler again to recompute it. DryRun is excluded because it can pass the ownership
		// check without ever registering, and it no-ops the two functions that otherwise
		// maintain these entries.
		isManager := dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun &&
			chartManager.CanManageChart(dCtx.clusterSummary, requestedChart)

		for i := range currentClusterSummary.Status.HelmReleaseSummaries {
			rs := &currentClusterSummary.Status.HelmReleaseSummaries[i]
			if rs.ReleaseName == requestedChart.ReleaseName &&
				rs.ReleaseNamespace == requestedChart.ReleaseNamespace {

				rs.ValuesHash = valuesHash
				rs.PatchesHash = patchesHash
				recordHelmChartApply(rs, currentRelease)
				if isManager {
					rs.Status = configv1beta1.HelmChartStatusManaging
					rs.ConflictMessage = ""
				}
				setResolvedHelmChartIdentity(ctx, c, dCtx.clusterSummary, rs, requestedChart, currentRelease, logger)
			}
		}

		return c.Status().Update(ctx, currentClusterSummary)
	})
}

// setResolvedHelmChartIdentity records, on rs, the fully resolved (post-template) chart
// identity and credentials used to produce this release, plus the actually deployed chart
// version. This lets a periodic, unrelated checker (see helmchart_outdated_check.go) compare
// against the upstream repository/registry without ever having to resolve Go templates
// itself. Never set for Flux-source-backed charts, since Sveltos ignores ChartVersion and
// leaves version resolution to Flux in that case.
func setResolvedHelmChartIdentity(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	rs *configv1beta1.HelmChartSummary, requestedChart *configv1beta1.HelmChart, currentRelease *releaseInfo,
	logger logr.Logger) {

	if isReferencingFluxSource(requestedChart) {
		return
	}

	previousChartName := rs.ChartName
	previousChartVersion := rs.ChartVersion

	rs.ChartName = requestedChart.ChartName
	rs.RepositoryName = requestedChart.RepositoryName
	rs.RepoURL = requestedChart.RepositoryURL

	if currentRelease != nil {
		rs.ChartVersion = currentRelease.ChartVersion
	}

	if rs.ChartVersion != previousChartVersion {
		clearStaleOutdatedVersionInfo(clusterSummary, rs, previousChartName, logger)
	}

	rs.CredentialsSecretRef = nil
	if requestedChart.RegistryCredentialsConfig != nil && requestedChart.RegistryCredentialsConfig.CredentialsSecretRef != nil {
		// CredentialsSecretRef.Namespace may still be empty here (meaning "implicit cluster
		// namespace", resolved on demand wherever this is used for a deploy, e.g.
		// createRegistryClientOptions). Resolve it to a concrete namespace now, while
		// clusterSummary is in scope, so a later, cluster-agnostic checker never needs to
		// repeat this resolution.
		secretRef := requestedChart.RegistryCredentialsConfig.CredentialsSecretRef
		resolvedNamespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, c,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			secretRef.Namespace, clusterSummary.Spec.ClusterType)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to resolve credentials secret namespace: %v", err))
		} else {
			rs.CredentialsSecretRef = &corev1.SecretReference{
				Namespace: resolvedNamespace,
				Name:      secretRef.Name,
			}
		}
	}
}

// clearStaleOutdatedVersionInfo nils out rs's LatestVersion/LatestPatchVersion/LastCheckedTime
// and, if they were set, deletes the matching outdatedHelmChartGauge series. Called whenever a
// deploy changes ChartVersion: the periodic checker (helmchart_outdated_check.go) only
// re-evaluates a chart on its own interval, so without this a chart just upgraded to what was
// previously flagged as the latest version would keep reading as outdated - in both status and
// the metric - until the next pass.
func clearStaleOutdatedVersionInfo(clusterSummary *configv1beta1.ClusterSummary, rs *configv1beta1.HelmChartSummary,
	previousChartName string, logger logr.Logger) {

	if rs.LatestVersion != nil || rs.LatestPatchVersion != nil {
		profileOwnerRef, err := configv1beta1.GetProfileOwnerReference(clusterSummary)
		if err != nil {
			logger.V(logs.LogInfo).Info(
				fmt.Sprintf("failed to get profile owner reference while clearing stale outdated-version info: %v", err))
		} else {
			profileNamespace := ""
			if profileOwnerRef.Kind == configv1beta1.ProfileKind {
				profileNamespace = clusterSummary.Namespace
			}
			clearOutdatedHelmChart(profileOwnerRef.Kind, profileNamespace, profileOwnerRef.Name,
				string(clusterSummary.Spec.ClusterType), clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
				previousChartName, rs.ReleaseNamespace, rs.ReleaseName)
		}
	}

	rs.LatestVersion = nil
	rs.LatestPatchVersion = nil
	rs.LastCheckedTime = nil
}

// getHelmChartPatchesHash returns the same hex-string-as-bytes encoding buildReferencedHelmReleaseSummaries
// stores in HelmChartSummary.PatchesHash (getPatchesHash already returns a hex-encoded sha256 digest), so
// the two are directly comparable. Do not hash patchesHash again here, that would compare a hex(sha256(...))
// value against a sha256(hex(sha256(...))) value, which can never be equal regardless of whether patches changed.
//
// mgmtResources must be the templateResourceRefs copy the patches are (or were) deployed from: reading
// the resources again here would let a change made while the charts are being deployed end up in the
// stored hash, though not in what was deployed, and the next reconciliation would never upgrade.
func getHelmChartPatchesHash(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) ([]byte, error) {

	patchesHash, err := getPatchesHash(ctx, clusterSummary, mgmtResources, logger)
	if err != nil {
		return nil, err
	}

	return []byte(patchesHash), nil
}

func getCredentialsAndCAFiles(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	requestedChart *configv1beta1.HelmChart) (credentialsPath, caPath string, err error) {

	c, err = getReferenceClient(c, clusterSummary)
	if err != nil {
		return "", "", err
	}

	credentialsPath, err = createFileWithCredentials(ctx, c, clusterSummary, requestedChart)
	if err != nil {
		return "", "", err
	}

	caPath, err = createFileWithCA(ctx, c, clusterSummary, requestedChart)
	if err != nil {
		return "", "", err
	}

	return credentialsPath, caPath, nil
}

// createFileWithCredentials fetches the credentials from a Secret and writes it to a temporary file.
// Returns the path to the temporary file.
func createFileWithCredentials(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	requestedChart *configv1beta1.HelmChart) (string, error) {

	if requestedChart.RegistryCredentialsConfig == nil ||
		requestedChart.RegistryCredentialsConfig.CredentialsSecretRef == nil {

		return "", nil
	}
	credSecretRef := requestedChart.RegistryCredentialsConfig.CredentialsSecretRef
	namespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, c,
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		requestedChart.RegistryCredentialsConfig.CredentialsSecretRef.Namespace, clusterSummary.Spec.ClusterType)
	if err != nil {
		return "", err
	}

	secret := &corev1.Secret{}
	err = c.Get(ctx,
		types.NamespacedName{
			Namespace: namespace,
			Name:      credSecretRef.Name,
		},
		secret)
	if err != nil {
		return "", err
	}

	if secret.Type != corev1.SecretTypeDockerConfigJson {
		return "", nil
	}

	if secret.Data == nil {
		return "", errors.New(fmt.Sprintf("secret %s/%s referenced in HelmChart section contains no data",
			namespace, credSecretRef.Name))
	}

	if requestedChart.RegistryCredentialsConfig.Key != "" {
		if _, ok := secret.Data[requestedChart.RegistryCredentialsConfig.Key]; !ok {
			return "", errors.New(fmt.Sprintf("secret %s/%s referenced in HelmChart has no key %s",
				namespace, credSecretRef.Name, requestedChart.RegistryCredentialsConfig.Key))
		}
		return createTemporaryFile(requestedChart.RegistryCredentialsConfig.Key,
			secret.Data[requestedChart.RegistryCredentialsConfig.Key])
	}

	for k := range secret.Data {
		return createTemporaryFile("config-*.json", secret.Data[k])
	}

	return "", nil
}

// createFileWithCA fetches the CA certificate from a Secret and writes it to a temporary file.
// Returns the path to the temporary file.
func createFileWithCA(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	requestedChart *configv1beta1.HelmChart) (string, error) {

	if requestedChart.RegistryCredentialsConfig == nil {
		return "", nil
	}

	if requestedChart.RegistryCredentialsConfig.CASecretRef == nil {
		return "", nil
	}

	namespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, c,
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		requestedChart.RegistryCredentialsConfig.CASecretRef.Namespace, clusterSummary.Spec.ClusterType)
	if err != nil {
		return "", err
	}

	secret := &corev1.Secret{}
	err = c.Get(ctx,
		types.NamespacedName{
			Namespace: namespace,
			Name:      requestedChart.RegistryCredentialsConfig.CASecretRef.Name,
		},
		secret)
	if err != nil {
		return "", err
	}

	if secret.Data == nil {
		return "", errors.New(fmt.Sprintf("secret %s/%s referenced in HelmChart section contains no data",
			requestedChart.RegistryCredentialsConfig.CASecretRef.Namespace,
			requestedChart.RegistryCredentialsConfig.CASecretRef.Name))
	}

	const key = "ca.crt"
	_, ok := secret.Data[key]
	if !ok {
		return "", errors.New(fmt.Sprintf("secret %s/%s referenced in HelmChart section contains no key %s",
			requestedChart.RegistryCredentialsConfig.CASecretRef.Namespace,
			requestedChart.RegistryCredentialsConfig.CASecretRef.Name, key))
	}

	return createTemporaryFile("ca-*.crt", secret.Data[key])
}

func createTemporaryFile(pattern string, data []byte) (string, error) {
	tmpfile, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	defer tmpfile.Close()

	if _, err := tmpfile.Write(data); err != nil {
		return "", err
	}

	return tmpfile.Name(), nil
}

func getInsecureSkipTLSVerify(currentChart *configv1beta1.HelmChart) bool {
	if currentChart.RegistryCredentialsConfig == nil {
		return configv1beta1.RegistryCredentialsConfig{}.InsecureSkipTLSVerify
	}

	return currentChart.RegistryCredentialsConfig.InsecureSkipTLSVerify
}

func getPlainHTTP(currentChart *configv1beta1.HelmChart) bool {
	if currentChart.RegistryCredentialsConfig == nil {
		return configv1beta1.RegistryCredentialsConfig{}.PlainHTTP
	}

	return currentChart.RegistryCredentialsConfig.PlainHTTP
}

// chartNameContainsRepositoryName checks if chartName starts with repositoryName
// followed by a '/'. This indicates that the repository name is already
// prefixed in the chartName.
func chartNameContainsRepositoryName(chartName, repositoryName string) bool {
	// To avoid issues with repositoryName potentially being a substring of another part
	// of the chartName (e.g., "myrepo/foo-repo/chart" and "repo"),
	// we specifically check for "repositoryName/" prefix.
	prefix := repositoryName + "/"
	return strings.HasPrefix(chartName, prefix)
}

// removeRepositoryNameFromChartName removes the repositoryName prefix
// from the chartName if it exists.
func removeRepositoryNameFromChartName(chartName, repositoryName string) string {
	prefix := repositoryName + "/"
	if strings.HasPrefix(chartName, prefix) {
		return strings.TrimPrefix(chartName, prefix)
	}
	return chartName // Return original chartName if prefix not found
}

// ensureRepositoryNamePrefix appends "repositoryName/" to chartName
// if it's not already present.
func ensureRepositoryNamePrefix(chartName, repositoryName string) string {
	// If repositoryName is empty, there's no prefix to add, so return chartName as is.
	if repositoryName == "" {
		return chartName
	}

	// If the chartName already contains the repositoryName prefix, return it as is.
	if chartNameContainsRepositoryName(chartName, repositoryName) {
		return chartName
	}

	// Otherwise, prepend the repositoryName and a slash.
	return repositoryName + "/" + chartName
}

// getHelmChartAndRepoName returns helm repo URL and chart name
func getHelmChartAndRepoName(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary, //nolint: gocritic // ignore
	requestedChart *configv1beta1.HelmChart, logger logr.Logger) (string, string, string, error) {

	tmpDir := ""
	chartName := requestedChart.ChartName
	repoURL := requestedChart.RepositoryURL
	if registry.IsOCI(repoURL) {
		u, err := url.Parse(repoURL)
		if err != nil {
			return "", "", "", err
		}

		if chartNameContainsRepositoryName(chartName, requestedChart.RepositoryName) {
			u.Path = path.Join(u.Path, removeRepositoryNameFromChartName(chartName, requestedChart.RepositoryName))
		} else {
			u.Path = path.Join(u.Path, chartName)
		}
		chartName = u.String()
		repoURL = ""
	} else if !chartNameContainsRepositoryName(chartName, requestedChart.RepositoryName) {
		chartName = ensureRepositoryNamePrefix(chartName, requestedChart.RepositoryName)
	}

	clusterNamespace := clusterSummary.Spec.ClusterNamespace
	clusterName := clusterSummary.Spec.ClusterName
	clusterType := clusterSummary.Spec.ClusterType

	if isReferencingFluxSource(requestedChart) {
		sourceRef, repoPath, err := getReferencedFluxSourceFromURL(requestedChart)
		if err != nil {
			return "", "", "", err
		}

		if sourceRef == nil {
			return "", "", "", fmt.Errorf("flux source not found in repository URL %q", requestedChart.RepositoryURL)
		}

		namespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, getManagementClusterClient(),
			clusterNamespace, clusterName, sourceRef.Namespace, clusterType)
		if err != nil {
			return "", "", "", fmt.Errorf("failed to instantiate namespace: %w", err)
		}

		name, err := libsveltostemplate.GetReferenceResourceName(ctx, getManagementClusterClient(),
			clusterNamespace, clusterName, sourceRef.Name, clusterType)
		if err != nil {
			return "", "", "", fmt.Errorf("failed to instantiate name: %w", err)
		}

		referenceClient, err := getReferenceClient(getManagementClusterClient(), clusterSummary)
		if err != nil {
			return "", "", "", err
		}

		source, err := getSource(ctx, referenceClient, namespace, name, sourceRef.Kind)
		if err != nil {
			return "", "", "", err
		}

		if source == nil {
			// ClusterSummary is reconciled again when the Flux source is created (see ReferenceMap),
			// so there is no need to retry until then.
			return "", "", "", handleReferenceError(newSourceNotFoundError(sourceRef.Kind, name),
				sourceRef.Kind, namespace, name, false, logger)
		}

		s := source.(sourcev1.Source)
		tmpDir, err = prepareFileSystemWithFluxSource(ctx, s, logger)
		if err != nil {
			return "", "", "", err
		}

		chartName = repoPath
		repoURL = ""
	}

	return tmpDir, chartName, repoURL, nil
}

func doLogin(registryOptions *registryClientOptions, releaseNamespace, registryURL string) error {
	if registry.IsOCI(registryURL) {
		registryClient, err := getRegistryClient(releaseNamespace, registryOptions, true)
		if err != nil {
			return err
		}

		cfg := &action.Configuration{
			RegistryClient: registryClient,
		}

		return action.NewRegistryLogin(cfg).Run(os.Stderr,
			registryOptions.hostname,
			registryOptions.username,
			registryOptions.password,
			action.WithCertFile(""),
			action.WithKeyFile(""),
			action.WithCAFile(registryOptions.caPath),
			action.WithInsecure(registryOptions.skipTLSVerify))
	}

	return nil
}

// usernameAndPasswordFromSecret derives authentication data from a Secret to login to an OCI registry. This Secret
// may either hold "username" and "password" fields or be of the corev1.SecretTypeDockerConfigJson type and hold
// a corev1.DockerConfigJsonKey field with a complete Docker configuration. If both, "username" and "password" are
// empty a nil error will be returned.
// Credit to https://github.com/kubepack/lib-helm
func getUsernameAndPasswordFromSecret(hostname string, secret *corev1.Secret) (username, password string, err error) {
	if secret.Type == corev1.SecretTypeDockerConfigJson {
		dockerCfg, err := dockerconfig.LoadFromReader(bytes.NewReader(secret.Data[corev1.DockerConfigJsonKey]))
		if err != nil {
			return "", "", fmt.Errorf("unable to load Docker config from Secret '%s': %w", secret.Name, err)
		}
		authConfig, err := dockerCfg.GetAuthConfig(hostname)
		if err != nil {
			return "", "", fmt.Errorf("unable to get authentication data from Secret '%s': %w", secret.Name, err)
		}

		// Make sure that the obtained auth config is for the requested host.
		// When the docker config does not contain the credentials for a host,
		// the credential store returns an empty auth config.
		// Refer: https://github.com/docker/cli/blob/v20.10.16/cli/config/credentials/file_store.go#L44
		if credentials.ConvertToHostname(authConfig.ServerAddress) != hostname {
			return "", "", fmt.Errorf("no auth config for '%s' in the docker-registry Secret '%s'", hostname, secret.Name)
		}
		username = authConfig.Username
		password = authConfig.Password
	} else {
		username, password = string(secret.Data["username"]), string(secret.Data["password"])
	}
	switch {
	case username == "" && password == "":
		return "", "", nil
	case username == "" || password == "":
		return "", "", fmt.Errorf("invalid '%s' secret data: required fields 'username' and 'password'", secret.Name)
	}
	return username, password, nil
}

// requeueLowerTierChallengers checks all ClusterSummaries registered for the same chart in the
// same cluster. Any challenger whose tier is lower than the current manager's tier now has higher
// ownership priority, so it is requeued: its status is reset to Provisioning and its cached
// deployer result is cleared, letting it re-evaluate ownership on the next reconciliation.
//
// This is needed when the managing ClusterSummary's tier increases: it was previously the winner
// but may no longer be, yet CanManageChart still returns true (it is still at position 0 in the
// in-memory chart manager). Without this call the challenger stays stuck in FailedNonRetriable
// indefinitely because its own config hash has not changed.
// requeueLowerTierChallengers returns true if at least one lower-tier challenger was requeued.
// When transferOwnership is true the chartManager is also updated to make each winning challenger
// the current manager, so that the caller's next deploy cycle skips this chart.
// Pass transferOwnership=false from goroutine deploy paths; the transfer must happen only after
// sveltos-applier has processed the ConfigurationGroup (i.e. from proceedDeployingFeatureInPullMode).
func requeueLowerTierChallengers(ctx context.Context, c client.Client,
	manager *configv1beta1.ClusterSummary, helmChart *configv1beta1.HelmChart,
	transferOwnership bool, logger logr.Logger) (bool, error) {

	chartMgr, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return false, err
	}

	registered := chartMgr.GetRegisteredClusterSummariesForChart(
		manager.Spec.ClusterNamespace, manager.Spec.ClusterName,
		manager.Spec.ClusterType, helmChart)

	requeued := false
	for _, csName := range registered {
		if csName == manager.Name {
			continue
		}
		challenger := &configv1beta1.ClusterSummary{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: manager.Namespace, Name: csName}, challenger); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return false, err
		}
		if deployer.HasHigherOwnershipPriority(manager.Spec.ClusterProfileSpec.Tier,
			challenger.Spec.ClusterProfileSpec.Tier) {

			logger.V(logs.LogDebug).Info(fmt.Sprintf(
				"requeuing lower-tier challenger %s (tier %d) since current manager %s now has higher tier %d",
				challenger.Name, challenger.Spec.ClusterProfileSpec.Tier,
				manager.Name, manager.Spec.ClusterProfileSpec.Tier))
			if err := requeueClusterSummary(ctx, c, libsveltosv1beta1.FeatureHelm, challenger, logger); err != nil {
				logger.V(logs.LogInfo).Error(err, fmt.Sprintf("failed to requeue challenger %s", challenger.Name))
				continue
			}
			if transferOwnership {
				// Transfer chartManager ownership so the current manager stops staging this chart
				// on the next deploy cycle. Without this the manager remains at position 0 in the
				// in-memory chartManager and keeps redeploying the chart, causing an infinite
				// Provisioning loop.
				chartMgr.SetManagerForChart(challenger, helmChart)
			}
			requeued = true
		}
	}

	return requeued, nil
}

// requeueLowerTierChallengersForProfile iterates over all helm releases currently managed by
// clusterSummary and requeues any registered challenger that now has higher ownership priority
// (lower tier number). Returns true if at least one challenger was requeued.
func requeueLowerTierChallengersForProfile(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary, logger logr.Logger) (bool, error) {

	chartMgr, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return false, err
	}

	managedReleases := chartMgr.GetManagedHelmReleases(clusterSummary)

	requeued := false
	for i := range managedReleases {
		helmChart := &configv1beta1.HelmChart{
			ReleaseNamespace: managedReleases[i].Namespace,
			ReleaseName:      managedReleases[i].Name,
		}
		r, err := requeueLowerTierChallengers(ctx, c, clusterSummary, helmChart, true, logger)
		if err != nil {
			return false, err
		}
		if r {
			requeued = true
		}
	}

	return requeued, nil
}

func requeueAllOtherClusterSummaries(ctx context.Context, c client.Client,
	namespace string, clusterSummaryNames []string, logger logr.Logger) error {

	for i := range clusterSummaryNames {
		name := &clusterSummaryNames[i]

		cs := &configv1beta1.ClusterSummary{}
		err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: *name}, cs)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}

		err = requeueClusterSummary(ctx, c, libsveltosv1beta1.FeatureHelm, cs, logger)
		if err != nil {
			return err
		}
	}

	return nil
}

// requeueWaitingClusterSummaries requeues the ClusterSummaries which were waiting to manage a helm release
// clusterSummary was managing and has just given up (it has been uninstalled, or is not referenced anymore).
// A conflict on a helm chart is a non retriable error: a ClusterSummary which lost it is reconciled again only
// when told so. clusterSummary tells the ClusterSummaries registered at the time it decided whether to
// uninstall. Any ClusterSummary registering after that decision, while the uninstall was still going on, would
// otherwise be left waiting for a manager which is gone.
// A failure is only logged: the ClusterSummary being cleaned up cannot be retried.
func requeueWaitingClusterSummaries(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	waiting []string, logger logr.Logger) {

	if len(waiting) == 0 {
		return
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("requeue ClusterSummaries waiting for helm releases released by %s: %v",
		clusterSummary.Name, waiting))
	err := requeueAllOtherClusterSummaries(ctx, c, clusterSummary.Spec.ClusterNamespace, waiting, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to requeue ClusterSummaries waiting for released helm releases")
	}
}

// evaluateValuesDiff evaluates and returns diff between Helm values
func evaluateValuesDiff(ctx context.Context, currentValues map[string]interface{},
	clusterSummary *configv1beta1.ClusterSummary, mgmtResources map[string]*unstructured.Unstructured,
	requestedChart *configv1beta1.HelmChart, kubeconfig string, registryOptions *registryClientOptions,
	logger logr.Logger) (string, error) {

	settings := getSettings(requestedChart.ReleaseNamespace, registryOptions)

	err := repoAddOrUpdate(settings, requestedChart.RepositoryName,
		requestedChart.RepositoryURL, registryOptions, logger)
	if err != nil {
		return "", err
	}

	var values common.Values
	values, err = getHelmChartInstantiatedValues(ctx, clusterSummary, mgmtResources, requestedChart, logger)
	if err != nil {
		return "", err
	}

	r, err := installRelease(ctx, clusterSummary, settings, requestedChart, kubeconfig, registryOptions,
		values, mgmtResources, false, logger)
	if err != nil {
		return "", err
	}

	proposedValues := r.Config

	return valuesDiff(currentValues, proposedValues)
}

// valuesDiff evaluates and returns values diff
func valuesDiff(from, to map[string]interface{}) (string, error) {
	if from == nil {
		from = map[string]interface{}{}
	}
	if to == nil {
		to = map[string]interface{}{}
	}

	fromTempFile, err := os.CreateTemp("", "from-temp-file-")
	if err != nil {
		return "", err
	}
	defer os.Remove(fromTempFile.Name()) // Clean up the file after use
	fromWriter := io.Writer(fromTempFile)
	err = printMap(from, fromWriter)
	if err != nil {
		return "", err
	}

	toTempFile, err := os.CreateTemp("", "to-temp-file-")
	if err != nil {
		return "", err
	}
	defer os.Remove(toTempFile.Name()) // Clean up the file after use
	toWriter := io.Writer(toTempFile)
	err = printMap(to, toWriter)
	if err != nil {
		return "", err
	}

	fromContent, err := os.ReadFile(fromTempFile.Name())
	if err != nil {
		return "", err
	}

	toContent, err := os.ReadFile(toTempFile.Name())
	if err != nil {
		return "", err
	}

	edits := myers.ComputeEdits(span.URIFromPath("helm values"), string(fromContent), string(toContent))

	diff := fmt.Sprint(gotextdiff.ToUnified("deployed values", "proposed values", string(fromContent), edits))

	return diff, nil
}

// Print the object inside the writer w.
func printMap(obj map[string]interface{}, w io.Writer) error {
	if obj == nil {
		return nil
	}

	data, err := yaml.Marshal(obj)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// generateReportForSameVersion considers values used when helm chart was deployed and current
// proposed values, generates a report considering this diff and return.
func generateReportForSameVersion(ctx context.Context, currentValues map[string]interface{},
	dCtx *deploymentContext,
	currentChart *configv1beta1.HelmChart, kubeconfig string, registryOptions *registryClientOptions,
	logger logr.Logger) (*configv1beta1.ReleaseReport, error) {

	defaultMessage := "Already managing this helm release and specified version already installed"
	if dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun {
		// Only evaluate helm value diffs for DryRun mode
		report := &configv1beta1.ReleaseReport{
			ReleaseNamespace: currentChart.ReleaseNamespace, ReleaseName: currentChart.ReleaseName,
			ChartVersion: currentChart.ChartVersion, Action: string(configv1beta1.NoHelmAction),
		}

		report.Message = defaultMessage
		return report, nil
	}

	diff, err := evaluateValuesDiff(ctx, currentValues, dCtx.clusterSummary, dCtx.mgmtResources, currentChart,
		kubeconfig, registryOptions, logger)
	if err != nil {
		return nil, err
	}
	helmAction := string(configv1beta1.NoHelmAction)
	message := defaultMessage
	if diff != "" {
		helmAction = string(configv1beta1.UpdateHelmValuesAction)
		message = diff
	}
	report := &configv1beta1.ReleaseReport{
		ReleaseNamespace: currentChart.ReleaseNamespace, ReleaseName: currentChart.ReleaseName,
		ChartVersion: currentChart.ChartVersion, Action: helmAction, Message: message,
	}

	return report, nil
}

func getInstantiatedChartIdentity(ctx context.Context, dCtx *deploymentContext,
	currentChart *configv1beta1.HelmChart, logger logr.Logger) (*configv1beta1.HelmChart, error) {

	// Create a deep copy of the chart to avoid modifying the original.
	instantiatedChart := currentChart.DeepCopy()

	// Values are deliberately left out of the instantiation below: they are templated by
	// getHelmChartInstantiatedValues at the point of use (install/upgrade/hash). This method
	// is also called on paths that only need the chart identity (chartManager registration,
	// uninstall): failing those paths on values that are not valid Sveltos templates (e.g.
	// helm-style {{ .Values.x }} placeholders meant for the chart's own tpl rendering) would
	// permanently wedge undeploy of every chart in the profile and, through
	// allMatchingProfilesProcessed, block helm uninstalls of other profiles on the cluster.
	values := instantiatedChart.Values
	instantiatedChart.Values = ""

	// Call the new recursive helper function to instantiate all fields.
	if err := instantiateStructFields(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		instantiatedChart, dCtx.clusterSummary, dCtx.clusterObjects, dCtx.mgmtResources, logger); err != nil {
		msg := fmt.Sprintf("failed to instantiated template: %v", err)
		logger.V(logs.LogInfo).Info(msg)
		return nil, &configv1beta1.TemplateInstantiationError{Message: msg}
	}

	instantiatedChart.Values = values

	// The namespace of a Flux source referenced by a Profile is pinned before templates are
	// instantiated. Check it again, as instantiation can produce a Flux source reference.
	if err := validateFluxSourceNamespace(dCtx.clusterSummary, instantiatedChart); err != nil {
		msg := fmt.Sprintf("failed to instantiated template: %v", err)
		logger.V(logs.LogInfo).Info(msg)
		return nil, &configv1beta1.TemplateInstantiationError{Message: msg}
	}

	return instantiatedChart, nil
}

func canManageChart(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	instantiatedChart *configv1beta1.HelmChart, logger logr.Logger) (bool, error) {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return false, err
	}

	if chartManager.CanManageChart(clusterSummary, instantiatedChart) {
		return true, nil
	}

	return determineChartOwnership(ctx, c, clusterSummary, instantiatedChart, logger)
}

// If in pull mode either remove resources or treat it as an upgrade
func prepareChartForAgent(ctx context.Context, dCtx *deploymentContext,
	instantiatedChart *configv1beta1.HelmChart,
	registryOptions *registryClientOptions, allowSkipApply bool,
	logger logr.Logger) (*releaseInfo, *configv1beta1.ReleaseReport, error) {

	logger = logger.WithValues("chart", fmt.Sprintf("%s/%s",
		instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName))

	// In pull mode always treat it as an install. This will allow us to get list of resources helm would install (equivalent
	// of helm template). Those resources will be made available for the agent inside ConfigurationBundles.
	helmRelease, _, err := handleInstall(ctx, dCtx, instantiatedChart, "",
		registryOptions, true, true, logger)
	if err != nil {
		return nil, nil, err
	}

	rInfo := &releaseInfo{
		ReleaseName:      helmRelease.Name,
		ReleaseNamespace: helmRelease.Namespace,
		Revision:         strconv.Itoa(helmRelease.Version),
		Status:           helmRelease.Info.Status.String(),
		Chart:            helmRelease.Chart.Metadata.Name,
		ChartVersion:     helmRelease.Chart.Metadata.Version,
		AppVersion:       helmRelease.Chart.AppVersion(),
		ReleaseLabels:    helmRelease.Labels,
		Icon:             helmRelease.Chart.Metadata.Icon,
		Values:           helmRelease.Config,
	}

	helmActionVar, err := getHelmActionInPullMode(ctx, dCtx.clusterSummary, instantiatedChart)
	if err != nil {
		return nil, nil, err
	}

	var releaseReport *configv1beta1.ReleaseReport
	if instantiatedChart.HelmChartAction == configv1beta1.HelmChartActionUninstall ||
		!dCtx.clusterSummary.DeletionTimestamp.IsZero() {

		logger.V(logs.LogDebug).Info("uninstall chart in pull mode")
		helmActionVar = uninstall
		releaseReport = &configv1beta1.ReleaseReport{
			ReleaseNamespace: helmRelease.Namespace, ReleaseName: helmRelease.Name,
			Action: string(configv1beta1.UninstallHelmAction), ChartVersion: instantiatedChart.ChartVersion,
		}
	} else {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("action for helm chart in pull mode: %s", helmActionVar))
		releaseReport = &configv1beta1.ReleaseReport{
			ReleaseNamespace: helmRelease.Namespace, ReleaseName: helmRelease.Name,
			Action: string(configv1beta1.UpgradeHelmAction),
		}
	}

	var resources []*unstructured.Unstructured
	if helmActionVar == uninstall && dCtx.clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		// if action is install=false and syncMode is dryRun, return empty resources.
	} else {
		resources, err = collectHelmContent(helmRelease, helmActionVar, true, getRunTestsValue(instantiatedChart.Options), logger)
		if err != nil {
			return nil, nil, err
		}
	}

	// Update Deployed GVK. In case ClusterSummary is deleted while applier is still deploying this content,
	// we know what needs to be deleted
	currentReports := prepareReports(resources)
	_, err = updateDeployedGroupVersionKind(ctx, dCtx.clusterSummary, libsveltosv1beta1.FeatureHelm,
		nil, currentReports, logger)
	if err != nil {
		return nil, nil, err
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("found %d resources", len(resources)))

	// Like push mode, which leaves a chart alone unless it changed or drifted, ask sveltos-applier
	// not to apply a chart already deployed with this exact content.
	if isApplyTracked(dCtx.clusterSummary, instantiatedChart, helmActionVar == uninstall) {
		rInfo.applyHash, err = getChartApplyHash(dCtx.clusterSummary, instantiatedChart, rInfo.ChartVersion, resources)
		if err != nil {
			return nil, nil, err
		}
		rInfo.skipApply = allowSkipApply && shouldSkipApply(dCtx.clusterSummary, instantiatedChart, rInfo.applyHash)
		logger.V(logs.LogDebug).Info(fmt.Sprintf("skip apply: %t", rInfo.skipApply))
	}

	err = stageHelmResourcesForDeployment(ctx, dCtx.clusterSummary, instantiatedChart, resources, helmActionVar,
		rInfo, logger)
	if err != nil {
		return nil, nil, err
	}

	// Do not call CommitStagedResourcesForDeployment now.
	// Walk all charts only then call CommitStagedResourcesForDeployment

	return rInfo, releaseReport, nil
}

// getHookWeight extracts the helm.sh/hook-weight annotation as an int. Defaults to 0 on error or missing.
func getHookWeight(obj *unstructured.Unstructured) int {
	annts := obj.GetAnnotations()
	if weightStr, ok := annts["helm.sh/hook-weight"]; ok {
		if weight, err := strconv.Atoi(weightStr); err == nil {
			return weight
		}
	}
	return 0
}

func appendResources(result [][]*unstructured.Unstructured,
	resources []*unstructured.Unstructured) [][]*unstructured.Unstructured {

	// Sort resources by hook-weight
	sort.Slice(resources, func(i, j int) bool {
		wi := getHookWeight(resources[i])
		wj := getHookWeight(resources[j])
		return wi < wj
	})

	const limit = 15
	for i := 0; i < len(resources); i += limit {
		end := i + limit
		if end > len(resources) {
			end = len(resources)
		}
		result = append(result, resources[i:end])
	}

	return result
}

func setNamespace(resource *unstructured.Unstructured, releaseNamespace string) *unstructured.Unstructured {
	if resource.GetNamespace() == "" {
		// Irrespective of whether resources are namespaced or not, set namespace to be the release namespace
		// sveltos-applier adjustNamespace will unset Namespace for cluster wide resources
		resource.SetNamespace(releaseNamespace)
	}
	return resource
}

// splitResources returns a slice of slice of resources according to those rules:
// 1. pre install/upgrade are stored in their own subgroups before anything else
// 2. then pre delete are stored in their own subgroups
// 3. then each CRD instance is in its own group with no other resources
// 4. then other resources (not hook ones) no more than 15 resources are put in the same group
// 5. then post install/upgrade are stored in their own subgroups
// 6. then post delete are stored in their own subgroups
// If operation is install there are no pre/post delete resources
// If operation is a delete only pre/post delete resources are present
func splitResources(resources []*unstructured.Unstructured, releaseNamespace string,
) [][]*unstructured.Unstructured {

	var (
		crdInstances          []*unstructured.Unstructured
		preInstallHooks       []*unstructured.Unstructured
		postInstallHooks      []*unstructured.Unstructured
		preRollbackHooks      []*unstructured.Unstructured
		postRollbackHooks     []*unstructured.Unstructured
		preDeleteHooks        []*unstructured.Unstructured
		postDeleteHooks       []*unstructured.Unstructured
		testHooks             []*unstructured.Unstructured
		hookDeleteAnnotations []*unstructured.Unstructured
		otherResources        []*unstructured.Unstructured
	)

	// Separate CRD instances from other resources
	for _, resource := range resources {
		if resource.GetAPIVersion() == apiextensionsv1.SchemeGroupVersion.String() &&
			resource.GetKind() == customResourceDefinitionKind {

			crdInstances = append(crdInstances, resource)
		} else if isHookResource(resource, "pre-install") {
			resource = setNamespace(resource, releaseNamespace)
			preInstallHooks = append(preInstallHooks, resource)
		} else if isHookResource(resource, "pre-upgrade") {
			resource = setNamespace(resource, releaseNamespace)
			preInstallHooks = append(preInstallHooks, resource)
		} else if isHookResource(resource, "post-install") {
			resource = setNamespace(resource, releaseNamespace)
			postInstallHooks = append(postInstallHooks, resource)
		} else if isHookResource(resource, "post-upgrade") {
			resource = setNamespace(resource, releaseNamespace)
			postInstallHooks = append(postInstallHooks, resource)
		} else if isHookResource(resource, "pre-rollback") {
			resource = setNamespace(resource, releaseNamespace)
			preRollbackHooks = append(preRollbackHooks, resource)
		} else if isHookResource(resource, "post-rollback") {
			resource = setNamespace(resource, releaseNamespace)
			postRollbackHooks = append(postRollbackHooks, resource)
		} else if isHookResource(resource, "pre-delete") {
			resource = setNamespace(resource, releaseNamespace)
			preDeleteHooks = append(preDeleteHooks, resource)
		} else if isHookResource(resource, "post-delete") {
			resource = setNamespace(resource, releaseNamespace)
			postDeleteHooks = append(postDeleteHooks, resource)
		} else if isHookResource(resource, "test") {
			resource = setNamespace(resource, releaseNamespace)
			testHooks = append(testHooks, resource)
		} else if hasHookDeleteAnnotation(resource) {
			resource = setNamespace(resource, releaseNamespace)
			hookDeleteAnnotations = append(hookDeleteAnnotations, resource)
		} else {
			resource = setNamespace(resource, releaseNamespace)
			otherResources = append(otherResources, resource)
		}
	}

	var result [][]*unstructured.Unstructured

	// Put pre install instances in subgroups of no more than 15
	result = appendResources(result, preInstallHooks)

	// Put pre rollback instances in subgroups of no more than 15
	result = appendResources(result, preRollbackHooks)

	// Put hookDeleteAnnotations instances in subgroups of no more than 15
	result = appendResources(result, hookDeleteAnnotations)

	// Put pre delete instances in subgroups of no more than 15
	result = appendResources(result, preDeleteHooks)

	// Put each CRD instance in its own subgroup
	for _, crd := range crdInstances {
		result = append(result, []*unstructured.Unstructured{crd})
	}

	// Split other resources into subgroups of no more than 15
	result = appendResources(result, otherResources)

	// Put post install instances in subgroups of no more than 15
	result = appendResources(result, postInstallHooks)

	// Put post rollback instances in subgroups of no more than 15
	result = appendResources(result, postRollbackHooks)

	// Put post delete instances in subgroups of no more than 15
	result = appendResources(result, postDeleteHooks)

	// Put test hook instances in subgroups of no more than 15 (after all other resources)
	result = appendResources(result, testHooks)

	return result
}

func stageHelmResourcesForDeployment(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	currentChart *configv1beta1.HelmChart, resources []*unstructured.Unstructured,
	helmActionVar helmAction, rInfo *releaseInfo, logger logr.Logger) error {

	baseKey := fmt.Sprintf("%s-%s-%s", currentChart.ReleaseNamespace, currentChart.ReleaseName,
		currentChart.RepositoryName)

	bundles := splitResources(resources, currentChart.ReleaseNamespace)

	for i := range bundles {
		key := fmt.Sprintf("%s-%d", baseKey, i)
		bundleResources := make(map[string][]unstructured.Unstructured)
		bundleResources[key] = convertPointerSliceToValueSlice(bundles[i])

		setters := prepareBundleSettersWithHelmInfo(currentChart, helmActionVar == uninstall, i == len(bundles)-1, rInfo)

		err := pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			configv1beta1.ClusterSummaryKind, clusterSummary.Name, string(libsveltosv1beta1.FeatureHelm),
			bundleResources, false, logger, setters...)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to stage resources for deployment: %v", err))
			return err
		}
	}

	return nil
}

func prepareBundleSettersWithHelmInfo(currentChart *configv1beta1.HelmChart, isUninstall, isLast bool,
	rInfo *releaseInfo) []pullmode.BundleOption {

	setters := make([]pullmode.BundleOption, 0)

	timeout := getTimeoutValue(currentChart.Options)
	skipNamespaceCreation := !getCreateNamespaceHelmValue(currentChart.Options)
	setters = append(setters,
		pullmode.WithTimeout(&timeout),
		pullmode.WithReleaseInfo(currentChart.ReleaseNamespace, currentChart.ReleaseName,
			currentChart.RepositoryURL, rInfo.ChartVersion, rInfo.Icon, isUninstall, isLast),
		pullmode.WithResourceInfo("", "", "", 0, skipNamespaceCreation, false))

	if rInfo.skipApply {
		setters = append(setters, pullmode.WithSkipApply())
	}

	return setters
}

func commitStagedResourcesForDeployment(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	configurationHash []byte, mgmtResources map[string]*unstructured.Unstructured, includeDeployChecks bool, logger logr.Logger) error {

	profileRef, err := configv1beta1.GetProfileRef(clusterSummary)
	if err != nil {
		return err
	}

	staleReleases, err := getStaleReleases(ctx, getManagementClusterClient(), clusterSummary, mgmtResources, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get list of stale helm releases")
		return err
	}

	// if a stale helm release is being deleted, run the pre/post delete checks
	setters, err := prepareSetters(ctx, clusterSummary, libsveltosv1beta1.FeatureHelm, profileRef, configurationHash,
		includeDeployChecks, len(staleReleases) != 0, logger)
	if err != nil {
		return err
	}
	// Commit deployment
	return pullmode.CommitStagedResourcesForDeployment(ctx, getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, configv1beta1.ClusterSummaryKind,
		clusterSummary.Name, string(libsveltosv1beta1.FeatureHelm), logger, setters...)
}

func isHookResource(u *unstructured.Unstructured, hookType string) bool {
	annots := u.GetAnnotations()
	if annots == nil {
		return false
	}

	hook, found := annots["helm.sh/hook"]
	if !found {
		return false
	}

	// Helm allows multiple hooks separated by commas, e.g. "pre-delete,post-install"
	hooks := strings.Split(hook, ",")
	for _, h := range hooks {
		h = strings.TrimSpace(h)
		if h == hookType {
			return true
		}
	}

	return false
}

type helmAction string

const (
	install   helmAction = "install"
	upgrade   helmAction = "upgrade"
	downgrade helmAction = "downgrade"
	uninstall helmAction = "uninstall"
)

// getHelmActionInPullMode determines what Helm action is needed based on current and new version
func getHelmActionInPullMode(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	instantiatedChart *configv1beta1.HelmChart) (helmAction, error) {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, getManagementClusterClient())
	if err != nil {
		return "", err
	}
	currentVersion := chartManager.GetVersionForChart(clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, instantiatedChart)

	if currentVersion == "" {
		return install, nil
	}

	currVer, err := semver.NewVersion(currentVersion)
	if err != nil {
		return "", fmt.Errorf("invalid semantic version %q for release %s/%s (cached): %w",
			currentVersion, instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName, err)
	}

	newVer, err := semver.NewVersion(instantiatedChart.ChartVersion)
	if err != nil {
		return "", fmt.Errorf("invalid semantic version %q for release %s/%s (spec chartVersion): %w",
			instantiatedChart.ChartVersion, instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName, err)
	}

	switch {
	case newVer.GreaterThan(currVer):
		return upgrade, nil
	case newVer.LessThan(currVer):
		return downgrade, nil
	default:
		// In case same version, treat it as an upgrade
		return upgrade, nil
	}
}

func removeCachedData(settings *cli.EnvSettings, name, repoURL string, registryOptions *registryClientOptions,
	logger logr.Logger) {

	logger = logger.WithValues("repoURL", repoURL, "repoName", name)

	entry := &repo.Entry{Name: name, URL: repoURL, Username: registryOptions.username, Password: registryOptions.password,
		InsecureSkipTLSVerify: registryOptions.skipTLSVerify}
	chartRepo, err := repo.NewChartRepository(entry, getter.All(settings))
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get new chartRepository: %v", err))
		return
	}

	chartRepo.CachePath = settings.RepositoryCache

	storageMu.Lock()
	found := storage.Has(entry.Name)
	if found {
		storage.Remove(entry.Name)
	}
	storageMu.Unlock()

	if !found {
		return
	}

	logger.V(logs.LogDebug).Info("repository name already exists")

	if !registry.IsOCI(entry.URL) {
		// Create the cache path for this repository
		repoCache := filepath.Join(settings.RepositoryCache, helmpath.CacheIndexFile(entry.Name))

		// Remove the cache file
		if err := os.Remove(repoCache); err != nil {
			logger.V(logs.LogDebug).Error(err, "Failed to remove repository cache")
		}
	}

	_ = repoAddOrUpdate(settings, name, repoURL, registryOptions, logger)
}

// getStaleReleases returns releases which used to be managed by the ClusterSummary but are not referenced anymore
func getStaleReleases(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) ([]chartmanager.HelmReleaseInfo, error) {

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return nil, err
	}

	managedHelmReleases := chartManager.GetManagedHelmReleases(clusterSummary)

	clusterObjects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to fetch resources")
		return nil, err
	}
	dCtx := &deploymentContext{
		clusterSummary: clusterSummary,
		clusterObjects: clusterObjects,
		mgmtResources:  mgmtResources,
	}

	// Build map of current referenced helm charts
	currentlyReferencedReleases := make(map[string]bool)
	for i := range clusterSummary.Spec.ClusterProfileSpec.HelmCharts {
		currentChart := &clusterSummary.Spec.ClusterProfileSpec.HelmCharts[i]
		instantiatedChart, err := getInstantiatedChartIdentity(ctx, dCtx, currentChart, logger)
		if err != nil {
			return nil, err
		}
		currentlyReferencedReleases[chartManager.GetReleaseKey(instantiatedChart.ReleaseNamespace, instantiatedChart.ReleaseName)] = true
	}

	staleReleases := make([]chartmanager.HelmReleaseInfo, 0)

	for i := range managedHelmReleases {
		releaseKey := chartManager.GetReleaseKey(managedHelmReleases[i].Namespace, managedHelmReleases[i].Name)
		if _, ok := currentlyReferencedReleases[releaseKey]; !ok {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("helm release %s (namespace %s) used to be managed but not referenced anymore",
				managedHelmReleases[i].Name, managedHelmReleases[i].Namespace))
			staleReleases = append(staleReleases, managedHelmReleases[i])
		}
	}

	return staleReleases, nil
}

func isValidSemver(v string) bool {
	_, err := semver.NewVersion(v)
	return err == nil
}

func getCRDObjects(ch chartbase.Charter) []chart.CRD {
	ac, err := chartbase.NewAccessor(ch)
	if err != nil {
		return nil
	}
	var crds []chart.CRD
	for _, f := range ac.Files() {
		// Helm expects CRDs to be in the "crds/" directory
		if strings.HasPrefix(f.Name, "crds/") {
			crds = append(crds, chart.CRD{
				Name: f.Name,
				File: f,
			})
		}
	}

	// CRDs shipped in subcharts must be upgraded too
	for _, dep := range ac.Dependencies() {
		crds = append(crds, getCRDObjects(dep)...)
	}

	return crds
}
