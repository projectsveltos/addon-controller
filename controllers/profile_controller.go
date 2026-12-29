/*
Copyright 2023. projectsveltos.io. All rights reserved.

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
	"reflect"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers/dependencymanager"
	sveltosotel "github.com/projectsveltos/addon-controller/pkg/otel"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	predicates "github.com/projectsveltos/libsveltos/lib/predicates"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

// ProfileReconciler reconciles a Profile object
type ProfileReconciler struct {
	client.Client
	Scheme               *runtime.Scheme
	ConcurrentReconciles int
	Logger               logr.Logger

	// use a Mutex to update Map as MaxConcurrentReconciles is higher than one
	Mux sync.Mutex

	// consecutive times a consumer has been found waiting for a (Cluster)Set to assign clusters
	assignmentWaits assignmentWaits

	// key: Set; value: set of Profiles currently referencing the Set
	SetMap map[corev1.ObjectReference]*libsveltosset.Set

	// key: Sveltos/Cluster; value: set of all Profiles matching the Cluster
	ClusterMap map[corev1.ObjectReference]*libsveltosset.Set

	// key: Profile; value Profile Selector
	Profiles map[corev1.ObjectReference]libsveltosv1beta1.Selector

	// For each cluster contains current labels
	// This is needed in following scenario:
	// - Profile is created
	// - Cluster is created with labels matching Profile
	// - When first control plane machine in such cluster becomes available
	// we need Cluster labels to know which Profile to reconcile
	ClusterLabels map[corev1.ObjectReference]map[string]string

	// Reason for the two maps:
	// Profile, via ClusterSelector, matches Sveltos/CAPI Clusters based on Cluster labels.
	// When a Sveltos/Cluster labels change, one or more Profile needs to be reconciled.
	// In order to achieve so, Profile reconciler watches for Sveltos/CAPI Clusters. When a Sveltos/Cluster
	// label changes, find all the Profiles currently referencing it and reconcile those.
	// Problem is no I/O should be present inside a MapFunc (given a Sveltos/Cluster, return all the Profiles matching it).
	// In the MapFunc, if the list Profiles operation failed, we would be unable to retry or re-enqueue the rigth set of
	// Profiles.
	// Instead the approach taken is following:
	// - when a Profile is reconciled, update the Profiles and the ClusterMap;
	// - in the MapFunc, given the Sveltos/Cluster that changed:
	//		* use Profiles to find all Profiles matching the Cluster and reconcile those;
	// - in order to reconcile Profiles previously matching the Cluster and not anymore, use ClusterMap.
	//
	// The ProfileMap is used to update ClusterMap. Consider following scenarios to understand the need:
	// 1. Profile A references Clusters 1 and 2. When reconciled, ClusterMap will have 1 => A and 2 => A;
	// and ProfileMap A => 1,2
	// 2. Cluster 2 label changes and now Profile matches Cluster 1 only. We ned to remove the entry 2 => A in ClusterMap. But
	// when we reconcile Profile we have its current version we don't have its previous version. So we know Profile A
	// now matches Sveltos/Cluster 1, but we don't know it used to match Sveltos/Cluster 2.
	// So we use ProfileMap (at this point value stored here corresponds to reconciliation #1. We know currently
	// Profile matches Sveltos/Cluster 1 only and looking at ProfileMap we know it used to reference
	// Svetos/CAPI Cluster 1 and 2.
	// So we can remove 2 => A from ClusterMap. Only after this update, we update ProfileMap (so new value will be A => 1)

	ctrl controller.Controller
}

//+kubebuilder:rbac:groups=config.projectsveltos.io,resources=profiles,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=config.projectsveltos.io,resources=profiles/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=config.projectsveltos.io,resources=profiles/finalizers,verbs=update;patch
//+kubebuilder:rbac:groups=config.projectsveltos.io,resources=clustersummaries,verbs=get;list;update;create;delete
//+kubebuilder:rbac:groups=config.projectsveltos.io,resources=clusterreports,verbs=get;list;update;create;watch;delete
//+kubebuilder:rbac:groups=config.projectsveltos.io,resources=clusterconfigurations,verbs=get;list;update;create;watch;delete
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;watch;list
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters/status,verbs=get;watch;list
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;watch;list
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines/status,verbs=get;watch;list
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=sveltosclusters,verbs=get;watch;list
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=sveltosclusters/status,verbs=get;watch;list

func (r *ProfileReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	ctx, span := sveltosotel.StartSpan(ctx, "reconcile.profile",
		attribute.String("sveltos.profile.namespace", req.Namespace),
		attribute.String("sveltos.profile", req.Name))
	defer func() { sveltosotel.EndSpan(span, reterr) }()

	logger := ctrl.LoggerFrom(ctx)
	logger.V(logs.LogDebug).Info("Reconciling")

	// Fecth the Profile instance
	profile := &configv1beta1.Profile{}
	if err := r.Get(ctx, req.NamespacedName, profile); err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		logger.Error(err, "Failed to fetch Profile")
		return reconcile.Result{}, fmt.Errorf("failed to fetch Profile %s: %w", req.NamespacedName, err)
	}

	// limit all references to be in the namespace
	r.limitReferencesToNamespace(profile)

	profileScope, err := scope.NewProfileScope(scope.ProfileScopeParams{
		Client:         r.Client,
		Logger:         logger,
		Profile:        profile,
		ControllerName: "profile",
	})
	if err != nil {
		logger.Error(err, "Failed to create profileScope")
		return reconcile.Result{}, fmt.Errorf("unable to create profile scope for %s: %w", req.NamespacedName, err)
	}

	// Always close the scope when exiting this function so we can persist any Profile
	// changes.
	defer func() {
		if err := profileScope.Close(ctx); err != nil {
			reterr = err
		}
	}()

	// Pause stops changes from being propagated to clusters. It never blocks the deletion of
	// the Profile, otherwise the finalizer would never be removed.
	if isProfilePaused(profileScope) && profile.DeletionTimestamp.IsZero() {
		logger.V(logs.LogInfo).Info("profile is paused. Skip reconciliation")
		profileScope.GetStatus().ReconciliationSuspended = true
		suspensionReason := "Profile is paused"
		profileScope.GetStatus().SuspensionReason = &suspensionReason
		return reconcile.Result{}, nil
	}

	profileScope.GetStatus().ReconciliationSuspended = false
	profileScope.GetStatus().SuspensionReason = nil

	// Handle deleted profile
	if !profile.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, profileScope), nil
	}

	// Handle non-deleted profile
	return r.reconcileNormal(ctx, profileScope), nil
}

func (r *ProfileReconciler) reconcileDelete(
	ctx context.Context,
	profileScope *scope.ProfileScope) reconcile.Result {

	logger := profileScope.Logger
	logger.V(logs.LogDebug).Info("Reconciling Profile delete")

	if err := reconcileDeleteCommon(ctx, r.Client, profileScope,
		configv1beta1.ProfileFinalizer, logger); err != nil {
		var waitErr *WaitingForPausedClustersError
		if errors.As(err, &waitErr) {
			logger.V(logs.LogInfo).Info(waitErr.Error())
			// ClusterSummaries are removed only once clusters are unpaused. Be notified when that happens.
			r.trackClusters(profileScope, waitErr.Clusters)
			return reconcile.Result{RequeueAfter: pausedClustersRequeueAfter}
		}
		return reconcile.Result{RequeueAfter: deleteRequeueAfter}
	}

	r.cleanMaps(profileScope)
	clearProfileMetrics(configv1beta1.ProfileKind, profileScope.Profile.GetNamespace(), profileScope.Profile.GetName(),
		logger)

	logger.V(logs.LogDebug).Info("Reconcile delete success")
	return reconcile.Result{}
}

func (r *ProfileReconciler) reconcileNormal(
	ctx context.Context,
	profileScope *scope.ProfileScope) reconcile.Result {

	logger := profileScope.Logger
	logger.V(logs.LogDebug).Info("Reconciling Profile")

	if !controllerutil.ContainsFinalizer(profileScope.Profile, configv1beta1.ProfileFinalizer) {
		if err := addFinalizer(ctx, profileScope, configv1beta1.ProfileFinalizer); err != nil {
			return reconcile.Result{RequeueAfter: normalRequeueAfter}
		}
	}

	depManager, err := dependencymanager.GetManagerInstance()
	if err != nil {
		return reconcile.Result{RequeueAfter: normalRequeueAfter}
	}

	// Limit the search of matching cluster to the Profile namespace
	matchingCluster, err := getMatchingClusters(ctx, r.Client, profileScope.Profile.GetNamespace(),
		profileScope.GetSelector(), profileScope.GetSpec().ClusterRefs, logger)
	if err != nil {
		return reconcile.Result{RequeueAfter: normalRequeueAfter}
	}

	// Get all clusters from referenced Sets
	clusterSetClusters, err := r.getClustersFromSets(ctx, profileScope.Namespace(), profileScope.Profile.GetName(),
		profileScope.GetSpec().SetRefs, logger)
	if err != nil {
		if errors.Is(err, errAssignmentPending) {
			return r.waitForAssignment(profileScope, err)
		}
		return reconcile.Result{RequeueAfter: normalRequeueAfter}
	}
	r.assignmentWaits.reset(configv1beta1.ProfileKind, profileScope.Namespace(), profileScope.Profile.GetName())
	matchingCluster = append(matchingCluster, clusterSetClusters...)

	// Get all clusters where deployment is required based on dependent ClusterProfile instances
	profileRef := getKeyFromObject(r.Scheme, profileScope.Profile)
	depClusters := depManager.GetClusterDeployments(profileRef)
	matchingCluster = append(matchingCluster, depClusters...)

	matchingClusters := removeDuplicates(matchingCluster)
	matchingClusters, err = restrictClustersToServiceAccount(ctx, profileScope.GetSpec().RestrictToAccessibleClusters,
		profileScope.Profile.GetNamespace(), profileScope.Profile.GetLabels(), matchingClusters, logger)
	if err != nil {
		return reconcile.Result{RequeueAfter: normalRequeueAfter}
	}
	profileScope.SetMatchingClusterRefs(matchingClusters)
	trackMatchingClusters(configv1beta1.ProfileKind, profileScope.Profile.GetNamespace(), profileScope.Profile.GetName(),
		len(matchingClusters), logger)

	r.updateMaps(profileScope)

	if err := reconcileNormalCommon(ctx, r.Client, profileScope, logger); err != nil {
		return reconcile.Result{RequeueAfter: normalRequeueAfter}
	}

	logger.V(logs.LogDebug).Info("Reconcile success")
	return getClusterAccessReconcileResult(profileScope.GetSpec().RestrictToAccessibleClusters)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ProfileReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c, err := ctrl.NewControllerManagedBy(mgr).
		For(&configv1beta1.Profile{}, builder.WithPredicates(
			predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.LabelChangedPredicate{},
				predicate.AnnotationChangedPredicate{},
				DependenciesHashChangedPredicate{},
			),
		)).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: r.ConcurrentReconciles,
		}).
		Watches(&libsveltosv1beta1.Set{},
			consumersSetEventHandler(r.requeueProfileForSet),
			builder.WithPredicates(
				SetPredicates(mgr.GetLogger().WithValues("predicate", "setpredicate")),
			),
		).
		Watches(&libsveltosv1beta1.SveltosCluster{},
			handler.EnqueueRequestsFromMapFunc(r.requeueProfileForSveltosCluster),
			builder.WithPredicates(
				predicates.SveltosClusterPredicates(mgr.GetLogger().WithValues("predicate", "sveltosclusterpredicate")),
			),
		).
		Build(r)
	if err != nil {
		return errors.Wrap(err, "error creating controller")
	}

	// At this point we don't know yet whether CAPI is present in the cluster.
	// Later on, in main, we detect that and if CAPI is present WatchForCAPI will be invoked.

	r.ctrl = c

	return nil
}

func (r *ProfileReconciler) WatchForCAPI(mgr ctrl.Manager, c controller.Controller) error {
	sourceCluster := source.Kind[*clusterv1.Cluster](
		mgr.GetCache(),
		&clusterv1.Cluster{},
		handler.TypedEnqueueRequestsFromMapFunc(r.requeueProfileForCluster),
		predicates.ClusterPredicate{Logger: mgr.GetLogger().WithValues("predicate", "clusterpredicate")},
	)

	// When cluster-api cluster changes, according to ClusterPredicates,
	// one or more ClusterProfiles need to be reconciled.
	if err := c.Watch(sourceCluster); err != nil {
		return err
	}

	return nil
}

func (r *ProfileReconciler) limitReferencesToNamespace(profile *configv1beta1.Profile) {
	limitSpecReferencesToNamespace(&profile.Spec, profile.Namespace)
}

// limitSpecReferencesToNamespace resets every reference to a management-cluster ConfigMap/Secret
// (and other similarly namespaced references) within spec so each one stays within namespace.
//
// Profile.Spec and ClusterSummary.Spec.ClusterProfileSpec are both the same underlying Spec type:
// this is shared by the Profile reconciler, which pins a tenant Profile's own references to its
// namespace before any ClusterSummary is created from it, and by isProfileClusterSummaryValid,
// which checks that a ClusterSummary owned by a Profile is still pinned the same way.
func limitSpecReferencesToNamespace(spec *configv1beta1.Spec, namespace string) {
	for i := range spec.ClusterRefs {
		spec.ClusterRefs[i].Namespace = namespace
	}

	for i := range spec.PolicyRefs {
		spec.PolicyRefs[i].Namespace = namespace
		if spec.PolicyRefs[i].RemoteURL != nil &&
			spec.PolicyRefs[i].RemoteURL.SecretRef != nil {

			spec.PolicyRefs[i].RemoteURL.SecretRef.Namespace = namespace
		}
	}

	for i := range spec.KustomizationRefs {
		spec.KustomizationRefs[i].Namespace = namespace
		limitKustomizationRefsToNamespace(namespace, &spec.KustomizationRefs[i])
	}

	for i := range spec.HelmCharts {
		hc := &spec.HelmCharts[i]
		hc.RepositoryURL = limitFluxRepositoryURLToNamespace(hc, namespace)
		if hc.RegistryCredentialsConfig != nil {
			if hc.RegistryCredentialsConfig.CredentialsSecretRef != nil {
				hc.RegistryCredentialsConfig.CredentialsSecretRef.Namespace = namespace
			}
			if hc.RegistryCredentialsConfig.CASecretRef != nil {
				hc.RegistryCredentialsConfig.CASecretRef.Namespace = namespace
			}
		}
		for j := range hc.ValuesFrom {
			hc.ValuesFrom[j].Namespace = namespace
		}
		if hc.SignatureVerification != nil && hc.SignatureVerification.SecretRef != nil {
			hc.SignatureVerification.SecretRef.Namespace = namespace
		}
		if hc.ProvenanceVerification != nil {
			hc.ProvenanceVerification.KeyringSecretRef.Namespace = namespace
		}
	}

	for i := range spec.PatchesFrom {
		spec.PatchesFrom[i].Namespace = namespace
	}

	for i := range spec.TemplateResourceRefs {
		spec.TemplateResourceRefs[i].Resource.Namespace = namespace
	}

	limitJobChecksToNamespace(namespace, spec.PreDeployChecks)
	limitJobChecksToNamespace(namespace, spec.ValidateHealths)
	limitJobChecksToNamespace(namespace, spec.PreDeleteChecks)
	limitJobChecksToNamespace(namespace, spec.PostDeleteChecks)
}

// limitJobChecksToNamespace resets the namespace of the ConfigMap/Secret referenced
// by each JobCheck. The Job manifest is read from the management cluster.
// Other Namespace fields in ValidateHealth refer to resources in the managed cluster
// and are left untouched.
func limitJobChecksToNamespace(namespace string, checks []libsveltosv1beta1.ValidateHealth) {
	for i := range checks {
		if checks[i].JobCheck != nil {
			checks[i].JobCheck.JobRef.Namespace = namespace
		}
	}
}

// limitKustomizationRefsToNamespace reset Namespace of all ConfigMap/Secret
// instances referenced by kustomizationRef.
func limitKustomizationRefsToNamespace(namespace string, kustomizationRef *configv1beta1.KustomizationRef) {
	for i := range kustomizationRef.ValuesFrom {
		kustomizationRef.ValuesFrom[i].Namespace = namespace
	}

	if kustomizationRef.RemoteURL != nil && kustomizationRef.RemoteURL.SecretRef != nil {
		kustomizationRef.RemoteURL.SecretRef.Namespace = namespace
	}
}

// limitFluxRepositoryURLToNamespace returns the HelmChart RepositoryURL with the Flux source namespace
// set to namespace. A RepositoryURL referencing a Flux source has format
// <sourceKind>://<sourceNamespace>/<sourceName>/<sourcePath>: the source is a management cluster
// resource, so a Profile can only reference one in its own namespace.
// Any other RepositoryURL (HTTP or OCI registry) is returned unchanged.
func limitFluxRepositoryURLToNamespace(hc *configv1beta1.HelmChart, namespace string) string {
	if !isReferencingFluxSource(hc) {
		return hc.RepositoryURL
	}

	const urlParts = 2
	scheme, remaining, found := strings.Cut(hc.RepositoryURL, "://")
	if !found {
		return hc.RepositoryURL
	}

	parts := strings.SplitN(remaining, "/", urlParts)
	if len(parts) != urlParts {
		// Not a valid Flux source reference. It is rejected when the source is resolved.
		return hc.RepositoryURL
	}

	return fmt.Sprintf("%s://%s/%s", scheme, namespace, parts[1])
}

// isProfileClusterSummaryValid reports whether a ClusterSummary owned by a Profile is exactly
// what the Profile reconciler would have produced for it: ClusterNamespace matches the
// ClusterSummary's own namespace, and ClusterProfileSpec has every reference already pinned to
// that namespace. A ClusterSummary failing this check was not created by the Profile reconciler
// as intended - for instance a forged ClusterSummary whose templateResourceRefs/policyRefs/etc
// point at another tenant's namespace - and must not be deployed with the controller's own
// rights.
func isProfileClusterSummaryValid(clusterSummary *configv1beta1.ClusterSummary) bool {
	if clusterSummary.Spec.ClusterNamespace != clusterSummary.Namespace {
		return false
	}

	pinnedSpec := clusterSummary.Spec.ClusterProfileSpec.DeepCopy()
	limitSpecReferencesToNamespace(pinnedSpec, clusterSummary.Namespace)

	return reflect.DeepEqual(pinnedSpec, &clusterSummary.Spec.ClusterProfileSpec)
}

func (r *ProfileReconciler) cleanMaps(profileScope *scope.ProfileScope) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	profileInfo := getKeyFromObject(r.Scheme, profileScope.Profile)

	delete(r.Profiles, *profileInfo)

	// ClusterMap contains for each cluster, set of Profiles matching
	// that cluster. Remove Profile from this map
	for i := range r.ClusterMap {
		profileSet := r.ClusterMap[i]
		profileSet.Erase(profileInfo)
	}

	// SetMap contains for each set, list of Profiles referencing
	// such Set. Remove ClusterProfile from this map
	for i := range r.SetMap {
		profileSet := r.SetMap[i]
		profileSet.Erase(profileInfo)
	}
}

// trackClusters makes sure Profile is reconciled when any of the clusters changes.
// updateMaps does this for the matching clusters, but it is not called for a Profile being
// deleted (for instance after a restart): a Profile waiting for paused clusters would not
// be reconciled when those clusters are unpaused.
func (r *ProfileReconciler) trackClusters(profileScope *scope.ProfileScope, clusters []corev1.ObjectReference) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	profileInfo := getKeyFromObject(r.Scheme, profileScope.Profile)

	for i := range clusters {
		getConsumersForEntry(r.ClusterMap, &clusters[i]).Insert(profileInfo)
	}
}

func (r *ProfileReconciler) updateMaps(profileScope *scope.ProfileScope) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	profileInfo := getKeyFromObject(r.Scheme, profileScope.Profile)

	for k, l := range r.ClusterMap {
		l.Erase(profileInfo)
		if l.Len() == 0 {
			delete(r.ClusterMap, k)
		}
	}

	// For each currently matching Cluster, add Profile as consumer
	for i := range profileScope.GetStatus().MatchingClusterRefs {
		cluster := profileScope.GetStatus().MatchingClusterRefs[i]
		clusterInfo := &corev1.ObjectReference{Namespace: cluster.Namespace, Name: cluster.Name,
			Kind: cluster.Kind, APIVersion: cluster.APIVersion}
		getConsumersForEntry(r.ClusterMap, clusterInfo).Insert(profileInfo)
	}

	for k, l := range r.SetMap {
		l.Erase(profileInfo)
		if l.Len() == 0 {
			delete(r.SetMap, k)
		}
	}

	// For each referenced Set, add Profile as consumer
	for i := range profileScope.GetSpec().SetRefs {
		set := profileScope.GetSpec().SetRefs[i]
		setInfo := &corev1.ObjectReference{Namespace: profileScope.Namespace(), Name: set,
			Kind: libsveltosv1beta1.SetKind, APIVersion: libsveltosv1beta1.GroupVersion.String()}
		getConsumersForEntry(r.SetMap, setInfo).Insert(profileInfo)
	}

	r.Profiles[*profileInfo] = profileScope.GetSpec().ClusterSelector
}

func (r *ProfileReconciler) GetController() controller.Controller {
	return r.ctrl
}

// waitForAssignment is invoked when a referenced Set has not assigned clusters to this
// Profile yet. Nothing is changed in the clusters: the Profile is registered as consumer, so the
// Set status change reconciles it, and requeued shortly as a safety net.
func (r *ProfileReconciler) waitForAssignment(profileScope *scope.ProfileScope,
	err error) reconcile.Result {

	waits := r.assignmentWaits.recordWait(configv1beta1.ProfileKind, profileScope.Namespace(),
		profileScope.Profile.GetName())
	logAssignmentPending(waits, err, profileScope.Logger)

	r.updateMaps(profileScope)

	return reconcile.Result{RequeueAfter: assignmentPendingRequeueAfter}
}

// getClustersFromSets returns the clusters selected by the referenced Sets for the Profile named
// profileName. It returns errAssignmentPending when a Set with the Spread policy has not
// processed the Profile yet.
func (r *ProfileReconciler) getClustersFromSets(ctx context.Context, namespace, profileName string,
	setRefs []string, logger logr.Logger) ([]corev1.ObjectReference, error) {

	clusters := make([]corev1.ObjectReference, 0)
	for i := range setRefs {
		set := &libsveltosv1beta1.Set{}
		if err := r.Get(ctx,
			types.NamespacedName{Namespace: namespace, Name: setRefs[i]},
			set); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to get set %s/%s",
				namespace, setRefs[i]))
			return nil, err
		}

		assigned, err := getAssignedClusters(&set.Spec, &set.Status,
			configv1beta1.ProfileKind, namespace, profileName)
		if err != nil {
			return nil, fmt.Errorf("set %s/%s: %w", namespace, setRefs[i], err)
		}
		clusters = append(clusters, assigned...)
	}

	return clusters, nil
}
