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
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/util/retry"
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
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
	"github.com/projectsveltos/libsveltos/lib/patcher"
	"github.com/projectsveltos/libsveltos/lib/pullmode"
	"github.com/projectsveltos/libsveltos/lib/roles"
	libsveltostemplate "github.com/projectsveltos/libsveltos/lib/template"
)

const (
	// clusterAnnotation identifies the managed cluster a resource was deployed for. Its value is
	// <cluster type prefix>/<cluster namespace>/<cluster name>: "/" cannot be part of a Kubernetes
	// name, so two different clusters never get the same value.
	clusterAnnotation = "projectsveltos.io/cluster"

	// clusterSummaryAnnotation is the annotation older versions set to identify the managed cluster a
	// resource was deployed for (despite the name, its value is not the name of a ClusterSummary). Its
	// value is <cluster type prefix>-<cluster namespace>-<cluster name>, so it can be the same for
	// two different clusters. It is no longer set: it is only read, to detect stale resources which
	// were deployed before clusterAnnotation was introduced.
	clusterSummaryAnnotation = "projectsveltos.io/clustersummary"

	deploymentTypeAnnotation     = "projectsveltos.io/deploymenttype"
	subresourcesAnnotation       = "projectsveltos.io/subresources"
	pathAnnotation               = "path"
	customResourceDefinitionKind = "CustomResourceDefinition"
)

type referencedObject struct {
	corev1.ObjectReference
	Tier                  int32
	SkipNamespaceCreation bool
	Force                 bool
	Optional              bool
	Path                  string
	// URL and related fields are set only for URL-based PolicyRefs (Kind == urlSourceKind).
	URL                   string
	IsTemplate            bool
	SecretRef             *corev1.SecretReference
	InsecureSkipTLSVerify bool
	PlainHTTP             bool
}

// getClusterAnnotationValue returns the value of clusterAnnotation for the cluster the ClusterSummary
// deploys to.
func getClusterAnnotationValue(clusterSummary *configv1beta1.ClusterSummary) string {
	prefix := clusterops.GetPrefix(clusterSummary.Spec.ClusterType)
	return fmt.Sprintf("%s/%s/%s", prefix, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName)
}

// getClusterSummaryAnnotationValue returns the value older versions set in clusterSummaryAnnotation.
func getClusterSummaryAnnotationValue(clusterSummary *configv1beta1.ClusterSummary) string {
	prefix := clusterops.GetPrefix(clusterSummary.Spec.ClusterType)
	return fmt.Sprintf("%s-%s-%s", prefix, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName)
}

// deployContentOfConfigMap deploys policies contained in a ConfigMap.
// Returns an error if one occurred. Otherwise it returns a slice containing the name of
// the policies deployed in the form of kind.group:namespace:name for namespaced policies
// and kind.group::name for cluster wide policies.
func deployContentOfConfigMap(ctx context.Context, deployingToMgmtCluster bool, destConfig *rest.Config,
	destClient client.Client, configMap *corev1.ConfigMap, reference *referencedObject, dCtx *deploymentContext,
	logger logr.Logger,
) ([]libsveltosv1beta1.ResourceReport, error) {

	resourceReports, err := deployContent(ctx, deployingToMgmtCluster, destConfig, destClient, configMap, configMap.Data,
		reference.Tier, reference.SkipNamespaceCreation, reference.Force, dCtx, logger)
	if err != nil {
		return resourceReports, fmt.Errorf("processing ConfigMap %s/%s: %w", configMap.Namespace, configMap.Name, err)
	}

	return resourceReports, nil
}

// deployContentOfSecret deploys policies contained in a Secret.
// Returns an error if one occurred. Otherwise it returns a slice containing the name of
// the policies deployed in the form of kind.group:namespace:name for namespaced policies
// and kind.group::name for cluster wide policies.
func deployContentOfSecret(ctx context.Context, deployingToMgmtCluster bool, destConfig *rest.Config,
	destClient client.Client, secret *corev1.Secret, reference *referencedObject, dCtx *deploymentContext,
	logger logr.Logger,
) ([]libsveltosv1beta1.ResourceReport, error) {

	data := make(map[string]string)
	for key, value := range secret.Data {
		data[key] = string(value)
	}

	resourceReports, err := deployContent(ctx, deployingToMgmtCluster, destConfig, destClient, secret, data,
		reference.Tier, reference.SkipNamespaceCreation, reference.Force, dCtx, logger)
	if err != nil {
		return resourceReports, fmt.Errorf("processing Secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}

	return resourceReports, nil
}

func deployContentOfSource(ctx context.Context, deployingToMgmtCluster bool, destConfig *rest.Config,
	destClient client.Client, source client.Object, reference *referencedObject, path string,
	dCtx *deploymentContext, logger logr.Logger) ([]libsveltosv1beta1.ResourceReport, error) {

	s := source.(sourcev1.Source)

	tmpDir, err := prepareFileSystemWithFluxSource(ctx, s, logger)
	if err != nil {
		return nil, err
	}

	if tmpDir == "" {
		return nil, nil
	}

	defer os.RemoveAll(tmpDir)

	// Path can be expressed as a template and instantiate using Cluster fields and
	// TemplateResourceRefs-collected resources.
	instantiatedPath, err := instantiateTemplateValues(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		dCtx.clusterSummary, dCtx.clusterSummary.GetName(), path, dCtx.clusterObjects, dCtx.mgmtResources, logger)
	if err != nil {
		return nil, err
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("using path %s", instantiatedPath))

	// check build path exists
	dirPath := filepath.Join(tmpDir, instantiatedPath)
	_, err = os.Stat(dirPath)
	if err != nil {
		logger.Error(err, "source path not found")
		return nil, err
	}

	var content map[string]string
	content, err = readFiles(dirPath)
	if err != nil {
		logger.Error(err, "failed to read content")
		return nil, err
	}

	return deployContent(ctx, deployingToMgmtCluster, destConfig, destClient, source, content,
		reference.Tier, reference.SkipNamespaceCreation, reference.Force, dCtx, logger)
}

func readFiles(dir string) (map[string]string, error) {
	files := make(map[string]string)

	// 1. Open the directory as a Root handle
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	// 2. WalkDir is faster than Walk as it doesn't Lstat every file unnecessarily
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() {
			// 3. Get the path relative to the root directory
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}

			// 4. Open the file via the Root handle to prevent symlink traversal
			f, err := root.Open(rel)
			if err != nil {
				return err
			}
			defer f.Close()

			content, err := io.ReadAll(f)
			if err != nil {
				return err
			}

			files[rel] = string(content)
		}
		return nil
	})

	return files, err
}

func instantiateTemplate(referencedObject client.Object, logger logr.Logger) bool {
	annotations := referencedObject.GetAnnotations()
	if annotations != nil {
		if _, ok := annotations[libsveltosv1beta1.PolicyTemplateAnnotation]; ok {
			logger.V(logs.LogDebug).Info(fmt.Sprintf("referencedObject %s %s/%s is a template",
				referencedObject.GetObjectKind().GroupVersionKind().Kind, referencedObject.GetNamespace(), referencedObject.GetName()))
			return true
		}
	}

	return false
}

func instantiateWithLua(referencedObject client.Object, logger logr.Logger) bool {
	annotations := referencedObject.GetAnnotations()
	if annotations != nil {
		if _, ok := annotations[libsveltosv1beta1.PolicyLuaAnnotation]; ok {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("referencedObject %s %s/%s contains a lua script",
				referencedObject.GetObjectKind().GroupVersionKind().Kind, referencedObject.GetNamespace(), referencedObject.GetName()))
			return true
		}
	}

	return false
}

func getSubresources(referencedObject client.Object) []string {
	annotations := referencedObject.GetAnnotations()
	if annotations != nil {
		value, exists := annotations[subresourcesAnnotation]
		if exists {
			subresources := strings.Split(value, ",")
			return subresources
		}
	}
	return nil
}

// return a slice of ResourceReports. Only Resource is set within each report
func prepareReports(resources []*unstructured.Unstructured) []libsveltosv1beta1.ResourceReport {
	reports := make([]libsveltosv1beta1.ResourceReport, len(resources))

	for i := range reports {
		reports[i] = libsveltosv1beta1.ResourceReport{
			Resource: libsveltosv1beta1.Resource{
				Name:      resources[i].GetName(),
				Namespace: resources[i].GetNamespace(),
				Kind:      resources[i].GetKind(),
				Group:     resources[i].GroupVersionKind().Group,
				Version:   resources[i].GroupVersionKind().Version,
			},
		}
	}

	return reports
}

// deployContent deploys policies contained in a ConfigMap/Secret.
// data might have one or more keys. Each key might contain a single policy
// or multiple policies separated by '---'
// Returns an error if one occurred. Otherwise it returns a slice containing the name of
// the policies deployed in the form of kind.group:namespace:name for namespaced policies
// and kind.group::name for cluster wide policies.
func deployContent(ctx context.Context, deployingToMgmtCluster bool, destConfig *rest.Config, destClient client.Client,
	referencedObject client.Object, data map[string]string, referenceTier int32, skipNamespaceCreation, force bool,
	dCtx *deploymentContext, logger logr.Logger) (reports []libsveltosv1beta1.ResourceReport, err error) {

	subresources := getSubresources(referencedObject)
	instantiateTemplate := instantiateTemplate(referencedObject, logger)
	instantiateLua := instantiateWithLua(referencedObject, logger)
	resources, err := collectContent(ctx, dCtx.clusterSummary, dCtx.mgmtResources, dCtx.clusterObjects,
		data, instantiateTemplate, instantiateLua, logger)
	if err != nil {
		return nil, err
	}

	resources, err = applyPatches(ctx, dCtx.clusterSummary, resources, dCtx.mgmtResources, logger)
	if err != nil {
		return nil, err
	}

	resources = partitionCRDsFirst(resources)

	ref := &corev1.ObjectReference{
		Kind:      referencedObject.GetObjectKind().GroupVersionKind().Kind,
		Namespace: referencedObject.GetNamespace(),
		Name:      referencedObject.GetName(),
	}

	// Only for SveltosCluster in pull mode and when the content must be deployed in the managed cluster
	// If deployingToMgmtCluster is true, we are deploying to the management cluster so proceed with deployUnstructured
	if destConfig == nil && !deployingToMgmtCluster {
		bundleResources := make(map[string][]unstructured.Unstructured)
		key := fmt.Sprintf("%s-%s-%s", ref.Kind, ref.Namespace, ref.Name)
		bundleResources[key] = convertPointerSliceToValueSlice(resources)

		// In pull mode we return reports with action Create. Those will only be used to update deployed GVK.
		// sveltos-applier will take care of sending proper reports

		setters := prepareBundleSettersWithResourceInfo(ref.Kind, ref.Namespace, ref.Name, referenceTier,
			skipNamespaceCreation, force)

		return prepareReports(resources),
			pullmode.StageResourcesForDeployment(ctx, getManagementClusterClient(),
				dCtx.clusterSummary.Spec.ClusterNamespace, dCtx.clusterSummary.Spec.ClusterName,
				configv1beta1.ClusterSummaryKind, dCtx.clusterSummary.Name, string(libsveltosv1beta1.FeatureResources),
				bundleResources, false, logger, setters...)
	}

	return deployUnstructured(ctx, deployingToMgmtCluster, destConfig, destClient, resources, ref, referenceTier,
		skipNamespaceCreation, force, libsveltosv1beta1.FeatureResources, dCtx.clusterSummary, subresources, logger)
}

// adjustNamespace fixes namespace.
// - sets namespace to "default" for namespaced resource with unset namespace
// - unsets namespace for cluster-wide resources with namespace set
func adjustNamespace(ctx context.Context, policy *unstructured.Unstructured,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	deployingToMgmtCluster bool, logger logr.Logger) error {

	isResourceNamespaced, err := isNamespaced(ctx, policy, clusterNamespace, clusterName, clusterType,
		deployingToMgmtCluster, logger)
	if err != nil {
		return err
	}

	if isResourceNamespaced {
		if policy.GetNamespace() == "" {
			policy.SetNamespace("default")
		}
	} else {
		if policy.GetNamespace() != "" {
			policy.SetNamespace("")
		}
	}

	return nil
}

// isResourceNamespaceValid validates the resource namespace.
// A Profile, when deploying resources locally, i.e, to the management cluster, can
// only deploy resources in the same namespace
func isResourceNamespaceValid(profile client.Object, policy *unstructured.Unstructured,
	deployingToMgmtCluster bool) bool {

	if profile.GetObjectKind().GroupVersionKind().Kind == configv1beta1.ProfileKind {
		if deployingToMgmtCluster && policy.GetNamespace() != profile.GetNamespace() {
			return false
		}
	}

	return true
}

// internalManagedKinds are resource kinds addon-controller itself creates and relies on for its
// own bookkeeping (ClusterSummary, ClusterConfiguration, ClusterReport) or that drive the
// pull-mode agent (ConfigurationGroup, ConfigurationBundle). Letting a Profile deploy one of
// these into the management cluster would let a tenant forge, for instance, a ClusterSummary
// whose templateResourceRefs/policyRefs/etc are read with the controller's own rights, regardless
// of which namespace those references point to.
var (
	internalManagedKinds = map[schema.GroupKind]bool{
		{Group: configv1beta1.GroupVersion.Group, Kind: configv1beta1.ClusterSummaryKind}:              true,
		{Group: configv1beta1.GroupVersion.Group, Kind: configv1beta1.ClusterConfigurationKind}:        true,
		{Group: configv1beta1.GroupVersion.Group, Kind: configv1beta1.ClusterReportKind}:               true,
		{Group: libsveltosv1beta1.GroupVersion.Group, Kind: libsveltosv1beta1.ConfigurationGroupKind}:  true,
		{Group: libsveltosv1beta1.GroupVersion.Group, Kind: libsveltosv1beta1.ConfigurationBundleKind}: true,
	}
)

// isResourceKindAllowedForLocalProfileDeploy reports whether policy's kind may be deployed to the
// management cluster by a Profile. ClusterProfile is admin-level and is not restricted here.
func isResourceKindAllowedForLocalProfileDeploy(profile client.Object, policy *unstructured.Unstructured,
	deployingToMgmtCluster bool) bool {

	if !deployingToMgmtCluster {
		return true
	}

	if profile.GetObjectKind().GroupVersionKind().Kind != configv1beta1.ProfileKind {
		return true
	}

	return !internalManagedKinds[policy.GroupVersionKind().GroupKind()]
}

func applyPatches(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	referencedUnstructured []*unstructured.Unstructured, mgmtResources map[string]*unstructured.Unstructured,
	logger logr.Logger) ([]*unstructured.Unstructured, error) {

	patches, err := instantiatedPatches(ctx, clusterSummary, "patch", mgmtResources, logger)
	if err != nil {
		return nil, err
	}

	if len(patches) > 0 {
		p := &patcher.CustomPatchPostRenderer{Patches: patches}
		referencedUnstructured, err = p.RunUnstructured(referencedUnstructured)
		if err != nil {
			return nil, err
		}
	}

	return referencedUnstructured, nil
}

// partitionCRDsFirst stably reorders resources so every CustomResourceDefinition comes before
// any other resource, preserving relative order within each group.
//
// A manifest can list a custom resource before the CRD that defines it (e.g. NVIDIA's GPU
// Operator chart lists ClusterPolicy before its CRD). Deploying such a manifest in list order
// then fails on the custom resource, whose type the API server does not know yet. Without
// ContinueOnError that failure aborts the whole deployment before the CRD, appearing later in
// the list, is ever applied, so every retry replays the same order and fails the same way
// forever. Applying CRDs first breaks that stall: the CRD gets applied and persists, and the
// custom resource succeeds on this pass or, at worst, the next reconcile once the CRD is
// established.
func partitionCRDsFirst(resources []*unstructured.Unstructured) []*unstructured.Unstructured {
	crds := make([]*unstructured.Unstructured, 0, len(resources))
	others := make([]*unstructured.Unstructured, 0, len(resources))

	for i := range resources {
		if isCustomResourceDefinition(resources[i]) {
			crds = append(crds, resources[i])
		} else {
			others = append(others, resources[i])
		}
	}

	return append(crds, others...)
}

func isCustomResourceDefinition(resource *unstructured.Unstructured) bool {
	return resource.GetAPIVersion() == apiextensionsv1.SchemeGroupVersion.String() &&
		resource.GetKind() == customResourceDefinitionKind
}

// addStaleResourceScopingAnnotations annotates policy with the information stale-resource
// cleanup needs to scope its scan to resources deployed for this managed cluster with this
// deploymentType, rather than to everything present in the cluster.
//
// Just setting (Cluster)Profile as OwnerReference is not enough: a SveltosCluster can be
// self-managed (its remote client/config resolve back to the management cluster), in which
// case the "clean the management cluster" and "clean the remote cluster" passes end up
// scanning the same physical cluster. Without these annotations, each pass would consider the
// other's just-deployed resources stale, since neither pass's desired-state set includes what
// the other pass deployed.
func addStaleResourceScopingAnnotations(policy *unstructured.Unstructured, deployingToMgmtCluster bool,
	clusterSummary *configv1beta1.ClusterSummary) {

	deployer.AddAnnotation(policy, clusterAnnotation, getClusterAnnotationValue(clusterSummary))

	deploymentTypeValue := string(configv1beta1.DeploymentTypeRemote)
	if deployingToMgmtCluster {
		deploymentTypeValue = string(configv1beta1.DeploymentTypeLocal)
	}
	deployer.AddAnnotation(policy, deploymentTypeAnnotation, deploymentTypeValue)
}

// getClusterScopingAnnotation returns the annotation key and value a resource must be compared with
// to know whether it was deployed for the managed cluster clusterSummary deploys to. The key is empty
// when the resource must not be skipped because of the managed cluster it was deployed for.
// Resources deployed by an older version only have clusterSummaryAnnotation. The cluster annotation is
// preferred as soon as the resource has it.
func getClusterScopingAnnotation(resource *unstructured.Unstructured, isMgmtCluster bool,
	clusterSummary *configv1beta1.ClusterSummary) (key, value string) {

	annotations := resource.GetAnnotations()
	if _, ok := annotations[clusterAnnotation]; ok {
		return clusterAnnotation, getClusterAnnotationValue(clusterSummary)
	}

	if _, ok := annotations[clusterSummaryAnnotation]; ok || isMgmtCluster {
		return clusterSummaryAnnotation, getClusterSummaryAnnotationValue(clusterSummary)
	}

	return "", ""
}

// deployUnstructured deploys referencedUnstructured objects.
// Returns an error if one occurred. Otherwise it returns a slice containing the name of
// the policies deployed in the form of kind.group:namespace:name for namespaced policies
// and kind.group::name for cluster wide policies.
func deployUnstructured(ctx context.Context, deployingToMgmtCluster bool, destConfig *rest.Config,
	destClient client.Client, referencedUnstructured []*unstructured.Unstructured, referencedObject *corev1.ObjectReference,
	referenceTier int32, skipNamespaceCreation, forceRecreate bool, featureID libsveltosv1beta1.FeatureID,
	clusterSummary *configv1beta1.ClusterSummary, subresources []string, logger logr.Logger,
) (reports []libsveltosv1beta1.ResourceReport, err error) {

	ctx, span := sveltosotel.StartSpan(ctx, "resources.deploy_unstructured",
		attribute.Int("sveltos.resource_count", len(referencedUnstructured)),
		attribute.String("sveltos.feature", string(featureID)),
		attribute.Bool("sveltos.mgmt_cluster", deployingToMgmtCluster))
	defer func() { sveltosotel.EndSpan(span, err) }()

	return deployUnstructuredPolicies(ctx, deployingToMgmtCluster, destConfig, destClient,
		referencedUnstructured, referencedObject, referenceTier, skipNamespaceCreation,
		forceRecreate, featureID, clusterSummary, subresources, logger)
}

//nolint:funlen // requires a lot of arguments because kustomize and plain resources are using this function
func deployUnstructuredPolicies(ctx context.Context, deployingToMgmtCluster bool, destConfig *rest.Config,
	destClient client.Client, referencedUnstructured []*unstructured.Unstructured, referencedObject *corev1.ObjectReference,
	referenceTier int32, skipNamespaceCreation, forceRecreate bool, featureID libsveltosv1beta1.FeatureID,
	clusterSummary *configv1beta1.ClusterSummary, subresources []string, logger logr.Logger,
) (reports []libsveltosv1beta1.ResourceReport, err error) {

	profile, profileTier, err := configv1beta1.GetProfileOwnerAndTier(ctx, getManagementClusterClient(), clusterSummary)
	if err != nil {
		return nil, err
	}

	conflictErrorMsg := ""
	errorMsg := ""
	reports = make([]libsveltosv1beta1.ResourceReport, 0)

	for i := range referencedUnstructured {
		policy := referencedUnstructured[i]

		errorPrefix := fmt.Sprintf("deploying resource %s %s/%s (deploy to management cluster: %v) failed",
			policy.GetKind(), policy.GetNamespace(), policy.GetName(), deployingToMgmtCluster)

		err := adjustNamespace(ctx, policy, clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			clusterSummary.Spec.ClusterType, deployingToMgmtCluster, logger)
		if err != nil {
			if clusterSummary.Spec.ClusterProfileSpec.ContinueOnError {
				errorMsg += fmt.Sprintf("%v", err)
				continue
			}
			return nil, fmt.Errorf("%s: %w", errorPrefix, err)
		}

		if !isResourceNamespaceValid(profile, policy, deployingToMgmtCluster) {
			msg := "profile can only deploy resource in same namespace in the management cluster"
			return nil, &configv1beta1.NonRetriableError{Message: msg}
		}

		if !isResourceKindAllowedForLocalProfileDeploy(profile, policy, deployingToMgmtCluster) {
			msg := fmt.Sprintf("profile cannot deploy resource kind %s to the management cluster", policy.GetKind())
			return nil, &configv1beta1.NonRetriableError{Message: msg}
		}

		logger.V(logs.LogDebug).Info(fmt.Sprintf("deploying resource %s %s/%s (deploy to management cluster: %v)",
			policy.GetKind(), policy.GetNamespace(), policy.GetName(), deployingToMgmtCluster))

		resource, policyHash := deployer.GetResource(policy, deployer.HasIgnoreConfigurationDriftAnnotation(policy),
			referencedObject, profile, profileTier, referenceTier, string(featureID), logger)

		dr, err := getDynamicResourceInterface(ctx, deployingToMgmtCluster, destConfig, clusterSummary,
			policy.GroupVersionKind(), policy.GetNamespace(), logger)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", errorPrefix, err)
		}

		var resourceInfo *deployer.ResourceInfo
		var requeue bool
		resourceInfo, requeue, err = deployer.CanDeployResource(
			ctx,
			dr,
			policy,
			referencedObject,
			profile,
			profileTier,
			referenceTier,
			clusterSummary.Spec.ClusterProfileSpec.TransitionFrom,
			logger,
		)
		if err != nil {
			var conflictErr *deployer.ConflictError
			ok := errors.As(err, &conflictErr)
			if ok {
				conflictResourceReport := deployer.GenerateConflictResourceReport(ctx, dr, resource)
				if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
					reports = append(reports, *conflictResourceReport)
					continue
				} else {
					conflictErrorMsg += conflictResourceReport.Message
					if clusterSummary.Spec.ClusterProfileSpec.ContinueOnConflict {
						continue
					}
					return reports, deployer.NewConflictError(conflictErrorMsg)
				}
			}
			return reports, fmt.Errorf("%s: %w", errorPrefix, err)
		}

		deployer.AddMetadata(policy, resourceInfo.GetResourceVersion(), profile,
			clusterSummary.Spec.ClusterProfileSpec.ExtraLabels, clusterSummary.Spec.ClusterProfileSpec.ExtraAnnotations)

		addStaleResourceScopingAnnotations(policy, deployingToMgmtCluster, clusterSummary)

		if requeue {
			if clusterSummary.Spec.ClusterProfileSpec.SyncMode != configv1beta1.SyncModeDryRun {
				// No action required. Even though ClusterProfile has higher priority, it is in DryRun
				// mode. So what's already deployed stays as it is.
				err = requeueAllOldOwners(ctx, resourceInfo, featureID, clusterSummary, logger)
				if err != nil {
					return reports, fmt.Errorf("%s: %w", errorPrefix, err)
				}
			}
		}

		updatedPolicy, err := updateResourceCreatingNamespace(ctx, destClient, dr, clusterSummary, forceRecreate,
			skipNamespaceCreation, policy, subresources, logger)
		if updatedPolicy != nil {
			resource.LastAppliedTime = &metav1.Time{Time: time.Now()}
			reports = append(reports, *deployer.GenerateResourceReport(policyHash, resourceInfo, updatedPolicy, resource))
		}

		if err != nil {
			logger.Error(err, fmt.Sprintf("failed to deploy resource %s %s/%s",
				policy.GetKind(), policy.GetNamespace(), policy.GetName()))
			reports = recordResourceApplyError(reports, clusterSummary.Spec.ClusterProfileSpec.SyncMode, resource, err)
			if clusterSummary.Spec.ClusterProfileSpec.ContinueOnError {
				errorMsg += fmt.Sprintf("%s: %v", errorPrefix, err)
				continue
			}
			return reports, fmt.Errorf("%s: %w", errorPrefix, err)
		}
	}

	return reports, deployer.HandleDeployUnstructuredErrors(conflictErrorMsg, errorMsg,
		clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun)
}

// updateResourceCreatingNamespace applies policy. The namespace of policy is not looked at beforehand:
// when the API server reports it does not exist, the namespace is created and policy is applied once more.
// This way, when the namespace exists, which is the common case, no request is spent on it.
// The namespace is never created in DryRun mode or when skipNamespaceCreation is set: the error is returned.
func updateResourceCreatingNamespace(ctx context.Context, destClient client.Client, dr dynamic.ResourceInterface,
	clusterSummary *configv1beta1.ClusterSummary, forceRecreate, skipNamespaceCreation bool,
	policy *unstructured.Unstructured, subresources []string, logger logr.Logger,
) (*unstructured.Unstructured, error) {

	isDryRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun

	update := func() (*unstructured.Unstructured, error) {
		return deployer.UpdateResource(
			ctx,
			dr,
			clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection,
			isDryRun,
			forceRecreate,
			clusterSummary.Spec.ClusterProfileSpec.DriftExclusions,
			policy,
			subresources,
			logger,
		)
	}

	updatedPolicy, err := update()
	if err == nil || skipNamespaceCreation || isDryRun || !isNamespaceNotFound(err, policy.GetNamespace()) {
		return updatedPolicy, err
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("namespace %s does not exist. Creating it", policy.GetNamespace()))
	if err := createNamespace(ctx, destClient, policy.GetNamespace()); err != nil {
		return nil, err
	}

	return update()
}

// isNamespaceNotFound returns true if err says namespace does not exist.
// A NotFound error alone is not enough: it is also what the API server returns when the object itself
// does not exist. The kind of resource the error is about tells them apart.
// A namespace which is being terminated is a different error (Forbidden), and it is not matched here.
func isNamespaceNotFound(err error, namespace string) bool {
	if namespace == "" || !apierrors.IsNotFound(err) {
		return false
	}

	var apiStatus apierrors.APIStatus
	if !errors.As(err, &apiStatus) {
		return false
	}

	details := apiStatus.Status().Details
	return details != nil && details.Kind == "namespaces" && details.Name == namespace
}

// createNamespace creates the namespace. It is not an error if the namespace was created in the meantime,
// for instance by another worker deploying to the same cluster.
func createNamespace(ctx context.Context, destClient client.Client, namespace string) error {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: namespace,
		},
	}

	err := destClient.Create(ctx, ns)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create namespace %s: %w", namespace, err)
	}

	return nil
}

// recordResourceApplyError appends a ResourceReport documenting a resource's apply failure when in DryRun
// mode, so the failure surfaces in ClusterReport instead of the resource silently missing from it.
func recordResourceApplyError(reports []libsveltosv1beta1.ResourceReport, syncMode configv1beta1.SyncMode,
	resource *libsveltosv1beta1.Resource, err error) []libsveltosv1beta1.ResourceReport {

	if syncMode != configv1beta1.SyncModeDryRun {
		return reports
	}
	return append(reports, *deployer.GenerateErrorResourceReport(resource, err))
}

// requeueAllOldOwners gets the list of all ClusterProfile/Profile instances currently owning the resource in the
// managed cluster (profiles). For each one, it finds the corresponding ClusterSummary and via requeueOldOwner reset
// the Status so a new reconciliation happens.
func requeueAllOldOwners(ctx context.Context, resourceInfo *deployer.ResourceInfo,
	featureID libsveltosv1beta1.FeatureID, clusterSummary *configv1beta1.ClusterSummary, logger logr.Logger) error {

	c := getManagementClusterClient()

	profileOwners := resourceInfo.GetOwnerReferences()

	annotations := resourceInfo.CurrentResource.GetAnnotations()

	// Since release v0.52.1 we replaced OwnerReference with annotations
	if annotations != nil && annotations[deployer.OwnerName] != "" {
		profileOwners = append(profileOwners, corev1.ObjectReference{
			Name: annotations[deployer.OwnerName],
			Kind: annotations[deployer.OwnerKind],
		})
	}

	// Since release v0.30.0 only one profile instance can deploy a resource in a managed
	// cluster. Before that though multiple instances could have deployed same resource
	// provided all those instances were referencing same ConfigMap/Secret.
	// Here we walk over ownerReferences just for backward compatibility
	for i := range profileOwners {
		var err error
		var profileKind string
		var profileName types.NamespacedName
		switch profileOwners[i].Kind {
		case configv1beta1.ClusterProfileKind:
			profileKind = configv1beta1.ClusterProfileKind
			profileName = types.NamespacedName{Name: profileOwners[i].Name}
		case configv1beta1.ProfileKind:
			profileKind = configv1beta1.ProfileKind
			profileName = types.NamespacedName{Name: profileOwners[i].Name}
		default:
			continue
		}

		if err != nil {
			return err
		}

		// Get ClusterSummary that deployed the resource.
		var ownerClusterSummary *configv1beta1.ClusterSummary
		ownerClusterSummary, err = clusterops.GetClusterSummary(ctx, c, profileKind, profileName.Name,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}

		err = requeueClusterSummary(ctx, c, featureID, ownerClusterSummary, logger)
		if err != nil {
			return err
		}
	}

	return nil
}

// collectContent collect policies contained in a ConfigMap/Secret.
// ConfigMap/Secret Data might have one or more keys. Each key might contain a single policy
// or multiple policies separated by '---'
// Returns an error if one occurred. Otherwise it returns a slice of *unstructured.Unstructured.
func collectContent(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, clusterObjects *currentClusterObjects,
	data map[string]string, instantiateTemplate, instantiateLua bool, logger logr.Logger,
) ([]*unstructured.Unstructured, error) {

	policies := make([]*unstructured.Unstructured, 0, len(data))

	for k := range data {
		section := data[k]

		if instantiateTemplate {
			instance, err := instantiateTemplateValues(ctx, getManagementClusterConfig(), getManagementClusterClient(),
				clusterSummary, clusterSummary.GetName(), section, clusterObjects, mgmtResources, logger)
			if err != nil {
				errorMsg := fmt.Sprintf("failed to instantiate policy from Data %.100s", section)
				logger.Error(err, errorMsg)
				return nil, fmt.Errorf("%s: %w", errorMsg, err)
			}

			section = instance
		} else if instantiateLua {
			instance, err := instantiateWithLuaScript(ctx, getManagementClusterConfig(), getManagementClusterClient(),
				clusterSummary.Spec.ClusterType, clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
				section, mgmtResources, logger)
			if err != nil {
				errorMsg := fmt.Sprintf("failed to instantiate policy from Data %.100s", section)
				logger.Error(err, errorMsg)
				return nil, fmt.Errorf("%s: %w", errorMsg, err)
			}
			logger.V(logs.LogInfo).Info(fmt.Sprintf("lua output %q", instance))
			section = instance
		}

		elements, err := deployer.CustomSplit(section)
		if err != nil {
			errorMsg := fmt.Sprintf("failed to split Data %.100s", section)
			logger.Error(err, errorMsg)
			return nil, fmt.Errorf("%s: %w", errorMsg, err)
		}

		for i := range elements {
			section := elements[i]
			// Section can contain multiple resources separated by ---
			policy, err := deployer.GetUnstructured([]byte(section), logger)
			if err != nil {
				errorMsg := fmt.Sprintf("failed to get policy from Data %.100s", section)
				logger.Error(err, errorMsg)
				return nil, fmt.Errorf("%s: %w", errorMsg, err)
			}

			if policy == nil {
				continue
			}

			policies = append(policies, policy...)
		}
	}

	return policies, nil
}

// getClusterSummaryAdmin returns the name of the admin that created the ClusterProfile
// instance owing this ClusterProfile instance
func getClusterSummaryAdmin(clusterSummary *configv1beta1.ClusterSummary) (namespace, name string) {
	if clusterSummary.Labels == nil {
		return "", ""
	}

	namespace = clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel]
	name = clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNameLabel]
	return
}

// appendAdminSetters appends to setters the ones identifying the ServiceAccount sveltos-applier impersonates when
// applying resources on behalf of a tenant admin. Nothing is appended for a platform admin.
func appendAdminSetters(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	setters []pullmode.Option) ([]pullmode.Option, error) {

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	if adminName == "" {
		return setters, nil
	}

	setters = append(setters, pullmode.WithServiceAccount(adminNamespace, adminName))

	managedClusterNamespace, err := getManagedClusterServiceAccountNamespace(ctx, clusterSummary,
		adminNamespace, adminName)
	if err != nil {
		return nil, err
	}
	if managedClusterNamespace != "" {
		setters = append(setters, pullmode.WithManagedClusterServiceAccountNamespace(managedClusterNamespace))
	}

	return setters, nil
}

// getManagedClusterServiceAccountNamespace returns the namespace, in the managed cluster, of the ServiceAccount
// representing the admin (a ServiceAccount in the management cluster) of the ClusterSummary. sveltos-applier
// impersonates that ServiceAccount.
// The namespace is the one chosen by the RoleRequest granting the admin permissions in the cluster. An empty
// string is returned when there is none: the Sveltos namespace, which sveltos-applier knows, is then used.
func getManagedClusterServiceAccountNamespace(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	adminNamespace, adminName string) (string, error) {

	clusterRef := getClusterSummaryClusterRef(clusterSummary)
	namespace, err := roles.GetServiceAccountNamespaceInManagedCluster(ctx, getManagementClusterClient(),
		&clusterRef, adminNamespace, adminName, "")
	if err != nil {
		if meta.IsNoMatchError(err) {
			// RoleRequest CRD is not installed: no RoleRequest, so no custom namespace
			return "", nil
		}
		return "", fmt.Errorf("failed to get the ServiceAccount namespace in the managed cluster: %w", err)
	}

	return namespace, nil
}

// validateClusterSummaryAdmin verifies the tenant identity carried by the ClusterSummary labels.
// A ClusterSummary with none of the labels is a platform admin one: nothing is impersonated.
// As soon as one of the labels is present, both must be set to a non empty value. An empty
// value must never be read as "no tenant": getClusterSummaryAdmin would return an empty name
// and every caller would then use the addon-controller own permissions instead of the ones
// of the tenant ServiceAccount.
// A Profile is namespaced: the ServiceAccount must be in the namespace of the Profile (which is
// the namespace of its ClusterSummaries), otherwise a tenant of a namespace could act as the
// ServiceAccount of another one.
// The error returned is a NonRetriableError.
func validateClusterSummaryAdmin(clusterSummary *configv1beta1.ClusterSummary) error {
	namespace, namespaceIsSet := clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNamespaceLabel]
	name, nameIsSet := clusterSummary.Labels[libsveltosv1beta1.ServiceAccountNameLabel]

	if !namespaceIsSet && !nameIsSet {
		return nil
	}

	if namespace == "" || name == "" {
		// Nothing changes until the labels on the ClusterProfile/Profile are fixed: not worth retrying
		return &configv1beta1.NonRetriableError{
			Message: fmt.Sprintf("labels %s and %s must both be set to a non empty value. "+
				"Got %q and %q. Remove both labels or set both. Nothing is deployed or removed until fixed",
				libsveltosv1beta1.ServiceAccountNamespaceLabel, libsveltosv1beta1.ServiceAccountNameLabel,
				namespace, name),
		}
	}

	return validateProfileServiceAccountNamespace(clusterSummary, namespace, name)
}

// validateProfileServiceAccountNamespace returns a NonRetriableError if clusterSummary is owned
// by a Profile and the ServiceAccount is not in the Profile namespace.
func validateProfileServiceAccountNamespace(clusterSummary *configv1beta1.ClusterSummary,
	serviceAccountNamespace, serviceAccountName string) error {

	owner, err := configv1beta1.GetProfileOwnerReference(clusterSummary)
	if err != nil || owner.Kind != configv1beta1.ProfileKind {
		return nil
	}

	if serviceAccountNamespace != clusterSummary.Namespace {
		return &configv1beta1.NonRetriableError{
			Message: fmt.Sprintf("Profile %s/%s must reference a ServiceAccount in its own namespace. "+
				"Label %s is %q, ServiceAccount is %s/%s. Set it to %q. "+
				"Nothing is deployed or removed until fixed",
				clusterSummary.Namespace, owner.Name, libsveltosv1beta1.ServiceAccountNamespaceLabel,
				serviceAccountNamespace, serviceAccountNamespace, serviceAccountName, clusterSummary.Namespace),
		}
	}

	return nil
}

// getClusterSummaryAndClusterClient gets ClusterSummary and the client to access the associated
// CAPI/Sveltos Cluster.
// Returns an err if ClusterSummary or associated CAPI Cluster are marked for deletion, or if an
// error occurs while getting resources.
func getClusterSummaryAndClusterClient(ctx context.Context, clusterNamespace, clusterSummaryName string,
	c client.Client, logger logr.Logger) (*configv1beta1.ClusterSummary, client.Client, error) {

	clusterSummary, err := getClusterSummaryToDeploy(ctx, clusterNamespace, clusterSummaryName, c, logger)
	if err != nil {
		return nil, nil, err
	}

	clusterClient, err := getClusterClient(ctx, clusterSummary, logger)
	if err != nil {
		return nil, nil, err
	}

	return clusterSummary, clusterClient, nil
}

// getClusterSummaryToDeploy gets ClusterSummary.
// Returns an err if ClusterSummary or associated CAPI Cluster are marked for deletion, or if an
// error occurs while getting resources.
func getClusterSummaryToDeploy(ctx context.Context, clusterNamespace, clusterSummaryName string,
	c client.Client, logger logr.Logger) (*configv1beta1.ClusterSummary, error) {

	// Get ClusterSummary that requested this
	clusterSummary := &configv1beta1.ClusterSummary{}
	if err := c.Get(ctx,
		types.NamespacedName{Namespace: clusterNamespace, Name: clusterSummaryName}, clusterSummary); err != nil {
		return nil, err
	}

	if !clusterSummary.DeletionTimestamp.IsZero() {
		logger.V(logs.LogInfo).Info("ClusterSummary is marked for deletion. Nothing to do.")
		// if clusterSummary is marked for deletion, there is nothing to deploy
		return nil, fmt.Errorf("clustersummary is marked for deletion")
	}

	// Get Cluster
	cluster, err := clusterproxy.GetCluster(ctx, c, clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType)
	if err != nil {
		return nil, err
	}

	if !cluster.GetDeletionTimestamp().IsZero() {
		logger.V(logs.LogInfo).Info("cluster is marked for deletion. Nothing to do.")
		// if cluster is marked for deletion, there is nothing to deploy
		return nil, fmt.Errorf("cluster is marked for deletion")
	}

	return clusterSummary, nil
}

// getClusterClient returns the client to access the CAPI/Sveltos Cluster, with the permissions
// of the tenant admin if the ClusterSummary was created by one.
func getClusterClient(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) (client.Client, error) {

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	// Kubeconfig Secret read: must bypass any Secret-cache scoping, so use the
	// direct client rather than the one used to get the ClusterSummary.
	return clustercache.GetManager().GetKubernetesClient(ctx, getManagementClusterClient(), clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, adminNamespace, adminName, clusterSummary.Spec.ClusterType, logger)
}

// needsRemoteAccess returns true if deploying featureID for clusterSummary requires access to the
// managed cluster: something is deployed there, or checks run against it.
// PolicyRefs and KustomizationRefs can be deployed in the management cluster (DeploymentTypeLocal).
// Helm charts are always deployed in the managed cluster.
func needsRemoteAccess(clusterSummary *configv1beta1.ClusterSummary, featureID libsveltosv1beta1.FeatureID) bool {
	spec := &clusterSummary.Spec.ClusterProfileSpec

	// Both kind of checks are run against the managed cluster
	if len(spec.PreDeployChecks) > 0 || len(spec.ValidateHealths) > 0 {
		return true
	}

	switch featureID {
	case libsveltosv1beta1.FeatureResources:
		for i := range spec.PolicyRefs {
			if spec.PolicyRefs[i].DeploymentType != configv1beta1.DeploymentTypeLocal {
				return true
			}
		}
		return false
	case libsveltosv1beta1.FeatureKustomize:
		for i := range spec.KustomizationRefs {
			if spec.KustomizationRefs[i].DeploymentType != configv1beta1.DeploymentTypeLocal {
				return true
			}
		}
		return false
	case libsveltosv1beta1.FeatureHelm:
		return true
	default:
		return true
	}
}

// skipRemoteAccessToUndeployHelm returns true if the ClusterSummary was created by a tenant (ServiceAccount
// labels are set) and there is no helm release to undeploy from the managed cluster. A tenant that never
// deployed a helm chart must not need access to the managed cluster to have its ClusterSummary removed.
// There is something to undeploy if:
//   - helm charts are still referenced (they are uninstalled); or
//   - the ClusterSummary is the manager of a release registered with the chart manager. This is how
//     releases that are not referenced anymore (chart removed from the spec after being deployed) are found
//     and uninstalled (see getStaleReleases); or
//   - the status still lists helm releases (the chart manager registrations are rebuilt from it on restart).
func skipRemoteAccessToUndeployHelm(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary) (bool, error) {

	_, adminName := getClusterSummaryAdmin(clusterSummary)
	if adminName == "" {
		return false, nil
	}

	if len(clusterSummary.Spec.ClusterProfileSpec.HelmCharts) > 0 ||
		len(clusterSummary.Status.HelmReleaseSummaries) > 0 {

		return false, nil
	}

	chartManager, err := chartmanager.GetChartManagerInstance(ctx, c)
	if err != nil {
		return false, err
	}

	return len(chartManager.GetManagedHelmReleases(clusterSummary)) == 0, nil
}

// skipRemoteAccess returns true if the ClusterSummary was created by a tenant (ServiceAccount labels
// are set) and deploying featureID does not require access to the managed cluster.
// A tenant is granted access to a managed cluster only by a RoleRequest: a tenant who deploys only in the
// management cluster must not need it. Anything else (including a ClusterSummary created by a platform
// admin) is unchanged and fails if the managed cluster cannot be accessed.
func skipRemoteAccess(clusterSummary *configv1beta1.ClusterSummary, featureID libsveltosv1beta1.FeatureID) bool {
	_, adminName := getClusterSummaryAdmin(clusterSummary)
	if adminName == "" {
		return false
	}

	return !needsRemoteAccess(clusterSummary, featureID)
}

func appendPathAnnotations(object client.Object, path string) {
	if object == nil {
		return
	}
	annotations := object.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[pathAnnotation] = path
	// Path is needed when we need to collect resources.
	object.SetAnnotations(annotations)
}

// setCommonReferencedObjectFields copies the options shared by every PolicyRef kind
// (Tier, Optional, SkipNamespaceCreation, Force) from reference onto object.
func setCommonReferencedObjectFields(object *referencedObject, reference *configv1beta1.PolicyRef) {
	object.Tier = reference.Tier
	object.Optional = reference.Optional
	object.SkipNamespaceCreation = reference.SkipNamespaceCreation
	object.Force = reference.Force
}

// collectReferencedObjects collects all referenced configMaps/secrets in control cluster
// local contains all configMaps/Secrets whose content need to be deployed locally (in the management cluster)
// remote contains all configMap/Secrets whose content need to be deployed remotely (in the managed cluster)
func collectReferencedObjects(references []configv1beta1.PolicyRef) (local, remote []referencedObject) {
	local = make([]referencedObject, 0, len(references))
	remote = make([]referencedObject, 0, len(references))
	for i := range references {
		var object referencedObject
		reference := &references[i]

		if reference.RemoteURL != nil {
			object.ObjectReference = corev1.ObjectReference{
				Kind: urlSourceKind,
				Name: reference.RemoteURL.URL,
			}
			object.URL = reference.RemoteURL.URL
			object.IsTemplate = reference.RemoteURL.Template
			object.SecretRef = reference.RemoteURL.SecretRef
			object.InsecureSkipTLSVerify = reference.RemoteURL.InsecureSkipTLSVerify
			object.PlainHTTP = reference.RemoteURL.PlainHTTP
			setCommonReferencedObjectFields(&object, reference)

			if reference.DeploymentType == configv1beta1.DeploymentTypeLocal {
				local = append(local, object)
			} else {
				remote = append(remote, object)
			}
			continue
		}

		switch reference.Kind {
		case string(libsveltosv1beta1.ConfigMapReferencedResourceKind):
			object.ObjectReference = corev1.ObjectReference{
				APIVersion: coreAPIVersion,
				Kind:       string(libsveltosv1beta1.ConfigMapReferencedResourceKind),
				Namespace:  reference.Namespace,
				Name:       reference.Name,
			}
			setCommonReferencedObjectFields(&object, reference)
		case string(libsveltosv1beta1.SecretReferencedResourceKind):
			object.ObjectReference = corev1.ObjectReference{
				APIVersion: coreAPIVersion,
				Kind:       string(libsveltosv1beta1.SecretReferencedResourceKind),
				Namespace:  reference.Namespace,
				Name:       reference.Name,
			}
			setCommonReferencedObjectFields(&object, reference)
		case sourcev1.GitRepositoryKind:
			object.ObjectReference = corev1.ObjectReference{
				APIVersion: sourcev1.GroupVersion.String(),
				Kind:       sourcev1.GitRepositoryKind,
				Namespace:  reference.Namespace,
				Name:       reference.Name,
			}
			setCommonReferencedObjectFields(&object, reference)
			object.Path = reference.Path
		case sourcev1.OCIRepositoryKind:
			object.ObjectReference = corev1.ObjectReference{
				APIVersion: sourcev1.GroupVersion.String(),
				Kind:       sourcev1.OCIRepositoryKind,
				Namespace:  reference.Namespace,
				Name:       reference.Name,
			}
			setCommonReferencedObjectFields(&object, reference)
			object.Path = reference.Path
		case sourcev1.BucketKind:
			object.ObjectReference = corev1.ObjectReference{
				APIVersion: sourcev1.GroupVersion.String(),
				Kind:       sourcev1.BucketKind,
				Namespace:  reference.Namespace,
				Name:       reference.Name,
			}
			setCommonReferencedObjectFields(&object, reference)
			object.Path = reference.Path
		}

		if reference.DeploymentType == configv1beta1.DeploymentTypeLocal {
			local = append(local, object)
		} else {
			remote = append(remote, object)
		}
	}

	return local, remote
}

// getReferencedObject fetches the referenced object
func getReferencedObject(ctx context.Context, controlClusterClient client.Client,
	clusterSummary *configv1beta1.ClusterSummary, reference *referencedObject,
	logger logr.Logger) (client.Object, error) {

	controlClusterClient, err := getReferenceClient(controlClusterClient, clusterSummary)
	if err != nil {
		return nil, err
	}

	namespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, reference.Namespace,
		clusterSummary.Spec.ClusterType)
	if err != nil {
		msg := fmt.Sprintf("failed to instantiate namespace for %s %s/%s: %v",
			reference.Kind, reference.Namespace, reference.Name, err)
		logger.V(logs.LogInfo).Info(msg)
		return nil, &configv1beta1.TemplateInstantiationError{Message: msg}
	}

	name, err := libsveltostemplate.GetReferenceResourceName(ctx, getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, reference.Name,
		clusterSummary.Spec.ClusterType)
	if err != nil {
		msg := fmt.Sprintf("failed to instantiate name for %s %s/%s: %v",
			reference.Kind, reference.Namespace, reference.Name, err)
		logger.V(logs.LogInfo).Info(msg)
		return nil, &configv1beta1.TemplateInstantiationError{Message: msg}
	}

	var object client.Object
	if reference.Kind == string(libsveltosv1beta1.ConfigMapReferencedResourceKind) {
		object, err = getConfigMap(ctx, controlClusterClient,
			types.NamespacedName{Namespace: namespace, Name: name})
	} else if reference.Kind == string(libsveltosv1beta1.SecretReferencedResourceKind) {
		object, err = getSecret(ctx, controlClusterClient,
			types.NamespacedName{Namespace: namespace, Name: name})
	} else {
		object, err = getSource(ctx, controlClusterClient, namespace, name, reference.Kind)
		if err == nil && object == nil {
			// getSource returns no object, and no error, when the source does not exist
			err = newSourceNotFoundError(reference.Kind, name)
		}
		appendPathAnnotations(object, reference.Path)
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			msg := fmt.Sprintf("Referenced resource: %s %s/%s does not exist",
				reference.Kind, reference.Namespace, name)
			logger.V(logs.LogInfo).Info(msg)
			if reference.Optional {
				return nil, nil
			}
			return nil, &configv1beta1.NonRetriableError{Message: msg}
		}
		return nil, err
	}

	return object, nil
}

// deployReferencedObjects deploys in a managed Cluster the resources contained in each referenced ConfigMap
// - objectsToDeployLocally is a list of ConfigMaps/Secrets whose content need to be deployed
// in the management cluster
// - objectsToDeployRemotely is a list of ConfigMaps/Secrets whose content need to be deployed
// in the managed cluster
func deployReferencedObjects(ctx context.Context, c client.Client, remoteConfig *rest.Config, remoteClient client.Client,
	clusterSummary *configv1beta1.ClusterSummary, objectsToDeployLocally, objectsToDeployRemotely []referencedObject,
	logger logr.Logger) (localReports, remoteReports []libsveltosv1beta1.ResourceReport, err error) {

	var mgmtResources map[string]*unstructured.Unstructured
	mgmtResources, err = collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(logs.LogInfo).Info(err.Error())
			return nil, nil, &configv1beta1.NonRetriableError{Message: err.Error()}
		}
		return nil, nil, err
	}

	// Assume that if objects are deployed in the management clusters, those are needed before any
	// resource is deployed in the managed cluster. So try to deploy those first if any.

	localConfig := rest.CopyConfig(getManagementClusterConfig())
	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	if adminName != "" {
		localConfig.Impersonate = rest.ImpersonationConfig{
			UserName: fmt.Sprintf("system:serviceaccount:%s:%s", adminNamespace, adminName),
		}
	}
	localReports, err = deployObjects(ctx, true, c, localConfig, objectsToDeployLocally, clusterSummary,
		mgmtResources, logger)
	if err != nil {
		return localReports, nil, err
	}

	// Deploy all resources that need to be deployed in the managed cluster
	remoteReports, err = deployObjects(ctx, false, remoteClient, remoteConfig, objectsToDeployRemotely, clusterSummary,
		mgmtResources, logger)
	if err != nil {
		return localReports, remoteReports, err
	}

	return localReports, remoteReports, nil
}

// deployObjects deploys content of referencedObjects
func deployObjects(ctx context.Context, deployingToMgmtCluster bool, destClient client.Client, destConfig *rest.Config,
	referencedObjects []referencedObject, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger,
) (reports []libsveltosv1beta1.ResourceReport, err error) {

	clusterObjects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return nil, err
	}
	dCtx := &deploymentContext{
		clusterSummary: clusterSummary,
		clusterObjects: clusterObjects,
		mgmtResources:  mgmtResources,
	}

	reports = make([]libsveltosv1beta1.ResourceReport, 0, len(referencedObjects))
	for i := range referencedObjects {
		var tmpResourceReports []libsveltosv1beta1.ResourceReport

		if referencedObjects[i].URL != "" {
			tmpResourceReports, err = deployContentOfURL(ctx, deployingToMgmtCluster, destConfig, destClient,
				&referencedObjects[i], dCtx, logger)
			if tmpResourceReports != nil {
				reports = append(reports, tmpResourceReports...)
			}
			if err != nil {
				return reports, err
			}
			continue
		}

		referencedObject, err := getReferencedObject(ctx, getManagementClusterClient(), clusterSummary,
			&referencedObjects[i], logger)
		if err != nil {
			return nil, err
		}
		if referencedObject == nil {
			continue
		}

		if referencedObjects[i].GroupVersionKind().Kind == string(libsveltosv1beta1.ConfigMapReferencedResourceKind) {
			configMap := referencedObject.(*corev1.ConfigMap)
			l := logger.WithValues("configMapNamespace", configMap.Namespace, "configMapName", configMap.Name)
			l.V(logs.LogDebug).Info("deploying ConfigMap content")
			tmpResourceReports, err =
				deployContentOfConfigMap(ctx, deployingToMgmtCluster, destConfig, destClient, configMap, &referencedObjects[i],
					dCtx, l)
		} else if referencedObjects[i].GetObjectKind().GroupVersionKind().Kind == string(libsveltosv1beta1.SecretReferencedResourceKind) {
			secret := referencedObject.(*corev1.Secret)
			l := logger.WithValues("secretNamespace", secret.Namespace, "secretName", secret.Name)
			l.V(logs.LogDebug).Info("deploying Secret content")
			tmpResourceReports, err =
				deployContentOfSecret(ctx, deployingToMgmtCluster, destConfig, destClient, secret, &referencedObjects[i],
					dCtx, l)
		} else {
			source := referencedObject
			logger.V(logs.LogDebug).Info("deploying Source content")
			annotations := source.GetAnnotations()
			path := annotations[pathAnnotation]
			tmpResourceReports, err =
				deployContentOfSource(ctx, deployingToMgmtCluster, destConfig, destClient, source, &referencedObjects[i], path,
					dCtx, logger)
		}

		if tmpResourceReports != nil {
			reports = append(reports, tmpResourceReports...)
		}

		if err != nil {
			return reports, err
		}
	}

	return reports, nil
}

func isManagedClusterDeleted(ctx context.Context, isMgmtCluster bool, clusterSummary *configv1beta1.ClusterSummary) (bool, error) {
	if !isMgmtCluster {
		cluster, err := clusterproxy.GetCluster(ctx, getManagementClusterClient(), clusterSummary.Spec.ClusterNamespace,
			clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}

		if !cluster.GetDeletionTimestamp().IsZero() {
			// if cluster is marked for deletion, no need to worry about removing resources deployed
			// there. This check applies only for managed cluster. Resources deployed in the management
			// cluster are still removed
			return true, nil
		}
	}
	return false, nil
}

func getDynamicResourceInterface(ctx context.Context, deployingToMgmtCluster bool, destConfig *rest.Config,
	clusterSummary *configv1beta1.ClusterSummary, gvk schema.GroupVersionKind, namespace string,
	logger logr.Logger) (dynamic.ResourceInterface, error) {

	if deployingToMgmtCluster {
		return getManagementClusterDynamicResourceInterface(destConfig, gvk, namespace)
	}
	if clusterSummary == nil {
		return k8s_utils.GetDynamicResourceInterface(destConfig, gvk, namespace)
	}

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	return clustercache.GetManager().GetDynamicResourceInterface(ctx, getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, adminNamespace, adminName,
		clusterSummary.Spec.ClusterType, gvk, namespace, logger)
}

func getMapperAndDynamicClient(ctx context.Context, isMgmtCluster bool, localConfig, remoteConfig *rest.Config,
	clusterSummary *configv1beta1.ClusterSummary, logger logr.Logger,
) (meta.RESTMapper, dynamic.Interface, bool, error) {

	if isMgmtCluster && managementClusterMapper != nil &&
		managementClusterDynamicClient != nil && !hasImpersonation(remoteConfig) {

		return managementClusterMapper, managementClusterDynamicClient, true, nil
	}

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	if !isMgmtCluster && adminName == "" {
		cacheMgr := clustercache.GetManager()
		mapper, err := cacheMgr.GetMapper(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			clusterSummary.Spec.ClusterType, logger)
		if err != nil {
			return nil, nil, false, err
		}
		dynClient, err := cacheMgr.GetDynamicClient(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			adminNamespace, adminName, clusterSummary.Spec.ClusterType, logger)
		if err != nil {
			return nil, nil, false, err
		}
		return mapper, dynClient, true, nil
	}

	dc, err := discovery.NewDiscoveryClientForConfig(localConfig)
	if err != nil {
		return nil, nil, false, err
	}
	groupResources, err := restmapper.GetAPIGroupResources(dc)
	if err != nil {
		return nil, nil, false, err
	}
	mapper := restmapper.NewDiscoveryRESTMapper(groupResources)

	// Keep remoteConfig (not the tenant-impersonated localConfig) for the dynamic client,
	// matching listDeployedResources which performs a cluster-wide List while localClient
	// enforces tenant permissions on Delete.
	d, err := dynamic.NewForConfig(remoteConfig)
	if err != nil {
		return nil, nil, false, err
	}
	return mapper, d, false, nil
}

func resetManagedDiscoveryMapper(clusterSummary *configv1beta1.ClusterSummary) {
	cacheMgr := clustercache.GetManager()
	cacheMgr.InvalidateDiscoveryClient(clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType)
	cacheMgr.ResetMapper(clusterSummary.Spec.ClusterNamespace,
		clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType)
}

func setupRemoteConfigAndClient(isMgmtCluster bool, remoteConfig *rest.Config, remoteClient client.Client,
	clusterSummary *configv1beta1.ClusterSummary) (*rest.Config, client.Client, error) {

	if isMgmtCluster {
		localConfig := rest.CopyConfig(getManagementClusterConfig())
		adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
		if adminName != "" {
			localConfig.Impersonate = rest.ImpersonationConfig{
				UserName: fmt.Sprintf("system:serviceaccount:%s:%s", adminNamespace, adminName),
			}
		}
		// remoteClient is nil when nothing is deployed in the managed cluster (see skipRemoteAccess)
		localClient, err := client.New(localConfig, client.Options{Scheme: getManagementClusterClient().Scheme()})
		if err != nil {
			return nil, nil, err
		}
		return localConfig, localClient, nil
	}
	return remoteConfig, remoteClient, nil
}

func processDeployedGVKs(ctx context.Context, isMgmtCluster bool, remoteConfig *rest.Config, remoteClient client.Client,
	featureID libsveltosv1beta1.FeatureID, clusterSummary *configv1beta1.ClusterSummary, deployedGVKs []schema.GroupVersionKind,
	currentPolicies map[string]libsveltosv1beta1.Resource, profile client.Object, logger logr.Logger,
) ([]libsveltosv1beta1.ResourceReport, error) {

	undeployed := make([]libsveltosv1beta1.ResourceReport, 0)

	localConfig, localClient, err := setupRemoteConfigAndClient(isMgmtCluster, remoteConfig, remoteClient, clusterSummary)
	if err != nil {
		return nil, err
	}

	mapper, d, isCachedMapper, err := getMapperAndDynamicClient(ctx, isMgmtCluster, localConfig, remoteConfig,
		clusterSummary, logger)
	if err != nil {
		return nil, err
	}

	labelSelector := metav1.LabelSelector{
		MatchLabels: map[string]string{deployer.ReasonLabel: string(featureID)},
	}

	listOptions := metav1.ListOptions{
		LabelSelector: labels.Set(labelSelector.MatchLabels).String(),
	}

	// Only the remote (managed) cluster is ever reached with a credential restricted by
	// agentWatchNamespacesAnnotation; local (management-cluster) deploys use addon-controller's
	// own full-privilege client and are unaffected. Unlike drift-detection-manager, this is
	// honored unconditionally: no license check, agentless or not (see the annotation's doc
	// comment). Without it, a genuinely RBAC-restricted credential can't deploy at all.
	var watchNamespaces []string
	if !isMgmtCluster {
		watchNamespaces, err = getAgentWatchNamespaces(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			clusterSummary.Spec.ClusterType, logger)
		if err != nil {
			return nil, err
		}
	}

	for i := range deployedGVKs {
		// TODO: move this to separate method
		logger.V(logs.LogDebug).Info(fmt.Sprintf("removing stale resources for GVK %s", deployedGVKs[i].String()))
		mapping, err := mapper.RESTMapping(deployedGVKs[i].GroupKind(), deployedGVKs[i].Version)
		if err != nil && isCachedMapper && meta.IsNoMatchError(err) {
			if isMgmtCluster {
				invalidateManagementClusterCachedDiscover()
				resetManagementClusterMapper()
			} else {
				resetManagedDiscoveryMapper(clusterSummary)
			}
			mapping, err = mapper.RESTMapping(deployedGVKs[i].GroupKind(), deployedGVKs[i].Version)
		}
		if err != nil {
			// if CRDs does not exist anymore, ignore error. No instances of
			// such CRD can be left anyway.
			if errors.Is(err, &meta.NoKindMatchError{}) {
				logger.V(logs.LogDebug).Info(fmt.Sprintf("removing stale resources for GVK %s failed with NoKindMatchError",
					deployedGVKs[i].String()))
				continue
			}
			return nil, err
		}

		resourceId := schema.GroupVersionResource{
			Group:    deployedGVKs[i].Group,
			Version:  deployedGVKs[i].Version,
			Resource: mapping.Resource.Resource,
		}

		namespaced := mapping.Scope.Name() == meta.RESTScopeNameNamespace
		items, err := listDeployedResources(ctx, d, resourceId, &listOptions, namespaced, watchNamespaces)
		if err != nil {
			return nil, err
		}

		leavePolicies := isLeavePolicies(clusterSummary, logger)
		isDryRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun

		expectedDeploymentType := string(configv1beta1.DeploymentTypeRemote)
		if isMgmtCluster {
			expectedDeploymentType = string(configv1beta1.DeploymentTypeLocal)
		}

		for j := range items {
			r := items[j]

			// Protective signal, same reasoning as the cluster annotation check below:
			// skip a resource here when it is explicitly annotated for the *other* deployment
			// type (relevant when this ClusterSummary's remote cluster is the self-managed
			// management cluster: the Local and Remote cleanup passes then scan the same
			// physical cluster, and each pass's currentPolicies only reflects its own half of
			// what was just deployed, so without this check each pass would consider the
			// other's resources stale). A resource missing the annotation predates it being
			// set on every deploy and must still fall through to the checks below.
			if v, ok := r.GetAnnotations()[deploymentTypeAnnotation]; ok && v != expectedDeploymentType {
				continue
			}

			// The management cluster pass only removes what was deployed there, via deploymentType:
			// Local, for this managed cluster, so the resource must carry the cluster annotation of
			// this managed cluster (or, if deployed by an older version, the clustersummary
			// annotation). A resource without any of them was not deployed locally for this managed
			// cluster: for instance, the management cluster can itself be a managed cluster of another
			// Sveltos instance, which deployed resources owned by a (Cluster)Profile with the
			// very same name. Those must never be removed here.
			//
			// The managed cluster pass is lenient: the annotation is only a protective signal.
			// Skip a resource here when it is explicitly annotated for a *different* managed
			// cluster (relevant when this ClusterSummary's remote cluster is the self-managed
			// management cluster, and a ClusterSummary of another cluster deployed there via
			// deploymentType: Local). A resource missing the annotations entirely predates them
			// being set on every deploy, and must still fall through to the normal
			// canDelete/isResourceOwner checks below, or upgraded ClusterSummaries would never
			// detect their own pre-existing resources as stale again.
			skipAnnotationKey, skipAnnotationValue := getClusterScopingAnnotation(&r, isMgmtCluster, clusterSummary)

			rr, err := deployer.UndeployStaleResource(ctx, skipAnnotationKey, skipAnnotationValue, localClient,
				profile, leavePolicies, isDryRun, r, currentPolicies, logger)
			if err != nil {
				return nil, err
			}

			if rr != nil {
				undeployed = append(undeployed, *rr)
			}
		}
	}

	return undeployed, nil
}

// listDeployedResources lists resources of resourceId matching listOptions. The dynamic client
// has no single call to list across only a chosen subset of namespaces, only across all of them
// (used here when the resource is cluster-scoped, or watchNamespaces is empty) or within exactly
// one, so a non-empty watchNamespaces for a namespaced resource is handled by fanning out one
// List per configured namespace and aggregating the results.
func listDeployedResources(ctx context.Context, d dynamic.Interface, resourceId schema.GroupVersionResource,
	listOptions *metav1.ListOptions, namespaced bool, watchNamespaces []string) ([]unstructured.Unstructured, error) {

	if !namespaced || len(watchNamespaces) == 0 {
		list, err := d.Resource(resourceId).List(ctx, *listOptions)
		if err != nil {
			return nil, err
		}
		return list.Items, nil
	}

	items := make([]unstructured.Unstructured, 0)
	for _, ns := range watchNamespaces {
		list, err := d.Resource(resourceId).Namespace(ns).List(ctx, *listOptions)
		if err != nil {
			return nil, err
		}
		items = append(items, list.Items...)
	}
	return items, nil
}

func undeployStaleResources(ctx context.Context, isMgmtCluster bool,
	remoteConfig *rest.Config, remoteClient client.Client, featureID libsveltosv1beta1.FeatureID,
	clusterSummary *configv1beta1.ClusterSummary, deployedGVKs []schema.GroupVersionKind,
	currentPolicies map[string]libsveltosv1beta1.Resource, logger logr.Logger) ([]libsveltosv1beta1.ResourceReport, error) {

	logger.V(logs.LogDebug).Info("removing stale resources")

	isClusterDeleted, err := isManagedClusterDeleted(ctx, isMgmtCluster, clusterSummary)
	if err != nil {
		return nil, err
	}
	if isClusterDeleted {
		return nil, nil
	}

	profile, _, err := configv1beta1.GetProfileOwnerAndTier(ctx, getManagementClusterClient(), clusterSummary)
	if err != nil {
		return nil, err
	}

	return processDeployedGVKs(ctx, isMgmtCluster, remoteConfig, remoteClient, featureID, clusterSummary, deployedGVKs,
		currentPolicies, profile, logger)
}

// isLeavePolicies returns true if:
// - ClusterSummary is marked for deletion
// - StopMatchingBehavior is set to LeavePolicies
func isLeavePolicies(clusterSummary *configv1beta1.ClusterSummary, logger logr.Logger) bool {
	if !clusterSummary.DeletionTimestamp.IsZero() &&
		clusterSummary.Spec.ClusterProfileSpec.StopMatchingBehavior == configv1beta1.LeavePolicies {

		logger.V(logs.LogInfo).Info("ClusterProfile StopMatchingBehavior set to LeavePolicies")
		return true
	}
	return false
}

func getDeployedGroupVersionKinds(clusterSummary *configv1beta1.ClusterSummary,
	featureID libsveltosv1beta1.FeatureID) []schema.GroupVersionKind {

	gvks := make([]schema.GroupVersionKind, 0)
	// For backward compatible we still look at this field.
	// New code set only FeatureDeploymentInfo
	featureSummary := getFeatureSummaryForFeatureID(clusterSummary, featureID)
	if featureSummary != nil {
		//nolint:staticcheck // using for backward compatibility
		for j := range featureSummary.DeployedGroupVersionKind {
			//nolint:staticcheck // using for backward compatibility
			gvk, _ := schema.ParseKindArg(featureSummary.DeployedGroupVersionKind[j])
			gvks = append(gvks, *gvk)
		}
	}

	fdi := getFeatureDeploymentInfoForFeatureID(clusterSummary, featureID)
	if fdi != nil {
		for j := range fdi.DeployedGroupVersionKind {
			gvk, _ := schema.ParseKindArg(fdi.DeployedGroupVersionKind[j])
			gvks = append(gvks, *gvk)
		}
	}

	return gvks
}

// getConfigMap retrieves any ConfigMap from the given name and namespace.
func getConfigMap(ctx context.Context, c client.Client, configmapName types.NamespacedName) (*corev1.ConfigMap, error) {
	configMap := &corev1.ConfigMap{}
	if err := c.Get(ctx, configmapName, configMap); err != nil {
		return nil, err
	}

	addTypeInformationToObject(c.Scheme(), configMap)

	return configMap, nil
}

// getSecret retrieves any Secret from the given secret name and namespace.
func getSecret(ctx context.Context, c client.Client, secretName types.NamespacedName) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	if err := c.Get(ctx, secretName, secret); err != nil {
		return nil, err
	}

	if secret.Type != libsveltosv1beta1.ClusterProfileSecretType {
		return nil, libsveltosv1beta1.ErrSecretTypeNotSupported
	}

	addTypeInformationToObject(c.Scheme(), secret)

	return secret, nil
}

func updateDeployedGroupVersionKind(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	featureID libsveltosv1beta1.FeatureID, localResourceReports, remoteResourceReports []libsveltosv1beta1.ResourceReport,
	logger logr.Logger) (*configv1beta1.ClusterSummary, error) {

	logger.V(logs.LogDebug).Info("update status with deployed GroupVersionKinds")
	reports := localResourceReports
	reports = append(reports, remoteResourceReports...)

	if len(reports) == 0 {
		return clusterSummary, nil
	}

	c := getManagementClusterClient()

	currentClusterSummary := &configv1beta1.ClusterSummary{}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		err := c.Get(ctx,
			types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
			currentClusterSummary)
		if err != nil {
			return err
		}

		gvks := make([]schema.GroupVersionKind, 0)
		gvkMap := make(map[schema.GroupVersionKind]bool)
		for i := range reports {
			gvk := schema.GroupVersionKind{
				Group:   reports[i].Resource.Group,
				Version: reports[i].Resource.Version,
				Kind:    reports[i].Resource.Kind,
			}
			if _, ok := gvkMap[gvk]; !ok {
				gvks = append(gvks, gvk)
				gvkMap[gvk] = true
			}
		}

		// update status with list of GroupVersionKinds deployed in a Managed and Management Cluster
		appendDeployedGroupVersionKinds(currentClusterSummary, gvks, featureID)

		return getManagementClusterClient().Status().Update(ctx, currentClusterSummary)
	})

	return currentClusterSummary, err
}

// appendDeployedGroupVersionKinds appends the list of deployed GroupVersionKinds to current list
func appendDeployedGroupVersionKinds(clusterSummary *configv1beta1.ClusterSummary, gvks []schema.GroupVersionKind,
	featureID libsveltosv1beta1.FeatureID) {

	fdi := getFeatureDeploymentInfoForFeatureID(clusterSummary, featureID)
	if fdi != nil {
		fdi.DeployedGroupVersionKind = append(
			fdi.DeployedGroupVersionKind,
			tranformGroupVersionKindToString(gvks)...)
		// Remove duplicates
		fdi.DeployedGroupVersionKind = unique(fdi.DeployedGroupVersionKind)
		return
	} else {
		if clusterSummary.Status.DeployedGVKs == nil {
			clusterSummary.Status.DeployedGVKs = make([]libsveltosv1beta1.FeatureDeploymentInfo, 0)
		}

		clusterSummary.Status.DeployedGVKs = append(
			clusterSummary.Status.DeployedGVKs,
			libsveltosv1beta1.FeatureDeploymentInfo{
				FeatureID:                featureID,
				DeployedGroupVersionKind: tranformGroupVersionKindToString(gvks),
			},
		)
	}
}

func tranformGroupVersionKindToString(gvks []schema.GroupVersionKind) []string {
	result := make([]string, 0)
	tmpMap := make(map[string]bool)

	for i := range gvks {
		key := fmt.Sprintf("%s.%s.%s", gvks[i].Kind, gvks[i].Version, gvks[i].Group)
		if _, ok := tmpMap[key]; !ok {
			tmpMap[key] = true
			result = append(result, key)
		}
	}

	return result
}

// getRestConfig returns restConfig to access remote cluster.
// A nil restConfig is returned for a SveltosCluster in pull mode and when the ClusterSummary was created
// by a tenant and featureID does not need to access the remote cluster (see skipRemoteAccess). In the latter
// case nothing must be deployed in the managed cluster.
func getRestConfig(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	featureID libsveltosv1beta1.FeatureID, logger logr.Logger) (*rest.Config, logr.Logger, error) {

	clusterNamespace := clusterSummary.Spec.ClusterNamespace
	clusterName := clusterSummary.Spec.ClusterName

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	logger = logger.WithValues("cluster", fmt.Sprintf("%s/%s", clusterNamespace, clusterName)).
		WithValues("clusterSummary", clusterSummary.Name).WithValues("admin", fmt.Sprintf("%s/%s", adminNamespace, adminName))

	if skipRemoteAccess(clusterSummary, featureID) {
		logger.V(logs.LogDebug).Info("nothing to deploy in the remote cluster. Skip remote restConfig")
		return nil, logger, nil
	}

	logger.V(logs.LogDebug).Info("get remote restConfig")
	// Kubeconfig Secret read: must bypass any Secret-cache scoping, so use the
	// direct client rather than c.
	cacheMgr := clustercache.GetManager()
	remoteRestConfig, err := cacheMgr.GetKubernetesRestConfig(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
		adminNamespace, adminName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return nil, logger, err
	}

	return remoteRestConfig, logger, nil
}

func handleReferenceError(err error, kind, namespace, name string, optional bool,
	logger logr.Logger) error {

	msg := fmt.Sprintf("Referenced resource: %s %s/%s", kind, namespace, name)

	if apierrors.IsNotFound(err) {
		msg += " does not exist"
		logger.V(logs.LogInfo).Info(msg)
		if optional {
			return nil
		}
		return &configv1beta1.NonRetriableError{Message: msg}
	}

	logger.V(logs.LogInfo).Info(fmt.Sprintf("%s: %v", msg, err))
	return fmt.Errorf("%s: %w", msg, err)
}

func addToMap(m map[string]string, key, value string) {
	// Check if the key exists in the map
	if existingValue, ok := m[key]; ok {
		// Concatenate the new value to the existing one
		m[key] = existingValue + "\n" + value
	} else {
		// Key doesn't exist, add it with the value
		m[key] = value
	}
}

// Return Templated Patch Objects
func instantiatedPatches(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	requestor string, mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger,
) ([]libsveltosv1beta1.Patch, error) {

	// Quick exit if nothing to process
	if len(clusterSummary.Spec.ClusterProfileSpec.Patches) == 0 &&
		len(clusterSummary.Spec.ClusterProfileSpec.PatchesFrom) == 0 {

		return nil, nil
	}

	objects, err := fetchClusterObjects(ctx, getManagementClusterConfig(), getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return nil, err
	}

	var instantiatedPatches []libsveltosv1beta1.Patch

	// Collect patches from Spec.ClusterProfileSpec.Patches
	for k := range clusterSummary.Spec.ClusterProfileSpec.Patches {
		instantiatedPatchStr, err := instantiateTemplateValues(ctx, getManagementClusterConfig(), getManagementClusterClient(),
			clusterSummary, requestor, clusterSummary.Spec.ClusterProfileSpec.Patches[k].Patch, objects, mgmtResources, logger)
		if err != nil {
			return nil, err
		}
		instantiatedPatches = append(instantiatedPatches, libsveltosv1beta1.Patch{
			Patch:  instantiatedPatchStr,
			Target: clusterSummary.Spec.ClusterProfileSpec.Patches[k].Target,
		})
	}

	valuesFromToInstantiate, valuesFrom, err := getPatchesFromContent(ctx, getManagementClusterClient(), clusterSummary, logger)
	if err != nil {
		return nil, err
	}

	for i := range valuesFromToInstantiate {
		instantiatedStr, err := instantiateTemplateValues(ctx, getManagementClusterConfig(), getManagementClusterClient(),
			clusterSummary, clusterSummary.Name, valuesFromToInstantiate[i], objects, mgmtResources, logger)
		if err != nil {
			return nil, err
		}

		patch := &libsveltosv1beta1.Patch{}
		err = yaml.Unmarshal([]byte(instantiatedStr), patch)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to marshal unstructured object")
			return nil, err
		}

		instantiatedPatches = append(instantiatedPatches, *patch)
	}

	for i := range valuesFrom {
		patch := &libsveltosv1beta1.Patch{}

		err := yaml.Unmarshal([]byte(valuesFrom[i]), patch)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal patch '%s': %w", valuesFrom[i], err)
		}

		instantiatedPatches = append(instantiatedPatches, *patch)
	}

	return instantiatedPatches, nil
}

func getUnstructuredHash(obj *unstructured.Unstructured) (string, error) {
	content := obj.UnstructuredContent()

	raw, err := json.Marshal(content)
	if err != nil {
		return "", err
	}

	hash := sha256.Sum256(raw)
	return hex.EncodeToString((hash[:])), nil
}

func getClusterProfileSpecHash(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) (string, error) {

	var config string

	clusterProfileSpec := clusterSummary.Spec.ClusterProfileSpec
	// If SyncMode changes (from not ContinuousWithDriftDetection to ContinuousWithDriftDetection
	// or viceversa) reconcile.
	config += fmt.Sprintf("%v", clusterProfileSpec.SyncMode)

	// When using ContinuousWithDriftDetection in agentless mode, ResourceSummary instances are now managed in the management cluster.
	// This addition ensures the ClusterSummary is redeployed due to the change in deployment location.
	if clusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection && getAgentInMgmtCluster() {
		config += ("agentless")
	}

	// If Reloader changes, Reloader needs to be deployed or undeployed
	// So consider it in the hash
	config += fmt.Sprintf("%v", isReloaderEnabled(clusterSummary))

	// If Tier changes, conflicts might be resolved differently
	// So consider it in the hash
	config += fmt.Sprintf("%d", clusterProfileSpec.Tier)
	config += fmt.Sprintf("%t", clusterProfileSpec.ContinueOnConflict)

	// A change to the redeploy annotation forces a redeployment
	config += clusterSummary.Annotations[configv1beta1.ProfileRedeployAnnotation]

	if clusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection {
		// Drift detection is now upgraded on its own. v1.0.1 was last release triggering
		// the upgrade via ClusterSummary redeployment. v1.0.1 is still added here to make
		// sure hash does not change
		config += "v1.0.1"

		// A change to the operator's agentWatchNamespacesAnnotation on the target Cluster must
		// redeploy drift-detection-manager with the new --watch-namespaces value. Without this,
		// shouldRedeploy would see an unchanged hash and skip the redeploy entirely, leaving the
		// annotation change unapplied until the next periodic drift-detection upgrade sweep.
		watchNamespaces, err := getAgentWatchNamespaces(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			clusterSummary.Spec.ClusterType, logger)
		if err != nil {
			return "", err
		}
		config += strings.Join(watchNamespaces, ",")

		// The per-cluster ConfigMap (driftDetectionOverrideAnnotation) overrides the drift-detection-manager
		// configuration of this cluster. A change to its Data must redeploy drift-detection-manager, the
		// same way a change to the global ConfigMap does (hashed below).
		overrideHash, err := getPerClusterDriftDetectionOverrideHash(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			clusterSummary.Spec.ClusterType, logger)
		if err != nil {
			return "", err
		}
		config += overrideHash
	}

	mgmtResourceHash, err := getTemplateResourceRefHash(ctx, clusterSummary)
	if err != nil {
		return "", err
	}
	config += string(mgmtResourceHash)

	mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		return "", err
	}
	patchesHash, err := getPatchesHash(ctx, clusterSummary, mgmtResources, logger)
	if err != nil {
		return "", err
	}
	if patchesHash != "" {
		config += patchesHash
	}

	// If drift-detectionmanager configuration is in a ConfigMap. fetch ConfigMap and use its Data
	// section in the hash evaluation.
	if driftDetectionConfigMap := getDriftDetectionConfigMap(); driftDetectionConfigMap != "" {
		configMap, err := collectDriftDetectionConfigMap(ctx)
		if err != nil {
			return "", err
		}
		config += getDataSectionHash(configMap.Data)
	}

	if clusterProfileSpec.DriftExclusions != nil {
		raw, err := json.Marshal(clusterProfileSpec.DriftExclusions)
		if err != nil {
			return "", err
		}
		hash := sha256.Sum256(raw)
		config += hex.EncodeToString((hash[:]))
	}

	return config, nil
}

func getTemplateResourceRefHash(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
) ([]byte, error) {

	mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		return nil, err
	}

	if len(mgmtResources) == 0 {
		return []byte(""), nil
	}

	var keys []string
	for k := range mgmtResources {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	var config string
	for i := range keys {
		tmpHash, err := getUnstructuredHash(mgmtResources[keys[i]])
		if err != nil {
			return nil, err
		}
		config += tmpHash
	}

	h := sha256.New()
	h.Write([]byte(config))
	return h.Sum(nil), nil
}

func getPatchesHash(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	mgmtResources map[string]*unstructured.Unstructured, logger logr.Logger) (string, error) {

	patches, err := instantiatedPatches(ctx, clusterSummary, clusterSummary.Name, mgmtResources, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to collect patches")
		return "", err
	}

	if len(patches) == 0 {
		return "", nil
	}

	// JSON marshaling handles the nested structures and strings within the Patch objects.
	patchBytes, err := json.Marshal(patches)
	if err != nil {
		return "", fmt.Errorf("failed to marshal patches: %w", err)
	}

	// 3. Generate SHA256 hash
	hash := sha256.New()
	hash.Write(patchBytes)

	// 4. Return as a hex string
	hashString := fmt.Sprintf("%x", hash.Sum(nil))
	return hashString, nil
}

func prepareSetters(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary, featureID libsveltosv1beta1.FeatureID,
	profileRef *corev1.ObjectReference, configurationHash []byte, includeDeployChecks, includeDeleteChecks bool,
	logger logr.Logger) ([]pullmode.Option, error) {

	setters := make([]pullmode.Option, 0)
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection {
		setters = append(setters, pullmode.WithDriftDetection(),
			pullmode.WithDriftDetectionPatches(clusterSummary.Spec.ClusterProfileSpec.DriftExclusions))
	}
	if isReloaderEnabled(clusterSummary) {
		setters = append(setters, pullmode.WithReloader())
	}
	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun {
		setters = append(setters, pullmode.WithDryRun())
	}
	if clusterSummary.Spec.ClusterProfileSpec.MaxConsecutiveFailures != nil {
		setters = append(setters, pullmode.WithMaxConsecutiveFailures(*clusterSummary.Spec.ClusterProfileSpec.MaxConsecutiveFailures))
	}
	if clusterSummary.Spec.ClusterProfileSpec.StopMatchingBehavior == configv1beta1.LeavePolicies {
		setters = append(setters, pullmode.WithLeavePolicies())
	}

	if !clusterSummary.DeletionTimestamp.IsZero() {
		setters = append(setters, pullmode.WithSourceStatus(libsveltosv1beta1.SourceStatusDeleted))
	} else {
		setters = append(setters, pullmode.WithSourceStatus(libsveltosv1beta1.SourceStatusActive))
	}

	setters, err := appendAdminSetters(ctx, clusterSummary, setters)
	if err != nil {
		return nil, err
	}

	setters = append(setters, pullmode.WithRequestorHash(configurationHash))
	deployedGVKs := getDeployedGroupVersionKinds(clusterSummary, featureID)
	gvks := tranformGroupVersionKindToString(deployedGVKs)

	setters = append(setters, pullmode.WithTier(clusterSummary.Spec.ClusterProfileSpec.Tier),
		pullmode.WithTransitionFrom(clusterSummary.Spec.ClusterProfileSpec.TransitionFrom),
		pullmode.WithContinueOnConflict(clusterSummary.Spec.ClusterProfileSpec.ContinueOnConflict),
		pullmode.WithContinueOnError(clusterSummary.Spec.ClusterProfileSpec.ContinueOnError),
		pullmode.WithDeployedGVKs(gvks))

	referenceClient, err := getReferenceClient(getManagementClusterClient(), clusterSummary)
	if err != nil {
		return nil, err
	}

	if includeDeployChecks {
		preDeployCheckJobs, err := clusterops.ResolveJobChecksForPullMode(ctx, referenceClient,
			clusterSummary, clusterSummary.Spec.ClusterProfileSpec.PreDeployChecks, logger)
		if err != nil {
			return nil, err
		}
		validateHealthJobs, err := clusterops.ResolveJobChecksForPullMode(ctx, referenceClient,
			clusterSummary, clusterSummary.Spec.ClusterProfileSpec.ValidateHealths, logger)
		if err != nil {
			return nil, err
		}

		setters = append(setters,
			pullmode.WithPreDeployChecks(clusterSummary.Spec.ClusterProfileSpec.PreDeployChecks),
			pullmode.WithPreDeployCheckJobs(preDeployCheckJobs),
			pullmode.WithValidateHealths(clusterSummary.Spec.ClusterProfileSpec.ValidateHealths),
			pullmode.WithValidateHealthJobs(validateHealthJobs))
	}

	if includeDeleteChecks {
		preDeleteCheckJobs, err := clusterops.ResolveJobChecksForPullMode(ctx, referenceClient,
			clusterSummary, clusterSummary.Spec.ClusterProfileSpec.PreDeleteChecks, logger)
		if err != nil {
			return nil, err
		}
		postDeleteCheckJobs, err := clusterops.ResolveJobChecksForPullMode(ctx, referenceClient,
			clusterSummary, clusterSummary.Spec.ClusterProfileSpec.PostDeleteChecks, logger)
		if err != nil {
			return nil, err
		}

		setters = append(setters,
			pullmode.WithPreDeleteChecks(clusterSummary.Spec.ClusterProfileSpec.PreDeleteChecks),
			pullmode.WithPreDeleteCheckJobs(preDeleteCheckJobs),
			pullmode.WithPostDeleteChecks(clusterSummary.Spec.ClusterProfileSpec.PostDeleteChecks),
			pullmode.WithPostDeleteCheckJobs(postDeleteCheckJobs),
		)
	}

	// Do not check on profileOwnerRef being not nil. It must always be passed
	sourceRef := corev1.ObjectReference{
		APIVersion: profileRef.APIVersion,
		Kind:       profileRef.Kind,
		Name:       profileRef.Name,
		UID:        profileRef.UID,
	}

	if profileRef.Kind == configv1beta1.ProfileKind {
		sourceRef.Namespace = clusterSummary.Namespace
	}

	setters = append(setters, pullmode.WithSourceRef(&sourceRef))

	return setters, nil
}

// isReloaderEnabled returns true if the reloader knob is set and can be honored.
// Reloader relies on sveltos-agent: when sveltos-agent is not deployed, it is never enabled.
func isReloaderEnabled(clusterSummary *configv1beta1.ClusterSummary) bool {
	return clusterSummary.Spec.ClusterProfileSpec.Reloader && !getSveltosAgentDisabled()
}

func updateReloaderWithDeployedResources(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	profileRef *corev1.ObjectReference, feature libsveltosv1beta1.FeatureID, resources []corev1.ObjectReference,
	removeReloader bool, logger logr.Logger) error {

	reloaderClient, err := getReloaderClient(ctx, clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
		clusterSummary.Spec.ClusterType, logger)
	if err != nil {
		return err
	}

	if err := clusterops.UpdateReloaderWithDeployedResources(ctx, reloaderClient, profileRef, feature, resources,
		removeReloader, logger); err != nil {
		return err
	}

	if getAgentInMgmtCluster() {
		reloaderName := clusterops.GetReloaderName(profileRef.Name, feature)
		if removeReloader {
			return removeReloaderFromConfigMap(ctx, getManagementClusterClient(),
				clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
				clusterSummary.Spec.ClusterType, reloaderName, logger)
		}
		return addReloaderToConfigMap(ctx, getManagementClusterClient(),
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName,
			clusterSummary.Spec.ClusterType, reloaderName, logger)
	}

	return nil
}

// addReloaderToConfigMap records the given Reloader instance in the per-cluster ConfigMap so that
// sveltos-agent running in the management cluster knows which Reloaders apply to this cluster.
func addReloaderToConfigMap(ctx context.Context, c client.Client, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, reloaderName string, logger logr.Logger) error {

	configMapName := mgmtagent.GetConfigMapName(clusterName, clusterType)
	key := mgmtagent.GetKeyForReloader(reloaderName)

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentConfigMap := &corev1.ConfigMap{}
		err := c.Get(ctx, types.NamespacedName{Namespace: clusterNamespace, Name: configMapName}, currentConfigMap)
		if err != nil {
			if apierrors.IsNotFound(err) {
				currentConfigMap = &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: clusterNamespace,
						Name:      configMapName,
					},
					Data: map[string]string{
						key: reloaderName,
					},
				}
				logger.V(logs.LogDebug).Info(fmt.Sprintf("creating entry %s in ConfigMap %s/%s",
					key, clusterNamespace, configMapName))
				return c.Create(ctx, currentConfigMap)
			}
			return err
		}

		if currentConfigMap.Data == nil {
			currentConfigMap.Data = map[string]string{}
		}
		currentConfigMap.Data[key] = reloaderName
		logger.V(logs.LogDebug).Info(fmt.Sprintf("updating entry %s in ConfigMap %s/%s",
			key, clusterNamespace, configMapName))
		return c.Update(ctx, currentConfigMap)
	})
}

// removeReloaderFromConfigMap removes the given Reloader instance entry from the per-cluster ConfigMap.
func removeReloaderFromConfigMap(ctx context.Context, c client.Client, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, reloaderName string, logger logr.Logger) error {

	configMapName := mgmtagent.GetConfigMapName(clusterName, clusterType)
	key := mgmtagent.GetKeyForReloader(reloaderName)

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentConfigMap := &corev1.ConfigMap{}
		err := c.Get(ctx, types.NamespacedName{Namespace: clusterNamespace, Name: configMapName}, currentConfigMap)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		if _, ok := currentConfigMap.Data[key]; !ok {
			return nil
		}
		delete(currentConfigMap.Data, key)
		logger.V(logs.LogDebug).Info(fmt.Sprintf("removing entry %s from ConfigMap %s/%s",
			key, clusterNamespace, configMapName))
		return c.Update(ctx, currentConfigMap)
	})
}

// Reloader instances reside in the same cluster as the sveltos-agent component.
// This function dynamically selects the appropriate Kubernetes client:
// - Management cluster's client if Sveltos agents are deployed there.
// - A managed cluster's client (obtained via clusterproxy) if Sveltos agents are in a managed cluster.
func getReloaderClient(ctx context.Context, clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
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

func prepareBundleSettersWithResourceInfo(referenceKind, referenceNamespace, referenceName string,
	tier int32, skipNamespaceCreation, force bool) []pullmode.BundleOption {

	setters := make([]pullmode.BundleOption, 0)

	setters = append(setters,
		pullmode.WithResourceInfo(referenceKind, referenceNamespace, referenceName, tier, skipNamespaceCreation, force))

	return setters
}

// getPatchesFromContent return content (patches) from referenced ConfigMap/Secret.
func getPatchesFromContent(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	logger logr.Logger) (valuesToInstantiate, valuesToUse []string, err error) {

	return getValuesFrom(ctx, c, clusterSummary, clusterSummary.Spec.ClusterProfileSpec.PatchesFrom, logger)
}

func getValuesFrom(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	valuesFrom []configv1beta1.ValueFrom, logger logr.Logger) (valuesToInstantiate, valuesToUse []string, err error) {

	c, err = getReferenceClient(c, clusterSummary)
	if err != nil {
		return nil, nil, err
	}

	valuesToInstantiate = []string{}
	valuesToUse = []string{}
	for i := range valuesFrom {
		vf := &valuesFrom[i]
		namespace, err := libsveltostemplate.GetReferenceResourceNamespace(ctx, c,
			clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, vf.Namespace,
			clusterSummary.Spec.ClusterType)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to instantiate namespace for %s %s/%s: %v",
				vf.Kind, vf.Namespace, vf.Name, err))
			return nil, nil, err
		}

		name, err := libsveltostemplate.GetReferenceResourceName(ctx, c, clusterSummary.Spec.ClusterNamespace,
			clusterSummary.Spec.ClusterName, vf.Name, clusterSummary.Spec.ClusterType)
		if err != nil {
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to instantiate name for %s %s/%s: %v",
				vf.Kind, vf.Namespace, vf.Name, err))
			return nil, nil, err
		}

		if vf.Kind == string(libsveltosv1beta1.ConfigMapReferencedResourceKind) {
			configMap, err := getConfigMap(ctx, c, types.NamespacedName{Namespace: namespace, Name: name})
			if err != nil {
				err = handleReferenceError(err, vf.Kind, namespace, name, vf.Optional, logger)
				if err == nil {
					continue
				}
				return nil, nil, err
			}

			sortedKey := getSortedKeys(configMap.Data)
			if instantiateTemplate(configMap, logger) {
				for i := range sortedKey {
					key := &sortedKey[i]
					valuesToInstantiate = append(valuesToInstantiate, configMap.Data[*key])
				}
			} else {
				for i := range sortedKey {
					key := &sortedKey[i]
					valuesToUse = append(valuesToUse, configMap.Data[*key])
				}
			}
		} else if vf.Kind == string(libsveltosv1beta1.SecretReferencedResourceKind) {
			secret, err := getSecret(ctx, c, types.NamespacedName{Namespace: namespace, Name: name})
			if err != nil {
				err = handleReferenceError(err, vf.Kind, namespace, name, vf.Optional, logger)
				if err == nil {
					continue
				}
				return nil, nil, err
			}

			sortedKey := getSortedKeys(secret.Data)
			if instantiateTemplate(secret, logger) {
				for i := range sortedKey {
					key := &sortedKey[i]
					valuesToInstantiate = append(valuesToInstantiate, string(secret.Data[*key]))
				}
			} else {
				for i := range sortedKey {
					key := &sortedKey[i]
					valuesToUse = append(valuesToUse, string(secret.Data[*key]))
				}
			}
		}
	}
	return valuesToInstantiate, valuesToUse, nil
}

func validatePreDeployChecks(ctx context.Context, c client.Client, clusterSummary *configv1beta1.ClusterSummary,
	featureID libsveltosv1beta1.FeatureID, logger logr.Logger) error {

	// No check is run against the managed cluster (PreDeployChecks is empty, see needsRemoteAccess)
	if skipRemoteAccess(clusterSummary, featureID) {
		return nil
	}

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	clusterNamespace := clusterSummary.Spec.ClusterNamespace
	clusterName := clusterSummary.Spec.ClusterName
	clusterType := clusterSummary.Spec.ClusterType

	// Kubeconfig Secret read: must bypass any Secret-cache scoping, so use the
	// direct client rather than c.
	cacheMgr := clustercache.GetManager()

	remoteRestConfig, err := cacheMgr.GetKubernetesRestConfig(ctx, getManagementClusterClient(), clusterNamespace, clusterName,
		adminNamespace, adminName, clusterType, logger)
	if err != nil {
		return err
	}

	referenceClient, err := getReferenceClient(c, clusterSummary)
	if err != nil {
		return err
	}

	return clusterops.ValidateHealthPolicies(ctx, referenceClient, clusterSummary, getSveltosNamespace(), remoteRestConfig,
		clusterSummary.Spec.ClusterProfileSpec.PreDeployChecks, featureID, false, logger)
}
