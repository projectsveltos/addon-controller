/*
Copyright 2022-23. projectsveltos.io. All rights reserved.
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
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	driftdetection "github.com/projectsveltos/addon-controller/pkg/drift-detection"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/crd"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/patcher"
	pullmode "github.com/projectsveltos/libsveltos/lib/pullmode"
	"github.com/projectsveltos/libsveltos/lib/randutils"
	"github.com/projectsveltos/libsveltos/lib/sveltos_upgrade"
)

const (
	deploymentKind         = "Deployment"
	namespaceKind          = "Namespace"
	clusterRoleBindingKind = "ClusterRoleBinding"

	driftDetectionClusterNamespaceLabel = "cluster-namespace"
	driftDetectionClusterNameLabel      = "cluster-name"
	driftDetectionClusterTypeLabel      = "cluster-type"
	driftDetectionFeatureLabelKey       = "feature"
	driftDetectionFeatureLabelValue     = "drift-detection"
)

const (
	// This optional annotation enables **per-cluster configuration overrides** for Sveltos drift-detection-manager,
	// addressing the limitation of the global configuration.
	// The value must be a reference to a ConfigMap and supports the following formats:
	// <namespace>/<name>: Explicitly specifies the ConfigMap namespace and name.
	// <name> (or /<name>): Assumes the ConfigMap is in the same namespace as the Cluster instance being annotated.
	//
	// The referenced ConfigMap contains the configuration data which Sveltos will use to override
	// the default or globally set configuration parameters (e.g., environment variables, settings)
	// for components deployed within this managed cluster (such as the drift-detection-manager).
	//
	// **The configuration data within the ConfigMap must be a patch of one of the following types:**
	// * **Strategic Merge Patch**
	// * **JSON Patch (RFC6902)**
	driftDetectionOverrideAnnotation = "driftdetection.projectsveltos.io/config-override-ref"

	// This optional annotation restricts namespaced-resource access to the listed namespaces: a
	// comma-separated list, e.g. "ns-a,ns-b,ns-c". Named under agent.projectsveltos.io, not
	// driftdetection.projectsveltos.io, since it has more than one consumer, each with its own
	// rule for when it applies:
	//
	//   - drift-detection-manager (and sveltos-agent, wired up the same way) honors it in
	//     agentless (management-cluster) mode and in pull mode. In agentless mode it checks
	//     directly against the sveltos-license Secret for a valid Sveltos Enterprise license
	//     granting NamespaceScopedAgents, falling back to watching everything, cluster-wide, if
	//     the license is missing or invalid: the paid differentiator there, since continuous
	//     deployment under restricted RBAC works either way (see below), but continuous drift
	//     detection under restricted RBAC requires a license. In pull mode no separate check is
	//     done: using pull mode at all already requires its own Sveltos license. Plain push mode
	//     has no connectivity to verify a license at all, so the flag is a no-op there regardless
	//     of what addon-controller passes.
	//   - addon-controller's own search for stale resources to remove (processDeployedGVKs)
	//     honors it unconditionally: no license check, agentless or not. Unlike watching for
	//     drift, this isn't a premium capability — without it, a genuinely RBAC-restricted
	//     credential just can't deploy at all, license or no license.
	//
	// Cluster-scoped resources are unaffected in both cases, since they have no namespace for
	// this restriction to apply to.
	agentWatchNamespacesAnnotation = "agent.projectsveltos.io/watch-namespaces"
)

func getDriftDetectionNamespaceInMgmtCluster(sveltosNamespace string) string {
	return sveltosNamespace
}

func deployDriftDetectionManagerInCluster(ctx context.Context, c client.Client,
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode, startInMgmtCluster bool,
	logger logr.Logger) error {

	logger = logger.WithValues("clustersummary", applicant)
	logger = logger.WithValues("cluster", fmt.Sprintf("%s:%s/%s", clusterType, clusterNamespace, clusterName))
	logger.V(logs.LogDebug).Info("deploy drift detection manager: do not send updates mode")

	patches, err := getDriftDetectionManagerPatches(ctx, c, clusterNamespace, clusterName, clusterType,
		startInMgmtCluster && !isPullMode, logger)
	if err != nil {
		return err
	}

	watchNamespaces, err := getAgentWatchNamespaces(ctx, c, clusterNamespace, clusterName,
		clusterType, logger)
	if err != nil {
		return err
	}

	err = deployDriftDetectionCRDs(ctx, clusterNamespace, clusterName, applicant, featureID, clusterType,
		isPullMode, startInMgmtCluster, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("Deploying drift-detection-manager")
	// Deploy DriftDetectionManager
	if startInMgmtCluster && !isPullMode {
		restConfig := getManagementClusterConfig()
		if isDriftDetectionGroupingEnabled() {
			shardKey, err := getClusterShardKey(ctx, c, clusterNamespace, clusterName, clusterType)
			if err != nil {
				return err
			}
			return deployDriftDetectionManagerInGroup(ctx, c, restConfig, clusterNamespace, clusterName,
				"do-not-send-updates", clusterType, shardKey, watchNamespaces, patches, logger)
		}
		return deployDriftDetectionManagerOfCluster(ctx, c, restConfig, clusterNamespace, clusterName,
			"do-not-send-updates", clusterType, patches, watchNamespaces, logger)
	}

	if !isPullMode && len(watchNamespaces) > 0 {
		logger.V(logs.LogInfo).Info(fmt.Sprintf(
			"%s is only supported for agentless (management-cluster) or pull-mode deploys, ignoring it for this push-mode cluster",
			agentWatchNamespacesAnnotation))
	}

	return deployDriftDetectionManagerInManagedCluster(ctx, clusterNamespace, clusterName,
		applicant, featureID, "do-not-send-updates", clusterType, patches, watchNamespaces, logger)
}

// getDriftDetectionManagerPatches returns the patches to apply to the drift-detection-manager of
// the cluster: the ones configured for the cluster, falling back to the global ones. When
// drift-detection-manager serves a group of clusters (grouped), only the global ones apply.
func getDriftDetectionManagerPatches(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType, inMgmtCluster bool,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	// Attempt to retrieve configuration overrides specific to this cluster.
	// If no cluster-specific overrides are found (patches == nil), fall back
	// to checking for globally configured overrides.
	patches, err := getPerClusterDriftDetectionManagerPatches(ctx, c, clusterNamespace, clusterName,
		clusterType, logger)
	if err != nil {
		return nil, err
	}

	if patches != nil && inMgmtCluster && isDriftDetectionGroupingEnabled() {
		logger.V(logs.LogInfo).Info(fmt.Sprintf(
			"%s is ignored: drift-detection-manager serves a group of clusters, only global patches apply",
			driftDetectionOverrideAnnotation))
		patches = nil
	}

	if patches == nil {
		return getGlobalDriftDetectionManagerPatches(ctx, c, logger)
	}

	return patches, nil
}

// getClusterShardKey returns the shard the cluster belongs to ("" if it is not sharded).
func getClusterShardKey(ctx context.Context, c client.Client, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType) (string, error) {

	cluster, err := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if err != nil {
		return "", err
	}

	return cluster.GetAnnotations()[libsveltosv1beta1.ShardAnnotation], nil
}

// getAgentWatchNamespaces reads agentWatchNamespacesAnnotation off the Cluster/SveltosCluster
// instance, the same way getPerClusterDriftDetectionManagerPatches reads its own annotation.
// Returns nil, not an error, when the Cluster instance, the annotation, or its value is missing:
// all of which mean "no restriction configured", the same as an empty --watch-namespaces on
// drift-detection-manager itself. See agentWatchNamespacesAnnotation's doc comment for how its
// two callers (this file, and processDeployedGVKs) differ in when they apply it.
func getAgentWatchNamespaces(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]string, error) {

	cluster, err := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	annotations := cluster.GetAnnotations()
	if annotations == nil {
		return nil, nil
	}

	value, ok := annotations[agentWatchNamespacesAnnotation]
	if !ok || value == "" {
		return nil, nil
	}

	namespaces := make([]string, 0)
	for _, ns := range strings.Split(value, ",") {
		ns = strings.TrimSpace(ns)
		if ns != "" {
			namespaces = append(namespaces, ns)
		}
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("drift-detection-manager watch namespaces: %v", namespaces),
		"annotation", agentWatchNamespacesAnnotation)

	return namespaces, nil
}

func deployDriftDetectionCRDs(ctx context.Context, clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType, isPullMode, startInMgmtCluster bool, logger logr.Logger) error {

	// CRDs must be deployed alongside the agent. Since the management cluster already contains these CRDs,
	// this operation is a no-op if the agent is deployed there.
	if startInMgmtCluster && !isPullMode {
		return nil
	}

	var err error
	cacheMgr := clustercache.GetManager()
	remoteConfig, err := cacheMgr.GetKubernetesRestConfig(ctx, getManagementClusterClient(), clusterNamespace,
		clusterName, "", "", clusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get cluster rest config")
		return err
	}

	logger.V(logs.LogDebug).Info("deploy debuggingConfiguration CRD")

	// Deploy DebuggingConfiguration CRD
	err = deployDebuggingConfigurationCRD(ctx, remoteConfig, clusterNamespace, clusterName, applicant,
		featureID, isPullMode, logger)
	if err != nil {
		return err
	}

	logger.V(logs.LogDebug).Info("deploy resourceSummary CRD")
	// Deploy ResourceSummary CRD
	err = deployResourceSummaryCRD(ctx, remoteConfig, clusterNamespace, clusterName, applicant,
		featureID, isPullMode, logger)
	if err != nil {
		return err
	}

	return nil
}

// deployDebuggingConfigurationCRD deploys DebuggingConfiguration CRD in remote cluster
func deployDebuggingConfigurationCRD(ctx context.Context, remoteRestConfig *rest.Config,
	clusterNamespace, clusterName, applicant, featureID string, isPullMode bool, logger logr.Logger) error {

	u, err := k8s_utils.GetUnstructured(crd.GetDebuggingConfigurationCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("failed to get DebuggingConfiguration CRD unstructured: %v", err))
		return err
	}

	if isPullMode {
		resources := map[string][]unstructured.Unstructured{}
		resources["debugging-configuration-crd"] = []unstructured.Unstructured{*u}

		err = pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
			configv1beta1.ClusterSummaryKind, applicant, featureID, resources, true, logger)
		if err != nil {
			logger.V(logs.LogInfo).Info(
				fmt.Sprintf("failed to stage DebuggingConfiguration CRD: %v", err))
			return err
		}
		return nil
	}

	return deployUnstructuredResources(ctx, remoteRestConfig, []*unstructured.Unstructured{u}, logger)
}

// deployResourceSummaryCRD deploys ResourceSummary CRD in remote cluster
func deployResourceSummaryCRD(ctx context.Context, remoteRestConfig *rest.Config,
	clusterNamespace, clusterName, applicant, featureID string, isPullMode bool, logger logr.Logger) error {

	rsCRD, err := k8s_utils.GetUnstructured(crd.GetResourceSummaryCRDYAML())
	if err != nil {
		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("failed to get ResourceSummary CRD unstructured: %v", err))
		return err
	}

	if isPullMode {
		resources := map[string][]unstructured.Unstructured{}
		resources["resource-summary-crd"] = []unstructured.Unstructured{*rsCRD}
		err = pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
			configv1beta1.ClusterSummaryKind, applicant, featureID, resources, true, logger)
		if err != nil {
			logger.V(logs.LogInfo).Info(
				fmt.Sprintf("failed to stage DebuggingConfiguration CRD: %v", err))
			return err
		}
		return nil
	}

	return deployUnstructuredResources(ctx, remoteRestConfig, []*unstructured.Unstructured{rsCRD}, logger)
}

func prepareDriftDetectionManagerYAML(driftDetectionManagerYAML, clusterNamespace, clusterName, mode string,
	clusterType libsveltosv1beta1.ClusterType, watchNamespaces []string) string {

	if mode != doNotSendUpdatesMode {
		driftDetectionManagerYAML = strings.ReplaceAll(driftDetectionManagerYAML, doNotSendUpdatesMode, "send-updates")
	}

	driftDetectionManagerYAML =
		strings.ReplaceAll(driftDetectionManagerYAML, "cluster-namespace=", fmt.Sprintf("cluster-namespace=%s", clusterNamespace))
	driftDetectionManagerYAML =
		strings.ReplaceAll(driftDetectionManagerYAML, "cluster-name=", fmt.Sprintf("cluster-name=%s", clusterName))
	driftDetectionManagerYAML =
		strings.ReplaceAll(driftDetectionManagerYAML, "cluster-type=", fmt.Sprintf("cluster-type=%s", clusterType))
	driftDetectionManagerYAML =
		strings.ReplaceAll(driftDetectionManagerYAML, "v=5", "v=0")

	// Unlike cluster-namespace/cluster-name/cluster-type above, this substitution is a no-op
	// (empty in, empty out) when watchNamespaces is empty, keeping today's cluster-wide default.
	if len(watchNamespaces) > 0 {
		driftDetectionManagerYAML = strings.ReplaceAll(driftDetectionManagerYAML, "watch-namespaces=",
			fmt.Sprintf("watch-namespaces=%s", strings.Join(watchNamespaces, ",")))
	}

	registry := getDriftDetectionRegistry()
	if registry != "" {
		driftDetectionManagerYAML = replaceRegistry(driftDetectionManagerYAML, registry)
	}

	return driftDetectionManagerYAML
}

func replaceRegistry(agentYAML, registry string) string {
	oldRegistry := "docker.io"
	return strings.Replace(agentYAML, oldRegistry, registry, 1)
}

// deployDriftDetectionManagerInManagedCluster deploys the drift-detection-manager component within the managed cluster.
func deployDriftDetectionManagerInManagedCluster(ctx context.Context,
	clusterNamespace, clusterName, applicant, featureID, mode string,
	clusterType libsveltosv1beta1.ClusterType, patches []libsveltosv1beta1.Patch, watchNamespaces []string,
	logger logr.Logger) error {

	// Sveltos resources are deployed using cluster-admin role.
	cacheMgr := clustercache.GetManager()
	remoteRestConfig, err := cacheMgr.GetKubernetesRestConfig(ctx, getManagementClusterClient(),
		clusterNamespace, clusterName, "", "", clusterType, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get cluster rest config")
		return err
	}

	logger.V(logs.LogDebug).Info("deploy drift-detection-manager in managed cluster")
	driftDetectionManagerYAML := string(driftdetection.GetDriftDetectionManagerYAML())

	driftDetectionManagerYAML = prepareDriftDetectionManagerYAML(driftDetectionManagerYAML, clusterNamespace,
		clusterName, mode, clusterType, watchNamespaces)

	return deployDriftDetectionManagerResources(ctx, remoteRestConfig, clusterNamespace, clusterName,
		clusterType, false, applicant, featureID, driftDetectionManagerYAML, nil, patches, logger)
}

// deployDriftDetectionManagerInManagementCluster deploys drift-detection-manager in the management cluster
// When deploying drift-detection-manager in the management cluster, there is one Deployment instance
// of drift-detection-manager per cluster.
// Those instances are all running in the namespace where projectsveltos is deployed
func deployDriftDetectionManagerInManagementCluster(ctx context.Context, restConfig *rest.Config,
	clusterNamespace, clusterName, mode string, clusterType libsveltosv1beta1.ClusterType,
	patches []libsveltosv1beta1.Patch, watchNamespaces []string, logger logr.Logger) error {

	logger.V(logs.LogDebug).Info("deploy drift-detection-manager in management cluster")
	driftDetectionManagerYAML := string(driftdetection.GetDriftDetectionManagerInMgmtClusterYAML())

	driftDetectionManagerYAML = prepareDriftDetectionManagerYAML(driftDetectionManagerYAML, clusterNamespace,
		clusterName, mode, clusterType, watchNamespaces)

	// Following labels are added on the objects representing the drift-detection-manager
	// for this cluster.
	lbls := getDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)

	name, found, err := findDriftDetectionManagerDeployment(ctx, restConfig, lbls, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("failed to get name for drift-detection-manager deployment: %v", err))
		return err
	}

	if !found {
		// Every ClusterSummary of the cluster deploys the drift-detection-manager from its own worker. Creating
		// one takes a while: without the lock each worker would find none and create its own, and nothing
		// removes the extra ones afterwards.
		unlock, err := driftDetectionManagerCreationLocks.lock(ctx,
			getDriftDetectionManagerLockKey(clusterNamespace, clusterName, clusterType))
		if err != nil {
			return err
		}
		defer unlock()

		// Another worker may have created it while this one was waiting.
		name, found, err = findDriftDetectionManagerDeployment(ctx, restConfig, lbls, logger)
		if err != nil {
			logger.V(logs.LogInfo).Info(
				fmt.Sprintf("failed to get name for drift-detection-manager deployment: %v", err))
			return err
		}
		if !found {
			name = newDriftDetectionManagerDeploymentName()
		}
	}

	driftDetectionManagerYAML = strings.ReplaceAll(driftDetectionManagerYAML, "$NAME", name)
	return deployDriftDetectionManagerResources(ctx, restConfig, clusterNamespace, clusterName,
		clusterType, true, "", "", driftDetectionManagerYAML, lbls, patches, logger)
}

var (
	// driftDetectionManagerCreationLocks serializes, per cluster, finding or creating its drift-detection-manager.
	// All ClusterSummaries of a cluster are reconciled by the same addon-controller instance, so a lock held in
	// memory is enough.
	driftDetectionManagerCreationLocks = newKeyedLock()
)

func getDriftDetectionManagerLockKey(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType) string {

	return fmt.Sprintf("%s/%s/%s", clusterType, clusterNamespace, clusterName)
}

// keyedLock is a set of locks identified by a key. Unlike sync.Mutex, waiting for a lock gives up when the
// context is done.
type keyedLock struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

func newKeyedLock() *keyedLock {
	return &keyedLock{locks: map[string]chan struct{}{}}
}

// lock waits for the lock of key. The returned function releases it.
func (k *keyedLock) lock(ctx context.Context, key string) (unlock func(), err error) {
	k.mu.Lock()
	l, ok := k.locks[key]
	if !ok {
		l = make(chan struct{}, 1)
		k.locks[key] = l
	}
	k.mu.Unlock()

	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// deployDriftDetectionManagerResources handles drift-detection-component deployment.
// deployToMgmtCluster indicates whether to target the management cluster or the managed cluster.
func deployDriftDetectionManagerResources(ctx context.Context, restConfig *rest.Config,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType, deployToMgmtCluster bool,
	applicant, featureID, driftDetectionManagerYAML string,
	lbls map[string]string, patches []libsveltosv1beta1.Patch, logger logr.Logger) error {

	resources := make(map[string][]unstructured.Unstructured)
	index := driftDetectionManagerDeploymentName
	resources[index] = []unstructured.Unstructured{}

	elements, err := deployer.CustomSplit(driftDetectionManagerYAML)
	if err != nil {
		return err
	}
	for i := range elements {
		policy, err := k8s_utils.GetUnstructured([]byte(elements[i]))
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to parse drift detection manager yaml: %v", err))
			return err
		}

		if lbls != nil {
			// Add extra labels
			currentLabels := policy.GetLabels()
			if currentLabels == nil {
				currentLabels = make(map[string]string)
			}
			for k := range lbls {
				currentLabels[k] = lbls[k]
			}
			policy.SetLabels(currentLabels)

			if policy.GetKind() == deploymentKind {
				policy, err = addTemplateSpecLabels(policy, lbls)
				if err != nil {
					logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to set deployment spec.template.labels: %v", err))
					return err
				}
			}
		}

		if err := updateResourceNamespace(policy, getSveltosNamespace()); err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to update resource namespace")
			return err
		}

		var referencedUnstructured []*unstructured.Unstructured
		if len(patches) > 0 {
			p := &patcher.CustomPatchPostRenderer{Patches: patches}
			referencedUnstructured, err = p.RunUnstructured(
				[]*unstructured.Unstructured{policy},
			)
			if err != nil {
				logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to patch drift-detection-manager: %v", err))
				return err
			}
		} else {
			referencedUnstructured = append(referencedUnstructured, policy)
		}

		// This means SveltosCluster is in pull mode
		if restConfig == nil {
			resources[index] = append(resources[index], convertPointerSliceToValueSlice(referencedUnstructured)...)
		} else if deployToMgmtCluster {
			err = deployUnstructuredResources(ctx, restConfig, referencedUnstructured, logger)
			if err != nil {
				return err
			}
		} else {
			err = deployUnstructuredResourcesToManagedCluster(ctx, clusterNamespace, clusterName,
				clusterType, referencedUnstructured, logger)
			if err != nil {
				return err
			}
		}
	}

	// This means SveltosCluster is in pull mode
	if restConfig == nil {
		err = pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
			configv1beta1.ClusterSummaryKind, applicant, featureID, resources, true, logger)
		if err != nil {
			return err
		}
	}

	return nil
}

func deployUnstructuredResources(ctx context.Context, restConfig *rest.Config,
	referencedUnstructured []*unstructured.Unstructured, logger logr.Logger) error {

	return deployUnstructuredResourcesWithResolver(ctx, referencedUnstructured,
		func(policy *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
			return k8s_utils.GetDynamicResourceInterface(restConfig, policy.GroupVersionKind(), policy.GetNamespace())
		}, logger)
}

func deployUnstructuredResourcesToManagedCluster(ctx context.Context,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	referencedUnstructured []*unstructured.Unstructured, logger logr.Logger) error {

	return deployUnstructuredResourcesWithResolver(ctx, referencedUnstructured,
		func(policy *unstructured.Unstructured) (dynamic.ResourceInterface, error) {
			return clustercache.GetManager().GetDynamicResourceInterface(ctx, getManagementClusterClient(),
				clusterNamespace, clusterName, "", "", clusterType,
				policy.GroupVersionKind(), policy.GetNamespace(), logger)
		}, logger)
}

func deployUnstructuredResourcesWithResolver(ctx context.Context,
	referencedUnstructured []*unstructured.Unstructured,
	getDR func(policy *unstructured.Unstructured) (dynamic.ResourceInterface, error),
	logger logr.Logger) error {

	for i := range referencedUnstructured {
		policy := referencedUnstructured[i]

		dr, err := getDR(policy)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get dynamic client: %v", err))
			return err
		}

		options := metav1.ApplyOptions{
			FieldManager: getAgentFieldManager(policy),
			Force:        true,
		}

		_, err = dr.Apply(ctx, policy.GetName(), policy, options)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to apply policy Kind: %s Name: %s: %v",
				policy.GetKind(), policy.GetName(), err))
			return err
		}
	}

	return nil
}

// getAgentFieldManager returns the field manager to use when applying a Sveltos agent manifest.
// A ClusterProfile can manage the Namespace the agents are deployed in (to set Pod Security labels
// for instance). libsveltos applies ClusterProfile resources with the applyPatchFieldManager. If the
// agent manifest, whose Namespace has no labels, were applied with the same manager and force, the
// labels set by the ClusterProfile would be removed. Namespace is the only object that needs a
// distinct manager: other objects are owned by the agent deployment alone, and keeping
// applyPatchFieldManager for them avoids leaving fields owned by a manager that no longer applies them.
func getAgentFieldManager(policy *unstructured.Unstructured) string {
	if policy.GetKind() == namespaceKind {
		return agentNamespaceFieldManager
	}
	return applyPatchFieldManager
}

func unDeployResourceSummaryInstance(ctx context.Context, clusterNamespace, clusterName, applicant string,
	clusterType libsveltosv1beta1.ClusterType, logger logr.Logger) error {

	// ResourceSummaries reside in the same cluster as the drift detection component.
	// This function dynamically selects the appropriate Kubernetes client:
	// - Management cluster's client if drift detection is deployed there.
	// - A managed cluster's client (obtained via clusterproxy) if drift detection is in a managed cluster.

	clusterClient, err := getResourceSummaryClient(ctx, clusterNamespace, clusterName, clusterType, logger)
	if err != nil {
		return err
	}

	// This is no op for SveltosCluster in pull mode. Agent takes care of managing ResourceSummaries
	if clusterClient == nil {
		return nil
	}

	resourceSummaryCRD := &apiextensionsv1.CustomResourceDefinition{}
	err = clusterClient.Get(ctx,
		types.NamespacedName{Name: resourceSummaryCRDName}, resourceSummaryCRD)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(logs.LogVerbose).Info("resourceSummary CRD not present.")
			return nil
		}
		return err
	}

	logger.V(logs.LogDebug).Info("unDeploy resourceSummary instance")

	resourceSummaryNameInfo := getResourceSummaryNameInfo(clusterNamespace, applicant)
	currentResourceSummary := &libsveltosv1beta1.ResourceSummary{}
	err = clusterClient.Get(ctx, resourceSummaryNameInfo, currentResourceSummary)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(logs.LogDebug).Info("resourceSummary instance not present.")
			return nil
		}

		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get resourceSummary. Err %s", err.Error()))
		return err
	}

	return clusterClient.Delete(ctx, currentResourceSummary)
}

// listDriftDetectionManagerDeployments returns the drift-detection-manager Deployments in the management
// cluster matching lbls.
func listDriftDetectionManagerDeployments(ctx context.Context, restConfig *rest.Config,
	lbls map[string]string) ([]appsv1.Deployment, error) {

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}

	// using client and a List would require permission at cluster level. So using clientset instead
	deployments, err := clientset.AppsV1().Deployments(getDriftDetectionNamespaceInMgmtCluster(getSveltosNamespace())).
		List(ctx, metav1.ListOptions{LabelSelector: labels.Set(lbls).String()})
	if err != nil {
		return nil, err
	}

	return deployments.Items, nil
}

// getDriftDetectionManagerDeploymentName returns the name of the drift-detection-manager Deployment
// started in the management cluster for the cluster matching lbls, or a new random name if there is none.
func getDriftDetectionManagerDeploymentName(ctx context.Context, restConfig *rest.Config,
	lbls map[string]string, logger logr.Logger) (string, error) {

	name, found, err := findDriftDetectionManagerDeployment(ctx, restConfig, lbls, logger)
	if err != nil {
		return "", err
	}
	if !found {
		return newDriftDetectionManagerDeploymentName(), nil
	}

	return name, nil
}

func newDriftDetectionManagerDeploymentName() string {
	const nameLength = 20
	return "drift-detection-" + randutils.RandomString(nameLength)
}

// findDriftDetectionManagerDeployment returns the name of the drift-detection-manager Deployment started in
// the management cluster for the cluster matching lbls. found is false if there is none.
// If there are several, all but the oldest are removed.
func findDriftDetectionManagerDeployment(ctx context.Context, restConfig *rest.Config,
	lbls map[string]string, logger logr.Logger) (name string, found bool, err error) {

	deployments, err := listDriftDetectionManagerDeployments(ctx, restConfig, lbls)
	if err != nil {
		return "", false, err
	}

	// A Deployment being deleted is going away: keeping it would leave the cluster with none.
	deployments = slices.DeleteFunc(deployments, func(d appsv1.Deployment) bool {
		return d.DeletionTimestamp != nil
	})

	if len(deployments) == 0 {
		return "", false, nil
	}

	// Concurrent deploys, from several addon-controller instances for example, can each create one.
	// Keep exactly one, as the ResourceSummaries it already put a finalizer on need it to release them.
	// Oldest first, then by name, so that every caller keeps the same one.
	slices.SortFunc(deployments, func(a, b appsv1.Deployment) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})

	kept := deployments[0].Name
	if len(deployments) > 1 {
		if err := removeDuplicateDriftDetectionManagers(ctx, restConfig, deployments[1:], kept, logger); err != nil {
			return "", false, err
		}
	}

	return kept, true, nil
}

// removeDuplicateDriftDetectionManagers deletes duplicates on a best-effort basis: failing would fail
// a deploy that has a usable drift-detection-manager, and a leftover duplicate is removed by the next
// call or, once the cluster is gone, by the stale drift-detection resource cleanup.
func removeDuplicateDriftDetectionManagers(ctx context.Context, restConfig *rest.Config,
	duplicates []appsv1.Deployment, kept string, logger logr.Logger) error {

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}

	for i := range duplicates {
		d := &duplicates[i]
		err := clientset.AppsV1().Deployments(d.Namespace).Delete(ctx, d.Name, metav1.DeleteOptions{})
		if apierrors.IsNotFound(err) {
			// Callers racing on the same duplicates: another one already deleted it.
			continue
		}
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to delete duplicate drift-detection-manager %s: %v",
				d.Name, err))
			continue
		}
		logger.V(logs.LogInfo).Info(fmt.Sprintf("deleted duplicate drift-detection-manager %s, keeping %s",
			d.Name, kept))
	}

	return nil
}

// getClusterDataFromDriftDetectionManagerDeployment extracts the cluster's namespace, name, and type
// from the labels of a Deployment representing the drift-detection-manager for a specific cluster.
// It returns the clusterNamespace, clusterName, clusterType, and a boolean indicating success.
func getClusterDataFromDriftDetectionManagerDeployment(deployment *appsv1.Deployment) (
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType, success bool) {

	lbls := deployment.GetLabels()
	if lbls == nil {
		return "", "", "", false
	}

	// 1. Get Cluster Namespace
	clusterNamespace, ok := lbls[driftDetectionClusterNamespaceLabel]
	if !ok || clusterNamespace == "" {
		return "", "", "", false
	}

	// 2. Get Cluster Name
	clusterName, ok = lbls[driftDetectionClusterNameLabel]
	if !ok || clusterName == "" {
		return "", "", "", false
	}

	// 3. Get Cluster Type (and convert it back to the proper type)
	clusterTypeStr, ok := lbls[driftDetectionClusterTypeLabel]
	if !ok || clusterTypeStr == "" {
		return "", "", "", false
	}

	// Convert the string representation (which was lowercased) back to the ClusterType enum.
	clusterType = libsveltosv1beta1.ClusterTypeCapi
	if strings.EqualFold(clusterTypeStr, string(libsveltosv1beta1.ClusterTypeSveltos)) {
		clusterType = libsveltosv1beta1.ClusterTypeSveltos
	}

	return clusterNamespace, clusterName, clusterType, true
}

func getDriftDetectionManagerLabels(clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType) map[string]string {

	// Following labels are added on the objects representing the drift-detection-manager
	// for this cluster.
	lbls := make(map[string]string)
	lbls[driftDetectionClusterNamespaceLabel] = clusterNamespace
	lbls[driftDetectionClusterNameLabel] = clusterName
	lbls[driftDetectionClusterTypeLabel] = strings.ToLower(string(clusterType))
	lbls[driftDetectionFeatureLabelKey] = driftDetectionFeatureLabelValue
	return lbls
}

// removeDriftDetectionManagerFromManagementCluster removes the drift-detection-manager resources
// installed in the management cluster for the cluster: clusterType:clusterNamespace/clusterName
func removeDriftDetectionManagerFromManagementCluster(ctx context.Context,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) error {

	// Get YAML containing drift-detection-manager resources
	driftDetectionManagerYAML := string(driftdetection.GetDriftDetectionManagerInMgmtClusterYAML())
	driftDetectionManagerYAML = prepareDriftDetectionManagerYAML(driftDetectionManagerYAML, clusterNamespace,
		clusterName, "", clusterType, nil)

	// Addon-controller deploys drift-detection-manager resources for each cluster matching at least
	// one ClusterProfile with SyncMode set to ContinuousWithDriftDetection.
	lbls := getDriftDetectionManagerLabels(clusterNamespace, clusterName, clusterType)
	name, err := getDriftDetectionManagerDeploymentName(ctx, getManagementClusterConfig(), lbls, logger)
	if err != nil {
		logger.V(logs.LogInfo).Info(
			fmt.Sprintf("failed to get name for drift-detection-manager deployment: %v", err))
		return err
	}

	driftDetectionManagerYAML = strings.ReplaceAll(driftDetectionManagerYAML, "$NAME", name)

	restConfig := getManagementClusterConfig()

	elements, err := deployer.CustomSplit(driftDetectionManagerYAML)
	if err != nil {
		return err
	}
	for i := range elements {
		policy, err := k8s_utils.GetUnstructured([]byte(elements[i]))
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to parse drift detection manager yaml: %v", err))
			return err
		}

		if policy.GetKind() == namespaceKind {
			policy.SetName(getSveltosNamespace())
		} else if policy.GetNamespace() != "" {
			policy.SetNamespace(getSveltosNamespace())
		}

		dr, err := k8s_utils.GetDynamicResourceInterface(restConfig, policy.GroupVersionKind(), policy.GetNamespace())
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get dynamic client: %v", err))
			return err
		}

		err = dr.Delete(ctx, policy.GetName(), metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to delete resource %s:%s/%s: %v",
				policy.GetKind(), policy.GetNamespace(), policy.GetName(), err))
		}
	}

	// Propagate the error here (unlike the deletes in the loop above): the caller turns this
	// into a requeue, so it gets retried via the reconciler instead of leaving the version
	// ConfigMap behind for good.
	if err := sveltos_upgrade.DeleteDriftDetectionVersion(ctx, getManagementClusterClient(), getSveltosNamespace(),
		clusterNamespace, clusterName, clusterType, true, logger); err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to delete driftDetection version configMap: %v", err))
		return err
	}

	return nil
}

func getDriftDetectionManagerPatchesOld(ctx context.Context, c client.Client,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	patches := make([]libsveltosv1beta1.Patch, 0)
	configMapName := getDriftDetectionConfigMap()
	configMap := &corev1.ConfigMap{}
	if configMapName != "" {
		err := c.Get(ctx,
			types.NamespacedName{Namespace: getSveltosNamespace(), Name: configMapName},
			configMap)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get ConfigMap %s: %v",
				configMapName, err))
			return nil, err
		}
	}

	for k := range configMap.Data {
		// Only Deployment can be patched
		patch := libsveltosv1beta1.Patch{
			Patch: configMap.Data[k],
			Target: &libsveltosv1beta1.PatchSelector{
				Kind:  deploymentKind,
				Group: appsGroupName,
			},
		}
		patches = append(patches, patch)
	}

	return patches, nil
}

func getDriftDetectionManagerPatchesNew(ctx context.Context, c client.Client,
	configMapNamespace, configMapName string, logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	configMap := &corev1.ConfigMap{}
	if configMapName != "" {
		err := c.Get(ctx,
			types.NamespacedName{Namespace: configMapNamespace, Name: configMapName},
			configMap)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get ConfigMap %s: %v",
				configMapName, err))
			return nil, err
		}
	}

	return getPatchesFromConfigMap(configMap, logger)
}

// getDriftDetectionOverrideConfigMap returns the ConfigMap the cluster references with
// driftDetectionOverrideAnnotation. It returns nil, with no error, when the annotation is missing or empty.
// The annotation value is either <namespace>/<name> or just <name>: when the namespace is missing or empty,
// the cluster's namespace is used.
func getDriftDetectionOverrideConfigMap(cluster client.Object) (*types.NamespacedName, error) {
	annotations := cluster.GetAnnotations()
	if annotations == nil {
		return nil, nil // No annotation, no override
	}

	configMapRef, ok := annotations[driftDetectionOverrideAnnotation]
	if !ok || configMapRef == "" {
		return nil, nil // Annotation present but empty, or not present
	}

	parts := strings.Split(configMapRef, "/")
	const two = 2
	switch len(parts) {
	case 1:
		return &types.NamespacedName{Namespace: cluster.GetNamespace(), Name: parts[0]}, nil
	case two:
		namespace := parts[0]
		if namespace == "" {
			namespace = cluster.GetNamespace()
		}
		return &types.NamespacedName{Namespace: namespace, Name: parts[1]}, nil
	default:
		return nil, fmt.Errorf("invalid configMap reference format: %s. Expected <namespace>/<name> or just <name>",
			configMapRef)
	}
}

func getPerClusterDriftDetectionManagerPatches(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	var cluster client.Object
	cluster, err := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}

	configMap, err := getDriftDetectionOverrideConfigMap(cluster)
	if err != nil {
		logger.Error(err, "invalid configMap reference format in annotation",
			"annotation", driftDetectionOverrideAnnotation)
		return nil, err
	}
	if configMap == nil {
		return nil, nil
	}

	patches, err := getDriftDetectionManagerPatchesNew(ctx, c, configMap.Namespace, configMap.Name, logger)
	if err != nil {
		logger.Error(err, "failed to get ConfigMap with drift-detection patches",
			"configMapNamespace", configMap.Namespace, "configMapName", configMap.Name)
		return nil, err
	}

	return patches, nil
}

// getPerClusterDriftDetectionOverrideHash returns a hash of the Data section of the ConfigMap the cluster
// references with driftDetectionOverrideAnnotation, or an empty string when no per-cluster override applies:
// the annotation is not set, the cluster is not found, or drift-detection-manager serves a group of clusters
// (the annotation is ignored then, see getDriftDetectionManagerPatches).
// An error is returned when the annotation is invalid or the ConfigMap cannot be read, the same way
// deploying drift-detection-manager fails.
func getPerClusterDriftDetectionOverrideHash(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) (string, error) {

	cluster, err := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}

	ref, err := getDriftDetectionOverrideConfigMap(cluster)
	if err != nil || ref == nil {
		return "", err
	}

	if getAgentInMgmtCluster() && isDriftDetectionGroupingEnabled() {
		isPullMode, err := clusterproxy.IsClusterInPullMode(ctx, c, clusterNamespace, clusterName,
			clusterType, logger)
		if err != nil {
			return "", err
		}
		if !isPullMode {
			return "", nil
		}
	}

	configMap := &corev1.ConfigMap{}
	if err := c.Get(ctx, *ref, configMap); err != nil {
		return "", err
	}

	return getDataSectionHash(configMap.Data), nil
}

func getGlobalDriftDetectionManagerPatches(ctx context.Context, c client.Client,
	logger logr.Logger) ([]libsveltosv1beta1.Patch, error) {

	configMapName := getDriftDetectionConfigMap()

	patches, err := getDriftDetectionManagerPatchesNew(ctx, c, getSveltosNamespace(), configMapName, logger)
	if err == nil {
		return patches, nil
	}

	return getDriftDetectionManagerPatchesOld(ctx, c, logger)
}

// getPatchFromConfigMapEntry parses a single ConfigMap entry into a Patch.
// The entry can either be a structured libsveltosv1beta1.Patch document (with a
// "patch" field and an optional "target"), or a legacy bare patch (the raw
// StrategicMerge/JSON6902 content, with no "patch" wrapper). Each entry is
// evaluated independently so a ConfigMap can mix both formats across its keys.
func getPatchFromConfigMapEntry(key, value string, logger logr.Logger) libsveltosv1beta1.Patch {
	patch := &libsveltosv1beta1.Patch{}
	err := yaml.Unmarshal([]byte(value), patch)
	if err != nil || patch.Patch == "" {
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("key %s is not a structured Patch (%v), "+
				"treating it as a legacy patch", key, err))
		}
		// Not a structured Patch document (or "patch" field is missing/empty). Fall back to
		// treating the whole entry as a legacy, bare patch.
		patch = &libsveltosv1beta1.Patch{
			Patch: value,
		}
	}

	if patch.Target == nil {
		patch.Target = &libsveltosv1beta1.PatchSelector{
			Kind:  deploymentKind,
			Group: appsGroupName,
		}
	}

	return *patch
}

func getPatchesFromConfigMap(configMap *corev1.ConfigMap, logger logr.Logger,
) ([]libsveltosv1beta1.Patch, error) {

	patches := make([]libsveltosv1beta1.Patch, 0)
	for k := range configMap.Data {
		patches = append(patches, getPatchFromConfigMapEntry(k, configMap.Data[k], logger))
	}

	return patches, nil
}

func addTemplateSpecLabels(u *unstructured.Unstructured, lbls map[string]string) (*unstructured.Unstructured, error) {
	var deployment appsv1.Deployment
	err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.UnstructuredContent(), &deployment)
	if err != nil {
		return nil, err
	}

	if deployment.Spec.Template.Labels == nil {
		deployment.Spec.Template.Labels = map[string]string{}
	}
	for k := range lbls {
		deployment.Spec.Template.Labels[k] = lbls[k]
	}

	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&deployment)
	if err != nil {
		return nil, err
	}

	var uDeployment unstructured.Unstructured
	uDeployment.SetUnstructuredContent(content)
	return &uDeployment, nil
}

// ResourceSummaries reside in the same cluster as the drift detection component.
// This function dynamically selects the appropriate Kubernetes client:
// - Management cluster's client if drift detection is deployed there.
// - A managed cluster's client (obtained via clusterproxy) if drift detection is in a managed cluster.
func getResourceSummaryClient(ctx context.Context, clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	logger logr.Logger) (client.Client, error) {

	if getAgentInMgmtCluster() {
		return getManagementClusterClient(), nil
	}

	// ResourceSummary is a Sveltos resource created in managed clusters.
	// Sveltos resources are always created using cluster-admin so that admin does not need to be
	// given such permissions.
	return clustercache.GetManager().GetKubernetesClient(ctx, getManagementClusterClient(),
		clusterNamespace, clusterName, "", "", clusterType, logger)
}

// Determines the NamespacedName for the ResourceSummary based on the drift detection component's deployment location.
// If deployed in the management cluster, it uses the cluster's namespace and a management-specific naming scheme.
// If deployed in a managed cluster, it uses the projectsveltos namespace and a managed-cluster-specific naming scheme.
func getResourceSummaryNameInfo(clusterNamespace, clusterSummaryName string) types.NamespacedName {
	var resourceSummaryNamespace, resourceSummaryName string

	if getAgentInMgmtCluster() {
		resourceSummaryNamespace = clusterNamespace
		resourceSummaryName = clusterops.GetResourceSummaryNameInManagemntCluster(clusterSummaryName)
	} else {
		resourceSummaryNamespace = clusterops.GetResourceSummaryNamespaceInManagedCluster(getSveltosNamespace())
		resourceSummaryName = clusterops.GetResourceSummaryNameInManagedCluster(clusterNamespace, clusterSummaryName)
	}

	return types.NamespacedName{Namespace: resourceSummaryNamespace, Name: resourceSummaryName}
}
