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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.opentelemetry.io/otel/attribute"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers/dependencymanager"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	sveltosotel "github.com/projectsveltos/addon-controller/pkg/otel"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	pullmode "github.com/projectsveltos/libsveltos/lib/pullmode"
	libsveltostemplate "github.com/projectsveltos/libsveltos/lib/template"
)

func deployResources(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant, _ string,
	clusterType libsveltosv1beta1.ClusterType,
	o deployer.Options, logger logr.Logger) (retErr error) {

	ctx, span := sveltosotel.StartSpan(ctx, "feature.resources.deploy",
		attribute.String("sveltos.cluster", clusterNamespace+"/"+clusterName),
		attribute.String("sveltos.applicant", applicant))
	defer func() { sveltosotel.EndSpan(span, retErr) }()

	// Get ClusterSummary that requested this
	clusterSummary, err := getClusterSummaryToDeploy(ctx, clusterNamespace, applicant, c, logger)
	if err != nil {
		return err
	}

	// remoteClient is nil if nothing needs to be deployed in the managed cluster (see skipRemoteAccess)
	var remoteClient client.Client
	if !skipRemoteAccess(clusterSummary, libsveltosv1beta1.FeatureResources) {
		remoteClient, err = getClusterClient(ctx, clusterSummary, logger)
		if err != nil {
			return err
		}
	}

	isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	remoteRestConfig, logger, err := getRestConfig(ctx, clusterSummary, libsveltosv1beta1.FeatureResources, logger)
	if err != nil {
		return err
	}

	if isPullMode {
		// If SveltosCluster is in pull mode, discard all previous staged resources. Those will be regenerated now.
		err = pullmode.DiscardStagedResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace,
			clusterName, configv1beta1.ClusterSummaryKind, applicant, string(libsveltosv1beta1.FeatureResources), logger)
		if err != nil {
			return err
		}
	}

	err = handleDriftDetectionManagerDeployment(ctx, clusterSummary, clusterNamespace, clusterName,
		clusterType, isPullMode, startDriftDetectionInMgmtCluster(o), logger)
	if err != nil {
		return err
	}

	if !isPullMode {
		// In pullMode this is validated by the agent
		err = validatePreDeployChecks(ctx, c, clusterSummary, libsveltosv1beta1.FeatureResources, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to validate preDeployChecks: %v")
			return fmt.Errorf("failed to validate preDeployChecks %w", err)
		}
	}

	featureHandler := getHandlersForFeature(libsveltosv1beta1.FeatureResources)
	localResourceReports, remoteResourceReports, deployError := deployPolicyRefs(ctx, c, remoteRestConfig, remoteClient,
		clusterSummary, featureHandler, logger)

	configurationHash, _ := o.HandlerOptions[configurationHash].([]byte)
	err = postProcessDeployedResources(ctx, remoteRestConfig, clusterSummary, localResourceReports,
		remoteResourceReports, deployError, isPullMode, configurationHash, logger)
	if err != nil {
		logger.V(logs.LogDebug).Error(err, "failed to deploy PolicyRefs")
	}
	return err
}

func postProcessDeployedResources(ctx context.Context, remoteRestConfig *rest.Config,
	clusterSummary *configv1beta1.ClusterSummary, localResourceReports, remoteResourceReports []libsveltosv1beta1.ResourceReport,
	deployError error, isPullMode bool, configurationHash []byte, logger logr.Logger) error {

	c := getManagementClusterClient()
	featureHandler := getHandlersForFeature(libsveltosv1beta1.FeatureResources)

	// Irrespective of error, update deployed gvks. Otherwise cleanup won't happen in case
	var gvkErr error
	clusterSummary, gvkErr = updateDeployedGroupVersionKind(ctx, clusterSummary, libsveltosv1beta1.FeatureResources,
		localResourceReports, remoteResourceReports, logger)
	if gvkErr != nil {
		return gvkErr
	}

	profileRef, err := configv1beta1.GetProfileRef(clusterSummary)
	if err != nil {
		return err
	}

	remoteDeployed := make([]libsveltosv1beta1.Resource, len(remoteResourceReports))
	resourceDeployed := make([]configv1beta1.DeployedResource, len(remoteResourceReports)+len(localResourceReports))

	if !isPullMode {
		remoteResources := clusterops.ConvertResourceReportsToObjectReference(remoteResourceReports)
		err = updateReloaderWithDeployedResources(ctx, clusterSummary, profileRef, libsveltosv1beta1.FeatureResources,
			remoteResources, !isReloaderEnabled(clusterSummary), logger)
		if err != nil {
			return err
		}

		for i := range remoteResourceReports {
			remoteDeployed[i] = remoteResourceReports[i].Resource
			resourceDeployed[i] = *resourceToDeployedResource(&remoteResourceReports[i].Resource,
				configv1beta1.DeploymentTypeRemote)
		}
		for i := range localResourceReports {
			resourceDeployed[len(remoteResourceReports)+i] = *resourceToDeployedResource(&localResourceReports[i].Resource,
				configv1beta1.DeploymentTypeLocal)
		}

		isDrynRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
		clean := !clusterSummary.DeletionTimestamp.IsZero()
		// If SveltosCluster is in pull mode, once the agent has deployed the resources, as soon as the addon controller
		// sees the status as provisioned, will update the ClusterConfiguration.
		err = clusterops.UpdateClusterConfiguration(ctx, c, isDrynRun, clean, clusterSummary.Spec.ClusterNamespace,
			clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, profileRef, featureHandler.id, resourceDeployed,
			nil)
		if err != nil {
			return err
		}
	}

	// If a deployment error happened, do not try to clean stale resources. Because of the error potentially
	// all resources might be considered stale at this time.
	if deployError != nil {
		return persistResourceReportsOnError(ctx, c, clusterSummary, isPullMode, remoteResourceReports,
			featureHandler.id, deployError)
	}

	// Agent in the managed cluster will take care of this for SveltosClusters in pull mode. We still need to
	// clean stale resources deployed in the management cluster
	var undeployed []libsveltosv1beta1.ResourceReport
	_, undeployed, err = cleanStaleResources(ctx, clusterSummary, localResourceReports, remoteResourceReports, logger)
	if err != nil {
		return err
	}
	remoteResourceReports = append(remoteResourceReports, undeployed...)

	err = handleWatchers(ctx, clusterSummary, localResourceReports, featureHandler)
	if err != nil {
		return err
	}

	err = updateClusterReportWithResourceReports(ctx, c, clusterSummary, isPullMode, remoteResourceReports,
		featureHandler.id)
	if err != nil {
		return err
	}

	if isPullMode {
		if err := commitPullModeResourcesStaging(ctx, c, clusterSummary, profileRef, configurationHash, logger); err != nil {
			return err
		}

		// For Sveltos in pull mode, health checks are run by agent. Also the agent sees there is an empty ResouceSummary
		// so it knows it has to track resources it deployed
		return deployError
	}

	// This remaining section is only for SveltosCluster in NON pull mode
	err = handleResourceSummaryDeployment(ctx, clusterSummary, clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType, isPullMode, remoteDeployed, logger)
	if err != nil {
		return err
	}

	referenceClient, err := getReferenceClient(c, clusterSummary)
	if err != nil {
		return err
	}

	return clusterops.ValidateHealthPolicies(ctx, referenceClient, clusterSummary, getSveltosNamespace(), remoteRestConfig,
		clusterSummary.Spec.ClusterProfileSpec.ValidateHealths, libsveltosv1beta1.FeatureResources, false, logger)
}

// commitPullModeResourcesStaging prepares the ConfigurationGroup setters (including any
// resolved JobCheck manifests, see prepareSetters) and commits the staged resources for
// sveltos-applier to pick up.
func commitPullModeResourcesStaging(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	profileRef *corev1.ObjectReference, configurationHash []byte, logger logr.Logger) error {

	setters, err := prepareSetters(ctx, clusterSummary, libsveltosv1beta1.FeatureResources, profileRef,
		configurationHash, true, false, logger)
	if err != nil {
		return err
	}

	return pullmode.CommitStagedResourcesForDeployment(ctx, c,
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, configv1beta1.ClusterSummaryKind,
		clusterSummary.Name, string(libsveltosv1beta1.FeatureResources),
		logger, setters...)
}

func cleanStaleResources(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	localResourceReports, remoteResourceReports []libsveltosv1beta1.ResourceReport, logger logr.Logger,
) (localUndeployed, remoteUndeployed []libsveltosv1beta1.ResourceReport, err error) {

	// Only resources previously deployed by ClusterSummary are removed here. Even if profile is created by serviceAccount
	// use cluster-admin account to do the removal
	remoteClient, err := clustercache.GetManager().GetKubernetesClient(ctx, getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, "", "", clusterSummary.Spec.ClusterType,
		logger)
	if err != nil {
		return nil, nil, err
	}

	cacheMgr := clustercache.GetManager()
	remoteRestConfig, err := cacheMgr.GetKubernetesRestConfig(ctx, getManagementClusterClient(), clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, "", "", clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return nil, nil, err
	}

	// Clean stale resources in the management cluster
	localUndeployed, err = cleanPolicyRefResources(ctx, true, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary, localResourceReports, logger)
	if err != nil {
		return localUndeployed, nil, err
	}
	// Clean stale resources in the remote cluster
	remoteUndeployed, err = cleanPolicyRefResources(ctx, false, remoteRestConfig, remoteClient, clusterSummary,
		remoteResourceReports, logger)
	if err != nil {
		return localUndeployed, remoteUndeployed, err
	}

	return localUndeployed, remoteUndeployed, nil
}

// handleDriftDetectionManagerDeployment deploys, if sync mode is SyncModeContinuousWithDriftDetection,
// drift-detection-manager in the managed clyuster
func handleDriftDetectionManagerDeployment(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType, isPullMode, startInMgmtCluster bool,
	logger logr.Logger) error {

	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection {
		// Deploy drift detection manager first. Have manager up by the time resourcesummary is created
		err := deployDriftDetectionManagerInCluster(ctx, getManagementClusterClient(), clusterNamespace,
			clusterName, clusterSummary.Name, string(libsveltosv1beta1.FeatureResources), clusterType,
			isPullMode, startInMgmtCluster, logger)
		if err != nil {
			return err
		}

		// If SveltosCLuster is in pull mode, do nothing. A knob will notify agent about DriftDetection being set
		// and agent will manage the ResourceSummary life cycle in the managed cluster

		// Since we are updating resources to watch for drift, remove resource section in ResourceSummary to eliminate
		// un-needed reconciliation (Sveltos is updating those resources so we don't want drift-detection to think
		// a configuration drift is happening)
		err = handleResourceSummaryDeployment(ctx, clusterSummary, clusterNamespace, clusterName,
			clusterType, isPullMode, []libsveltosv1beta1.Resource{}, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to remove ResourceSummary.")
			return err
		}
	}

	return nil
}

// handleResourceSummaryDeployment deploys, if sync mode is SyncModeContinuousWithDriftDetection,
// ResourceSummary in the managed cluster
func handleResourceSummaryDeployment(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType, pullMode bool,
	remoteDeployed []libsveltosv1beta1.Resource, logger logr.Logger) error {

	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection {
		// If SveltosCLuster is in pull mode, do nothing. A knob will notify agent about DriftDetection being set
		// and agent will manage the ResourceSummary life cycle in the managed cluster
		if pullMode {
			return nil
		}

		// deploy ResourceSummary
		err := deployResourceSummary(ctx, clusterNamespace, clusterName, clusterSummary, clusterType,
			remoteDeployed, logger)
		if err != nil {
			return err
		}
		t := true
		if fs := getFeatureSummaryForFeatureID(clusterSummary, libsveltosv1beta1.FeatureResources); fs != nil {
			fs.ResourceSummaryDeployed = &t
		}
	}

	return nil
}

func handleWatchers(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	localResourceReports []libsveltosv1beta1.ResourceReport, featureHandler feature) error {

	manager := getManager()
	currentResources := make(map[corev1.ObjectReference]bool)

	// Only if mode is SyncModeContinuousWithDriftDetection starts those watcher.
	// A watcher for TemplateResourceRefs is started as part of ClusterSummary reconciler
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection {
		for i := range localResourceReports {
			gvk := schema.GroupVersionKind{
				Group:   localResourceReports[i].Resource.Group,
				Kind:    localResourceReports[i].Resource.Kind,
				Version: localResourceReports[i].Resource.Version,
			}

			apiVersion, kind := gvk.ToAPIVersionAndKind()

			ref := &corev1.ObjectReference{
				Kind:       kind,
				APIVersion: apiVersion,
				Namespace:  localResourceReports[i].Resource.Namespace,
				Name:       localResourceReports[i].Resource.Name,
			}

			if err := manager.startWatcherForMgmtResource(ctx, gvk, ref, clusterSummary, featureHandler.id); err != nil {
				return err
			}

			currentResources[*ref] = true
		}
	}

	manager.stopStaleWatchForMgmtResource(currentResources, clusterSummary, featureHandler.id)
	return nil
}

func cleanPolicyRefResources(ctx context.Context, isMgmtCluster bool, destRestConfig *rest.Config,
	destClient client.Client, clusterSummary *configv1beta1.ClusterSummary,
	resourceReports []libsveltosv1beta1.ResourceReport, logger logr.Logger,
) ([]libsveltosv1beta1.ResourceReport, error) {

	// This is a SveltosCluster in pull mode
	if destRestConfig == nil {
		return nil, nil
	}

	currentPolicies := make(map[string]libsveltosv1beta1.Resource, 0)
	for i := range resourceReports {
		key := deployer.GetPolicyInfo(&resourceReports[i].Resource)
		currentPolicies[key] = resourceReports[i].Resource
	}

	undeployed, err := undeployStaleResources(ctx, isMgmtCluster, destRestConfig, destClient, libsveltosv1beta1.FeatureResources,
		clusterSummary, getDeployedGroupVersionKinds(clusterSummary, libsveltosv1beta1.FeatureResources),
		currentPolicies, logger)
	if err != nil {
		return nil, err
	}
	return undeployed, nil
}

func undeployResources(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant, _ string,
	clusterType libsveltosv1beta1.ClusterType,
	o deployer.Options, logger logr.Logger) error {

	// Get ClusterSummary that requested this
	clusterSummary, err := configv1beta1.GetClusterSummary(ctx, c, clusterNamespace, applicant)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	logger = logger.WithValues("cluster", fmt.Sprintf("%s/%s", clusterNamespace, clusterName)).
		WithValues("clusterSummary", clusterSummary.Name).WithValues("admin", fmt.Sprintf("%s/%s", adminNamespace, adminName))

	logger.V(logs.LogDebug).Info("undeployResources")

	isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, c, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	// Undeploy from management cluster
	_, localUndeployErr := undeployStaleResources(ctx, true, getManagementClusterConfig(), c, libsveltosv1beta1.FeatureResources,
		clusterSummary, getDeployedGroupVersionKinds(clusterSummary, libsveltosv1beta1.FeatureResources),
		map[string]libsveltosv1beta1.Resource{}, logger)

	if isPullMode {
		err = pullModeUndeployResources(ctx, c, clusterSummary, libsveltosv1beta1.FeatureResources, logger)
		combinedErr := errors.Join(localUndeployErr, err)
		if combinedErr != nil {
			return combinedErr
		}
	} else {
		err = pushModeUndeployResources(ctx, c, clusterSummary, libsveltosv1beta1.FeatureResources, logger)
		combinedErr := errors.Join(localUndeployErr, err)
		if combinedErr != nil {
			return combinedErr
		}
	}

	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		return &configv1beta1.DryRunReconciliationError{}
	}

	manager := getManager()
	manager.stopStaleWatchForMgmtResource(nil, clusterSummary, libsveltosv1beta1.FeatureResources)

	return nil
}

func pushModeUndeployResources(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	featureID libsveltosv1beta1.FeatureID, logger logr.Logger) error {

	clusterNamespace := clusterSummary.Spec.ClusterNamespace
	clusterName := clusterSummary.Spec.ClusterName
	clusterType := clusterSummary.Spec.ClusterType

	err := validatePreDeleteChecks(ctx, clusterSummary, featureID, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "pre delete checks failed")
		return err
	}

	// Only resources previously deployed by ClusterSummary are removed here. Even if profile is created by serviceAccount
	// use cluster-admin account to do the removal
	cacheMgr := clustercache.GetManager()
	remoteRestConfig, err := cacheMgr.GetKubernetesRestConfig(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
		"", "", clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return err
	}

	remoteClient, err := clustercache.GetManager().GetKubernetesClient(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
		"", "", clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return err
	}

	var resourceReports []libsveltosv1beta1.ResourceReport

	// Undeploy from managed cluster
	resourceReports, err = undeployStaleResources(ctx, false, remoteRestConfig, remoteClient, featureID,
		clusterSummary, getDeployedGroupVersionKinds(clusterSummary, featureID),
		map[string]libsveltosv1beta1.Resource{}, logger)
	if err != nil {
		return err
	}

	err = validatePostDeleteChecks(ctx, clusterSummary, featureID, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "post delete checks failed")
		return err
	}

	profileRef, err := configv1beta1.GetProfileRef(clusterSummary)
	if err != nil {
		return err
	}

	err = updateReloaderWithDeployedResources(ctx, clusterSummary, profileRef, featureID,
		nil, true, logger)
	if err != nil {
		return err
	}

	isDrynRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
	err = clusterops.UpdateClusterConfiguration(ctx, c, isDrynRun, true, clusterNamespace, clusterName, clusterType,
		profileRef, featureID, []configv1beta1.DeployedResource{}, nil)
	if err != nil {
		return err
	}

	err = updateClusterReportWithResourceReports(ctx, c, clusterSummary, remoteRestConfig == nil,
		resourceReports, featureID)
	if err != nil {
		return err
	}

	return nil
}

func pullModeUndeployResources(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	fID libsveltosv1beta1.FeatureID, logger logr.Logger) error {

	profileRef, err := configv1beta1.GetProfileRef(clusterSummary)
	if err != nil {
		return err
	}

	setters, err := prepareSetters(ctx, clusterSummary, fID, profileRef, nil, false, true, logger)
	if err != nil {
		return err
	}

	// discard all previous staged resources. This will instruct agent to undeploy
	err = pullmode.RemoveDeployedResources(ctx, c, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, configv1beta1.ClusterSummaryKind, clusterSummary.Name,
		string(fID), logger, setters...)
	if err != nil {
		return err
	}

	// Get result. If agent has undeployed eveything status is set to FeatureStatusRemoved
	status, err := pullmode.GetRemoveStatus(ctx, c, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, configv1beta1.ClusterSummaryKind, clusterSummary.Name,
		string(fID), logger)
	if err != nil {
		return err
	}

	if status.DeploymentStatus == nil || *status.DeploymentStatus != libsveltosv1beta1.FeatureStatusRemoved {
		msg := "resources are still being removed."
		if status.FailureMessage != nil {
			msg += *status.FailureMessage
		}
		return errors.New(msg)
	}

	return nil
}

// resourcesHash returns the hash of all the ClusterSummary referenced ResourceRefs.
func resourcesHash(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) ([]byte, error) {

	hash, _, err := resourcesConfiguration(ctx, c, clusterSummary, logger)
	return hash, err
}

// resourcesConfiguration returns the hash of all the ClusterSummary referenced ResourceRefs, and the
// hash of each one of the resources it was computed from. The latter is what tells, when the former
// changes, which resource changed.
func resourcesConfiguration(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) ([]byte, []configv1beta1.ReferenceHash, error) {

	config, err := getClusterProfileSpecHash(ctx, clusterSummary, logger)
	if err != nil {
		return nil, nil, err
	}

	templateReferences, err := getTemplateResourceReferenceHashes(ctx, clusterSummary)
	if err != nil {
		return nil, nil, err
	}
	references := templateReferences

	c, err = getReferenceClient(c, clusterSummary)
	if err != nil {
		return nil, nil, err
	}

	sortedPolicyRefs := getSortedPolicyRefs(clusterSummary.Spec.ClusterProfileSpec.PolicyRefs)
	raw, err := json.Marshal(sortedPolicyRefs)
	if err != nil {
		return nil, nil, err
	}
	hash := sha256.Sum256(raw)
	config += hex.EncodeToString((hash[:]))

	referencedObjects, referencedObjectTiers := getInstantiatedPolicyRefInfo(ctx, c, clusterSummary, sortedPolicyRefs, logger)

	sort.Sort(dependencymanager.SortedCorev1ObjectReference(referencedObjects))

	// Collect the referenced resources. No need to instantiate them since also the content of the templateResourceRefs
	// is considered when evaluating the hash
	for i := range referencedObjects {
		reference := &referencedObjects[i]
		if reference.Kind == string(libsveltosv1beta1.ConfigMapReferencedResourceKind) {
			configmap := &corev1.ConfigMap{}
			err = c.Get(ctx, types.NamespacedName{Namespace: reference.Namespace, Name: reference.Name}, configmap)
			if err == nil {
				content := getConfigMapHash(configmap)
				config += content
				config += fmt.Sprintf("%d", referencedObjectTiers[*reference])
				references = append(references, newReferenceHash(configv1beta1.ReferenceSourcePolicyRef, reference, content))
			}
		} else if reference.Kind == string(libsveltosv1beta1.SecretReferencedResourceKind) {
			secret := &corev1.Secret{}
			err = c.Get(ctx, types.NamespacedName{Namespace: reference.Namespace, Name: reference.Name}, secret)
			if err == nil {
				content := getSecretHash(secret)
				config += content
				config += fmt.Sprintf("%d", referencedObjectTiers[*reference])
				references = append(references, newReferenceHash(configv1beta1.ReferenceSourcePolicyRef, reference, content))
			}
		} else {
			var source client.Object
			source, err = getSource(ctx, c, reference.Namespace, reference.Name, reference.Kind)
			if err == nil && source != nil {
				content := ""
				s := source.(sourcev1.Source)
				if s.GetArtifact() != nil {
					content += s.GetArtifact().Revision
				}
				if source.GetAnnotations() != nil {
					content += getDataSectionHash(source.GetAnnotations())
				}
				config += content
				config += fmt.Sprintf("%d", referencedObjectTiers[*reference])
				references = append(references, newReferenceHash(configv1beta1.ReferenceSourcePolicyRef, reference, content))
			}
		}
		if err != nil {
			if apierrors.IsNotFound(err) {
				logger.V(logs.LogInfo).Info(fmt.Sprintf("%s %s/%s does not exist yet",
					reference.Kind, reference.Namespace, reference.Name))
				continue
			}
			logger.Error(err, fmt.Sprintf("failed to get %s %s/%s",
				reference.Kind, reference.Namespace, reference.Name))
			return nil, nil, err
		}
	}

	validateHealthsHash, err := getResourcesValidateHealthsHash(clusterSummary)
	if err != nil {
		return nil, nil, err
	}
	config += validateHealthsHash

	// The content of resources fetched from a URL is part of the hash but is not itemized: the URL
	// might carry credentials and must not end up in the status.
	urlHash, err := urlPolicyRefsHash(ctx, clusterSummary, logger)
	if err != nil {
		return nil, nil, err
	}
	config += urlHash

	h := sha256.New()
	h.Write([]byte(config))
	return h.Sum(nil), references, nil
}

// getResourcesValidateHealthsHash returns the hash of the ValidateHealths applying to the Resources feature
func getResourcesValidateHealthsHash(clusterSummary *configv1beta1.ClusterSummary) (string, error) {
	result := ""
	for i := range clusterSummary.Spec.ClusterProfileSpec.ValidateHealths {
		h := &clusterSummary.Spec.ClusterProfileSpec.ValidateHealths[i]
		if h.FeatureID == libsveltosv1beta1.FeatureResources {
			raw, err := json.Marshal(h)
			if err != nil {
				return "", err
			}

			hash := sha256.Sum256(raw)
			result += hex.EncodeToString((hash[:]))
		}
	}

	return result, nil
}

// urlPolicyRefsHash fetches each URL-based PolicyRef and returns a hash string
// that covers their content, tier, and template flag.
// Each URL is instantiated for the cluster before being fetched.
func urlPolicyRefsHash(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) (string, error) {

	result := ""
	for i := range clusterSummary.Spec.ClusterProfileSpec.PolicyRefs {
		ref := &clusterSummary.Spec.ClusterProfileSpec.PolicyRefs[i]
		if ref.RemoteURL == nil {
			continue
		}
		instantiatedURL, err := instantiateRemoteURL(ctx, ref.RemoteURL.URL, clusterSummary.Spec.ClusterNamespace,
			clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to instantiate URL %s: %v",
				ref.RemoteURL.URL, err))
			// Ignore template instantiation error (deployment reports it)
			continue
		}
		secretReader, err := getReferenceClient(getManagementClusterClient(), clusterSummary)
		if err != nil {
			return "", err
		}
		opts := remoteFetchOptions{
			secretRef:             ref.RemoteURL.SecretRef,
			insecureSkipTLSVerify: ref.RemoteURL.InsecureSkipTLSVerify,
			plainHTTP:             ref.RemoteURL.PlainHTTP,
			secretReader:          secretReader,
		}
		body, err := fetchContent(ctx, instantiatedURL, opts,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			clusterSummary.Spec.ClusterType, logger)
		if err != nil {
			if ref.Optional {
				logger.V(logs.LogInfo).Info(fmt.Sprintf(
					"optional URL source %s could not be fetched for hashing, ignoring: %v", instantiatedURL, err))
				continue
			}
			return "", err
		}
		h := sha256.Sum256(body)
		result += hex.EncodeToString(h[:])
		result += fmt.Sprintf("%d", ref.Tier)
		result += fmt.Sprintf("%t", ref.RemoteURL.Template)
	}
	return result, nil
}

func getInstantiatedPolicyRefInfo(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	sortedPolicyRefs []configv1beta1.PolicyRef, logger logr.Logger,
) (referencedObjects []corev1.ObjectReference, referencedObjectTiers map[corev1.ObjectReference]int32) {

	referencedObjects = make([]corev1.ObjectReference, 0, len(clusterSummary.Spec.ClusterProfileSpec.PolicyRefs))
	referencedObjectTiers = make(map[corev1.ObjectReference]int32, len(clusterSummary.Spec.ClusterProfileSpec.PolicyRefs))
	for i := range sortedPolicyRefs {
		reference := &sortedPolicyRefs[i]

		// URL-based refs have no Kubernetes object to look up; they are hashed separately.
		if reference.RemoteURL != nil {
			continue
		}

		namespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, c,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, reference.Namespace,
			clusterSummary.Spec.ClusterType)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to instantiate namespace for %s %s/%s: %v",
				reference.Kind, reference.Namespace, reference.Name, err))
			// Ignore template instantiation error
			continue
		}

		name, err := libsveltostemplate.GetReferenceResourceName(ctx, c, clusterSummary.Spec.ClusterNamespace,
			clusterSummary.Spec.ClusterName, reference.Name, clusterSummary.Spec.ClusterType)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to instantiate name for %s %s/%s: %v",
				reference.Kind, reference.Namespace, reference.Name, err))
			// Ignore template instantiation error
			continue
		}

		obj := corev1.ObjectReference{
			Kind:      sortedPolicyRefs[i].Kind,
			Namespace: namespace,
			Name:      name,
		}
		referencedObjects = append(referencedObjects, obj)
		referencedObjectTiers[obj] = reference.Tier
	}

	return referencedObjects, referencedObjectTiers
}

func getResourceRefs(clusterSummary *configv1beta1.ClusterSummary) []configv1beta1.PolicyRef {
	return clusterSummary.Spec.ClusterProfileSpec.PolicyRefs
}

// persistResourceReportsOnError still writes whatever ResourceReports were generated before returning
// deployError, so DryRun's ClusterReport isn't left unpopulated just because one resource failed to apply.
func persistResourceReportsOnError(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	isPullMode bool, remoteResourceReports []libsveltosv1beta1.ResourceReport, featureID libsveltosv1beta1.FeatureID,
	deployError error) error {

	if reportErr := updateClusterReportWithResourceReports(ctx, c, clusterSummary, isPullMode, remoteResourceReports,
		featureID); reportErr != nil {
		return reportErr
	}
	return deployError
}

// updateClusterReportWithResourceReports updates ClusterReport Status with ResourceReports.
// This is no-op unless mode is DryRun.
func updateClusterReportWithResourceReports(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary, pullMode bool, resourceReports []libsveltosv1beta1.ResourceReport,
	featureID libsveltosv1beta1.FeatureID) error {

	// In  pullmmode, agent will update the ClusterReports
	if pullMode {
		return nil
	}

	profileOwnerRef, err := configv1beta1.GetProfileOwnerReference(clusterSummary)
	if err != nil {
		return err
	}

	profileRef := &corev1.ObjectReference{
		APIVersion: profileOwnerRef.APIVersion,
		Kind:       profileOwnerRef.Kind,
		Name:       profileOwnerRef.Name,
	}

	isDryRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
	return clusterops.UpdateClusterReportWithResourceReports(ctx, c, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, isDryRun, profileRef,
		resourceReports, featureID)
}

func deployResourceSummary(ctx context.Context, clusterNamespace, clusterName string,
	clusterSummary *configv1beta1.ClusterSummary, clusterType libsveltosv1beta1.ClusterType,
	deployed []libsveltosv1beta1.Resource, logger logr.Logger) error {

	resources := make([]libsveltosv1beta1.Resource, len(deployed))

	for i := range deployed {
		resources[i] = libsveltosv1beta1.Resource{
			Namespace:                   deployed[i].Namespace,
			Name:                        deployed[i].Name,
			Group:                       deployed[i].Group,
			Kind:                        deployed[i].Kind,
			Version:                     deployed[i].Version,
			IgnoreForConfigurationDrift: deployed[i].IgnoreForConfigurationDrift,
		}
	}

	clusterClient, err := getResourceSummaryClient(ctx, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	resourceSummaryNameInfo := getResourceSummaryNameInfo(clusterNamespace, clusterSummary.Name)

	return deployer.DeployResourceSummaryInCluster(ctx, clusterClient, resourceSummaryNameInfo, clusterNamespace,
		clusterName, clusterSummary.Name, clusterType, resources, nil, nil,
		clusterSummary.Spec.ClusterProfileSpec.DriftExclusions, logger)
}

// deployPolicyRefs deploys in a managed Cluster the policies contained in the Data section of each
// referenced ConfigMap/Secret
func deployPolicyRefs(ctx context.Context, c client.Client, remoteConfig *rest.Config, remoteClient client.Client,
	clusterSummary *configv1beta1.ClusterSummary, featureHandler feature, logger logr.Logger,
) (localReports, remoteReports []libsveltosv1beta1.ResourceReport, err error) {

	refs := featureHandler.getRefs(clusterSummary)

	var objectsToDeployLocally []referencedObject
	var objectsToDeployRemotely []referencedObject
	// collect all referenced resources whose content need to be deployed
	// in the management cluster (local) or manaded cluster (remote)
	objectsToDeployLocally, objectsToDeployRemotely = collectReferencedObjects(refs)

	return deployReferencedObjects(ctx, c, remoteConfig, remoteClient, clusterSummary,
		objectsToDeployLocally, objectsToDeployRemotely, logger)
}
