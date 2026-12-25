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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/dariubs/percent"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/addon-controller/controllers/dependencymanager"
	"github.com/projectsveltos/addon-controller/lib/clusterops"
	"github.com/projectsveltos/addon-controller/pkg/scope"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

func getMatchingClusters(ctx context.Context, c client.Client, namespace string, clusterSelector *metav1.LabelSelector,
	clusterRefs []corev1.ObjectReference, logger logr.Logger) ([]corev1.ObjectReference, error) {

	var matchingCluster []corev1.ObjectReference
	if clusterSelector != nil {
		var err error
		matchingCluster, err = clusterproxy.GetMatchingClusters(ctx, c, clusterSelector, namespace,
			getCAPIOnboardAnnotation(), logger)
		if err != nil {
			return nil, err
		}
	}

	matchingCluster = append(matchingCluster, clusterRefs...)

	return matchingCluster, nil
}

var (
	// errClusterSummariesStillPresent is returned when ClusterSummaries that must be removed are still present
	errClusterSummariesStillPresent = errors.New("clusterSummaries still present")
)

// WaitingForPausedClustersError is returned when a ClusterProfile/Profile being deleted cannot make
// progress because all the ClusterSummaries still present are for paused clusters.
// Those ClusterSummaries are removed only once the clusters are unpaused.
type WaitingForPausedClustersError struct {
	Clusters []corev1.ObjectReference
}

func (e *WaitingForPausedClustersError) Error() string {
	names := make([]string, len(e.Clusters))
	for i := range e.Clusters {
		names[i] = fmt.Sprintf("%s/%s", e.Clusters[i].Namespace, e.Clusters[i].Name)
	}
	return fmt.Sprintf("waiting for paused clusters %s to be unpaused before ClusterSummaries can be removed",
		strings.Join(names, ", "))
}

// getClusterSummaryListOptions returns the options to list all ClusterSummaries created by a
// ClusterProfile/Profile instance
func getClusterSummaryListOptions(profileScope *scope.ProfileScope) []client.ListOption {
	listOptions := []client.ListOption{}

	// The current Kind being processed (ClusterProfile or Profile)
	currentKind := profileScope.GetKind()

	// Determine labels based on Kind
	switch currentKind {
	case configv1beta1.ClusterProfileKind:
		listOptions = append(listOptions, client.MatchingLabels{clusterops.ClusterProfileLabelName: profileScope.Name()})
	case configv1beta1.ProfileKind: // Explicitly check for ProfileKind
		listOptions = append(listOptions,
			client.MatchingLabels{clusterops.ProfileLabelName: profileScope.Name()},
			// Only Profile (namespaced) requires a namespace match. ClusterProfile (cluster-scoped) does not.
			client.InNamespace(profileScope.Profile.GetNamespace()))
	}

	return listOptions
}

// getPausedClustersBlockingDeletion returns the clusters for which a ClusterSummary created by
// ClusterProfile/Profile is still present, when all of them are paused. A ClusterSummary for a paused
// cluster is not removed until the cluster is unpaused, so there is nothing to do till then.
// Returns nil if there is no ClusterSummary left, or if at least one of them is for a cluster that is not paused.
func getPausedClustersBlockingDeletion(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
) ([]corev1.ObjectReference, error) {

	clusterSummaryList := &configv1beta1.ClusterSummaryList{}
	if err := c.List(ctx, clusterSummaryList, getClusterSummaryListOptions(profileScope)...); err != nil {
		return nil, err
	}

	pausedClusters := make([]corev1.ObjectReference, 0, len(clusterSummaryList.Items))
	for i := range clusterSummaryList.Items {
		cs := &clusterSummaryList.Items[i]

		isPaused, err := clusterproxy.IsClusterPaused(ctx, c, cs.Spec.ClusterNamespace, cs.Spec.ClusterName,
			cs.Spec.ClusterType)
		if err != nil {
			if apierrors.IsNotFound(err) {
				// Cluster is gone: its ClusterSummary is removed without waiting for anything
				return nil, nil
			}
			return nil, err
		}
		if !isPaused {
			return nil, nil
		}

		pausedClusters = append(pausedClusters, *getClusterObjectReferenceFromClusterSummary(cs))
	}

	return pausedClusters, nil
}

// getWaitingForPausedClustersError returns a WaitingForPausedClustersError when the ClusterSummaries still
// present are all for paused clusters. Returns nil otherwise, in which case the caller keeps reconciling.
func getWaitingForPausedClustersError(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	logger logr.Logger) error {

	pausedClusters, err := getPausedClustersBlockingDeletion(ctx, c, profileScope)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to verify if clusters are paused: %v", err))
		return nil
	}

	if len(pausedClusters) == 0 {
		return nil
	}

	return &WaitingForPausedClustersError{Clusters: pausedClusters}
}

// allClusterSummariesGone returns true if all ClusterSummaries owned by a
// ClusterProfile/Profile instances are gone.
func allClusterSummariesGone(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) bool {
	clusterSummaryList := &configv1beta1.ClusterSummaryList{}
	if err := c.List(ctx, clusterSummaryList, getClusterSummaryListOptions(profileScope)...); err != nil {
		profileScope.V(logs.LogInfo).Info(fmt.Sprintf("failed to list clustersummaries. err %v", err))
		return false
	}

	if len(clusterSummaryList.Items) > 0 {
		profileScope.V(logs.LogInfo).Info("not all clusterSummaries are gone")
	}
	return len(clusterSummaryList.Items) == 0
}

// canRemoveFinalizer returns true if there is no ClusterSummary left created by this
// ClusterProfile/Profile instance
func canRemoveFinalizer(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) bool {
	return allClusterSummariesGone(ctx, c, profileScope)
}

// ClusterConfigurations
// - Name depends just on Cluster name
// - Each ClusterProfile/Profile matching corresponding Cluster and deploying add-ons/applications
//   is added as OwnerReference

// updateClusterConfigurationProfileResources adds a section for ClusterProfile/Profile
// in clusterConfiguration Status.(Cluster)ProfileResources
func updateClusterConfigurationProfileResources(ctx context.Context, c client.Client,
	profile client.Object, clusterConfiguration *configv1beta1.ClusterConfiguration) error {

	profileKind := profile.GetObjectKind().GroupVersionKind().Kind
	fetch := clusterConfigurationFetcher(ctx, c, clusterConfiguration)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentClusterConfiguration, err := fetch()
		if err != nil {
			return err
		}

		if profileKind == configv1beta1.ClusterProfileKind {
			for i := range currentClusterConfiguration.Status.ClusterProfileResources {
				cpr := &currentClusterConfiguration.Status.ClusterProfileResources[i]
				if cpr.ClusterProfileName == profile.GetName() {
					return nil
				}
			}
			currentClusterConfiguration.Status.ClusterProfileResources = append(
				currentClusterConfiguration.Status.ClusterProfileResources,
				configv1beta1.ClusterProfileResource{
					ClusterProfileName: profile.GetName(),
				})
		} else {
			for i := range currentClusterConfiguration.Status.ProfileResources {
				cpr := &currentClusterConfiguration.Status.ProfileResources[i]
				if cpr.ProfileName == profile.GetName() {
					return nil
				}
			}
			currentClusterConfiguration.Status.ProfileResources = append(
				currentClusterConfiguration.Status.ProfileResources,
				configv1beta1.ProfileResource{
					ProfileName: profile.GetName(),
				})
		}

		return c.Status().Update(ctx, currentClusterConfiguration)
	})
	return err
}

// clusterConfigurationFetcher returns a function that supplies a ClusterConfiguration to a
// retry.RetryOnConflict closure: the first call returns the already-known-fresh clusterConfiguration
// (e.g. the object a preceding Create just returned), avoiding a cached Get that can still return
// NotFound right after the object was created (the informer cache may not have observed it yet).
// Any subsequent call (a retry following a genuine Conflict) fetches the latest version instead,
// since at that point a fresh copy is actually needed.
func clusterConfigurationFetcher(ctx context.Context, c client.Client,
	clusterConfiguration *configv1beta1.ClusterConfiguration) func() (*configv1beta1.ClusterConfiguration, error) {

	first := true
	return func() (*configv1beta1.ClusterConfiguration, error) {
		if first {
			first = false
			return clusterConfiguration, nil
		}
		return getClusterConfiguration(ctx, c, clusterConfiguration.Namespace, clusterConfiguration.Name)
	}
}

// updateClusterConfigurationOwnerReferences adds profile as owner of ClusterConfiguration
func updateClusterConfigurationOwnerReferences(ctx context.Context, c client.Client,
	profile client.Object, clusterConfiguration *configv1beta1.ClusterConfiguration) error {

	targetGK := schema.GroupKind{
		Group: configv1beta1.GroupVersion.Group,
		Kind:  profile.GetObjectKind().GroupVersionKind().Kind,
	}

	if util.IsOwnedByObject(clusterConfiguration, profile, targetGK) {
		return nil
	}

	ownerRef := metav1.OwnerReference{
		Kind:       profile.GetObjectKind().GroupVersionKind().Kind,
		UID:        profile.GetUID(),
		APIVersion: configv1beta1.GroupVersion.String(),
		Name:       profile.GetName(),
	}

	fetch := clusterConfigurationFetcher(ctx, c, clusterConfiguration)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentClusterConfiguration, err := fetch()
		if err != nil {
			return err
		}

		currentClusterConfiguration.OwnerReferences = util.EnsureOwnerRef(currentClusterConfiguration.OwnerReferences, ownerRef)
		return c.Update(ctx, currentClusterConfiguration)
	})

	return err
}

// updateClusterConfiguration updates if necessary ClusterConfiguration given a
// ClusterProfile/Profile and a matching Sveltos/Cluster.
// Update consists in:
// - adding ClusterProfile/Profile as one of OwnerReferences for ClusterConfiguration
// - adding a section in Status.(Cluster)ProfileResources for this (Cluster)Profile
func updateClusterConfigurationWithProfile(ctx context.Context, c client.Client, profile client.Object,
	clusterConfiguration *configv1beta1.ClusterConfiguration) error {

	err := updateClusterConfigurationOwnerReferences(ctx, c, profile, clusterConfiguration)
	if err != nil {
		return err
	}

	err = updateClusterConfigurationProfileResources(ctx, c, profile, clusterConfiguration)
	if err != nil {
		return err
	}

	return nil
}

// createClusterConfiguration creates ClusterConfiguration given a Sveltos/Cluster.
// If already existing, fetches and returns the existing one.
func createClusterConfiguration(ctx context.Context, c client.Client,
	cluster *corev1.ObjectReference) (*configv1beta1.ClusterConfiguration, error) {

	clusterConfigurationName := getClusterConfigurationName(cluster.Name, clusterproxy.GetClusterType(cluster))
	clusterConfiguration := &configv1beta1.ClusterConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cluster.Namespace,
			Name:      clusterConfigurationName,
			Labels: map[string]string{
				configv1beta1.ClusterNameLabel: cluster.Name,
				configv1beta1.ClusterTypeLabel: string(clusterproxy.GetClusterType(cluster)),
			},
		},
	}

	err := c.Create(ctx, clusterConfiguration)
	if err == nil {
		return clusterConfiguration, nil
	}

	if apierrors.IsAlreadyExists(err) {
		return getClusterConfiguration(ctx, c, cluster.Namespace, clusterConfigurationName)
	}

	return nil, err
}

const (
	maxParallelProfileOps = 16
)

// updateClusterConfigurations for each Sveltos/Cluster currently matching ClusterProfile/Profile:
// - creates corresponding ClusterConfiguration if one does not exist already
// - updates (eventually) corresponding ClusterConfiguration if one already exists
// Both create and update only add ClusterProfile/Profile as OwnerReference for ClusterConfiguration
func updateClusterConfigurations(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) error {
	refs := profileScope.GetStatus().MatchingClusterRefs
	if len(refs) <= 1 {
		for i := range refs {
			cluster := refs[i]

			clusterConfiguration, err := createClusterConfiguration(ctx, c, &cluster)
			if err != nil {
				profileScope.Error(err, fmt.Sprintf("failed to create ClusterConfiguration for cluster %s/%s",
					cluster.Namespace, cluster.Name))
				return err
			}
			if err := updateClusterConfigurationWithProfile(ctx, c, profileScope.Profile, clusterConfiguration); err != nil {
				profileScope.Error(err, fmt.Sprintf("failed to update ClusterConfiguration for cluster %s/%s",
					cluster.Namespace, cluster.Name))
				return err
			}
		}
		return nil
	}

	var g errgroup.Group
	g.SetLimit(maxParallelProfileOps)
	for i := range refs {
		cluster := refs[i]
		g.Go(func() error {
			clusterConfiguration, err := createClusterConfiguration(ctx, c, &cluster)
			if err != nil {
				profileScope.Error(err, fmt.Sprintf("failed to create ClusterConfiguration for cluster %s/%s",
					cluster.Namespace, cluster.Name))
				return err
			}
			if err := updateClusterConfigurationWithProfile(ctx, c, profileScope.Profile, clusterConfiguration); err != nil {
				profileScope.Error(err, fmt.Sprintf("failed to update ClusterConfiguration for cluster %s/%s",
					cluster.Namespace, cluster.Name))
				return err
			}
			return nil
		})
	}
	return g.Wait()
}

// cleanClusterConfigurations finds all ClusterConfigurations currently owned by ClusterProfile/Profile.
// For each such ClusterConfigurations, if corresponding Cluster is not a match anymore:
// - remove (Cluster)Profile as OwnerReference
// - if no more OwnerReferences are left, delete ClusterConfigurations
func cleanClusterConfigurations(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) error {
	clusterConfigurationList := &configv1beta1.ClusterConfigurationList{}

	listOptions := []client.ListOption{}
	if profileScope.Profile.GetObjectKind().GroupVersionKind().Kind == configv1beta1.ProfileKind {
		listOptions = append(listOptions,
			client.InNamespace(profileScope.Profile.GetNamespace()))
	}

	matchingClusterMap := make(map[string]bool)

	info := func(namespace, clusterConfigurationName string) string {
		return fmt.Sprintf("%s--%s", namespace, clusterConfigurationName)
	}

	for i := range profileScope.GetStatus().MatchingClusterRefs {
		ref := &profileScope.GetStatus().MatchingClusterRefs[i]
		matchingClusterMap[info(ref.Namespace, getClusterConfigurationName(ref.Name, clusterproxy.GetClusterType(ref)))] = true
	}

	err := c.List(ctx, clusterConfigurationList, listOptions...)
	if err != nil {
		return err
	}

	targetGK := schema.GroupKind{
		Group: configv1beta1.GroupVersion.Group,
		Kind:  profileScope.Profile.GetObjectKind().GroupVersionKind().Kind,
	}
	profileName := profileScope.Profile.GetName()
	isClusterProfile := targetGK.Kind == configv1beta1.ClusterProfileKind

	toClean := make([]*configv1beta1.ClusterConfiguration, 0)
	for i := range clusterConfigurationList.Items {
		cc := &clusterConfigurationList.Items[i]

		// If Sveltos/Cluster is still a match, continue (don't remove (Cluster)Profile as OwnerReference)
		if _, ok := matchingClusterMap[info(cc.Namespace, cc.Name)]; ok {
			continue
		}

		// In DryRun mode, keep the ClusterConfiguration intact so the ClusterSummary
		// reconciler can access it during DryRun reconciliation (e.g., ChartManager init).
		// Cleanup happens when the user commits the change and DryRun is disabled.
		if profileScope.IsDryRunSync() {
			continue
		}

		if !clusterConfigurationReferencesProfile(cc, profileScope.Profile, targetGK, profileName, isClusterProfile) {
			continue
		}

		toClean = append(toClean, cc)
	}

	if len(toClean) <= 1 {
		for _, cc := range toClean {
			err = cleanClusterConfiguration(ctx, c, profileScope.Profile, cc)
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		return nil
	}

	var g errgroup.Group
	g.SetLimit(maxParallelProfileOps)
	for _, cc := range toClean {
		target := cc
		g.Go(func() error {
			if cErr := cleanClusterConfiguration(ctx, c, profileScope.Profile, target); cErr != nil && !apierrors.IsNotFound(cErr) {
				return cErr
			}
			return nil
		})
	}
	return g.Wait()
}

func clusterConfigurationReferencesProfile(cc *configv1beta1.ClusterConfiguration,
	profile client.Object, targetGK schema.GroupKind, profileName string, isClusterProfile bool) bool {

	if util.IsOwnedByObject(cc, profile, targetGK) {
		return true
	}
	if isClusterProfile {
		for j := range cc.Status.ClusterProfileResources {
			if cc.Status.ClusterProfileResources[j].ClusterProfileName == profileName {
				return true
			}
		}
	} else {
		for j := range cc.Status.ProfileResources {
			if cc.Status.ProfileResources[j].ProfileName == profileName {
				return true
			}
		}
	}
	return false
}

func cleanClusterConfiguration(ctx context.Context, c client.Client, profile client.Object,
	clusterConfiguration *configv1beta1.ClusterConfiguration) error {

	// remove ClusterProfile/Profile as one of the ClusterConfiguration's owners
	err := cleanClusterConfigurationOwnerReferences(ctx, c, profile, clusterConfiguration)
	if err != nil {
		return err
	}

	// remove the section in ClusterConfiguration.Status.ProfileResource used for this ClusterProfile/Profile
	err = cleanClusterConfigurationProfileResources(ctx, c, profile, clusterConfiguration)
	if err != nil {
		return err
	}

	return nil
}

func cleanClusterConfigurationOwnerReferences(ctx context.Context, c client.Client, profile client.Object,
	clusterConfiguration *configv1beta1.ClusterConfiguration) error {

	ownerRef := metav1.OwnerReference{
		Kind:       profile.GetObjectKind().GroupVersionKind().Kind,
		UID:        profile.GetUID(),
		APIVersion: configv1beta1.GroupVersion.String(),
		Name:       profile.GetName(),
	}

	targetGK := schema.GroupKind{
		Group: configv1beta1.GroupVersion.Group,
		Kind:  profile.GetObjectKind().GroupVersionKind().Kind,
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentClusterConfiguration, err := getClusterConfiguration(ctx, c,
			clusterConfiguration.Namespace, clusterConfiguration.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		if !util.IsOwnedByObject(currentClusterConfiguration, profile, targetGK) {
			return nil
		}

		currentClusterConfiguration.OwnerReferences = util.RemoveOwnerRef(currentClusterConfiguration.OwnerReferences, ownerRef)
		if len(currentClusterConfiguration.OwnerReferences) == 0 {
			return c.Delete(ctx, currentClusterConfiguration)
		} else {
			return c.Update(ctx, currentClusterConfiguration)
		}
	})
}

func cleanClusterConfigurationProfileResources(ctx context.Context, c client.Client, profile client.Object,
	clusterConfiguration *configv1beta1.ClusterConfiguration) error {

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		currentClusterConfiguration, err := getClusterConfiguration(ctx, c,
			clusterConfiguration.Namespace, clusterConfiguration.Name)
		if err != nil {
			// If ClusterConfiguration is not found, nothing to do here.
			// ClusterConfiguration is removed if (Cluster)Profile was the last owner.
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		profileKind := profile.GetObjectKind().GroupVersionKind().Kind
		if profileKind == configv1beta1.ClusterProfileKind {
			return cleanClusterProfileResources(ctx, c, profile, currentClusterConfiguration)
		} else {
			return cleanProfileResources(ctx, c, profile, currentClusterConfiguration)
		}
	})
	return err
}

func cleanClusterProfileResources(ctx context.Context, c client.Client, profile client.Object,
	currentClusterConfiguration *configv1beta1.ClusterConfiguration) error {

	toBeUpdated := false

	for i := range currentClusterConfiguration.Status.ClusterProfileResources {
		cpr := &currentClusterConfiguration.Status.ClusterProfileResources[i]
		if cpr.ClusterProfileName != profile.GetName() {
			continue
		}
		// Order is not important. So move the element at index i with last one in order to avoid moving all elements.
		length := len(currentClusterConfiguration.Status.ClusterProfileResources)
		currentClusterConfiguration.Status.ClusterProfileResources[i] =
			currentClusterConfiguration.Status.ClusterProfileResources[length-1]
		currentClusterConfiguration.Status.ClusterProfileResources =
			currentClusterConfiguration.Status.ClusterProfileResources[:length-1]
		toBeUpdated = true
		break
	}

	if toBeUpdated {
		return c.Status().Update(ctx, currentClusterConfiguration)
	}
	return nil
}

func cleanProfileResources(ctx context.Context, c client.Client, profile client.Object,
	currentClusterConfiguration *configv1beta1.ClusterConfiguration) error {

	toBeUpdated := false

	for i := range currentClusterConfiguration.Status.ProfileResources {
		cpr := &currentClusterConfiguration.Status.ProfileResources[i]
		if cpr.ProfileName != profile.GetName() {
			continue
		}
		// Order is not important. So move the element at index i with last one in order to avoid moving all elements.
		length := len(currentClusterConfiguration.Status.ProfileResources)
		currentClusterConfiguration.Status.ProfileResources[i] =
			currentClusterConfiguration.Status.ProfileResources[length-1]
		currentClusterConfiguration.Status.ProfileResources =
			currentClusterConfiguration.Status.ProfileResources[:length-1]
		toBeUpdated = true
		break
	}

	if toBeUpdated {
		return c.Status().Update(ctx, currentClusterConfiguration)
	}
	return nil
}

// ClusterSummary
// - Name is based on cluster type/name and matching ClusterProfile/Profile type/name
// - Labels: * ClusterProfileLabelName or ProfileLabelName
//           * ClusterTypeLabel and ClusterNameLabel

// updateClusterSummary updates if necessary ClusterSummary given a ClusterProfile/Profile
// and a matching Sveltos/Cluster.
// If ClusterProfile/Profile Spec.SyncMode is set to one time, nothing will happen
func updateClusterSummary(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	clusterSummary *configv1beta1.ClusterSummary, cluster *corev1.ObjectReference,
) (*configv1beta1.ClusterSummary, error) {

	// The tenant identity is not part of the spec: it is always kept in sync, even in OneTime mode.
	// Otherwise a wrong identity could never be fixed on an existing ClusterSummary.
	if profileScope.IsOneTimeSync() {
		if !tenantLabelsChanged(profileScope.Profile.GetLabels(), clusterSummary.Labels) {
			return clusterSummary, nil
		}
		setTenantLabels(clusterSummary, profileScope.Profile.GetLabels())
		err := c.Update(ctx, clusterSummary)
		return clusterSummary, err
	}

	if isClusterSummaryUpToDate(profileScope, clusterSummary) {
		// Nothing has changed
		return clusterSummary, nil
	}

	annotations := getClusterSummaryAnnotations(profileScope.Profile.GetAnnotations(), clusterSummary.Annotations)
	clusterSummary.Annotations = annotations
	clusterSummary.Spec.ClusterProfileSpec = *profileScope.GetSpec()
	clusterSummary.Spec.ClusterType = clusterproxy.GetClusterType(cluster)
	addClusterSummaryLabels(clusterSummary, profileScope, cluster)
	err := c.Update(ctx, clusterSummary)
	return clusterSummary, err
}

// isClusterSummaryUpToDate returns true when updateClusterSummary has nothing to change: the ClusterSummary
// already holds the spec, the annotations and the tenant identity of the profile.
// In OneTime mode the spec is never synced, only the tenant identity is.
func isClusterSummaryUpToDate(profileScope *scope.ProfileScope, clusterSummary *configv1beta1.ClusterSummary) bool {
	if tenantLabelsChanged(profileScope.Profile.GetLabels(), clusterSummary.Labels) {
		return false
	}

	if profileScope.IsOneTimeSync() {
		return true
	}

	annotations := getClusterSummaryAnnotations(profileScope.Profile.GetAnnotations(), clusterSummary.Annotations)

	return reflect.DeepEqual(*profileScope.GetSpec(), clusterSummary.Spec.ClusterProfileSpec) &&
		stringMapsEqual(annotations, clusterSummary.Annotations)
}

// getClusterSummaryAnnotations returns the annotations a ClusterSummary must have given the annotations
// of the Profile/ClusterProfile that manages it. Profile annotations are copied (paused annotation might
// be set on ClusterProfile). The redeploy annotation is the exception: it can be set directly on a
// ClusterSummary to redeploy only that instance, so the ClusterSummary value is preserved unless the
// profile sets the annotation as well, in which case the profile value takes precedence.
func getClusterSummaryAnnotations(profileAnnotations, clusterSummaryAnnotations map[string]string,
) map[string]string {

	var annotations map[string]string
	if len(profileAnnotations) > 0 {
		annotations = make(map[string]string, len(profileAnnotations))
		for k, v := range profileAnnotations {
			annotations[k] = v
		}
	}

	if _, ok := annotations[configv1beta1.ProfileRedeployAnnotation]; ok {
		return annotations
	}

	if v, ok := clusterSummaryAnnotations[configv1beta1.ProfileRedeployAnnotation]; ok {
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[configv1beta1.ProfileRedeployAnnotation] = v
	}

	return annotations
}

func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func addClusterSummaryLabels(clusterSummary *configv1beta1.ClusterSummary, profileScope *scope.ProfileScope,
	cluster *corev1.ObjectReference) {

	if profileScope.Profile.GetObjectKind().GroupVersionKind().Kind == configv1beta1.ClusterProfileKind {
		deployer.AddLabel(clusterSummary, clusterops.ClusterProfileLabelName, profileScope.Name())
	} else {
		deployer.AddLabel(clusterSummary, clusterops.ProfileLabelName, profileScope.Name())
	}
	deployer.AddLabel(clusterSummary, configv1beta1.ClusterNameLabel, cluster.Name)
	if cluster.APIVersion == libsveltosv1beta1.GroupVersion.String() {
		deployer.AddLabel(clusterSummary, configv1beta1.ClusterTypeLabel, string(libsveltosv1beta1.ClusterTypeSveltos))
	} else {
		deployer.AddLabel(clusterSummary, configv1beta1.ClusterTypeLabel, string(libsveltosv1beta1.ClusterTypeCapi))
	}

	setTenantLabels(clusterSummary, profileScope.Profile.GetLabels())
}

// tenantLabelKeys are the labels carrying the identity (ServiceAccount) a ClusterProfile/Profile
// is deployed with.
func tenantLabelKeys() []string {
	return []string{
		libsveltosv1beta1.ServiceAccountNameLabel,
		libsveltosv1beta1.ServiceAccountNamespaceLabel,
	}
}

// tenantLabelsChanged returns true if the tenant labels differ between the two sets of labels.
// A label that is missing is different from a label set to an empty value.
func tenantLabelsChanged(currentLabels, expectedLabels map[string]string) bool {
	for _, key := range tenantLabelKeys() {
		currentValue, currentOk := currentLabels[key]
		expectedValue, expectedOk := expectedLabels[key]
		if currentOk != expectedOk || currentValue != expectedValue {
			return true
		}
	}

	return false
}

// setTenantLabels makes the tenant labels of the ClusterSummary identical to the ones of the
// ClusterProfile/Profile: a label missing on the ClusterProfile/Profile is removed.
func setTenantLabels(clusterSummary *configv1beta1.ClusterSummary, profileLabels map[string]string) {
	for _, key := range tenantLabelKeys() {
		if value, ok := profileLabels[key]; ok {
			deployer.AddLabel(clusterSummary, key, value)
		} else {
			delete(clusterSummary.Labels, key)
		}
	}
}

// createClusterSummary creates ClusterSummary given a ClusterProfile and a matching Sveltos/Cluster
func createClusterSummary(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	cluster *corev1.ObjectReference) error {

	clusterSummaryName := clusterops.GetClusterSummaryName(profileScope.GetKind(), profileScope.Name(),
		cluster.Name, cluster.APIVersion == libsveltosv1beta1.GroupVersion.String())

	clusterSummary := &configv1beta1.ClusterSummary{
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterSummaryName,
			Namespace: cluster.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: configv1beta1.GroupVersion.String(),
					Kind:       profileScope.Profile.GetObjectKind().GroupVersionKind().Kind,
					Name:       profileScope.Profile.GetName(),
					UID:        profileScope.Profile.GetUID(),
				},
			},
		},
		Spec: configv1beta1.ClusterSummarySpec{
			ClusterNamespace:   cluster.Namespace,
			ClusterName:        cluster.Name,
			ClusterProfileSpec: *profileScope.GetSpec(),
		},
	}

	clusterSummary.Spec.ClusterType = clusterproxy.GetClusterType(cluster)
	clusterSummary.Labels = maps.Clone(profileScope.Profile.GetLabels())
	addClusterSummaryLabels(clusterSummary, profileScope, cluster)
	// Copy annotation. Paused annotation might be set on ClusterProfile.
	clusterSummary.Annotations = maps.Clone(profileScope.Profile.GetAnnotations())
	// Only attach the finalizer atomically when tenant labels are valid; otherwise
	// reconcileDelete's blockOnInvalidTenantIdentity would wedge deletion.
	if validateClusterSummaryAdmin(clusterSummary) == nil {
		clusterSummary.Finalizers = []string{configv1beta1.ClusterSummaryFinalizer}
	}

	return c.Create(ctx, clusterSummary)
}

func updateClusterSummariesUnbounded(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) error {
	refs := profileScope.GetStatus().MatchingClusterRefs
	var (
		mu                            sync.Mutex
		firstErr                      error
		matchingClusterSummaryDeleted bool
		pausedClusters                []corev1.ObjectReference
	)
	emptyUpdating := &libsveltosset.Set{}
	runOne := func(cluster *corev1.ObjectReference) {
		logger := profileScope.WithValues("cluster",
			fmt.Sprintf("%s:%s/%s", cluster.Kind, cluster.Namespace, cluster.Name))
		outcome, err := updateClusterSummaryInstanceForCluster(ctx, c, cluster, profileScope,
			emptyUpdating, logger)
		if err != nil {
			var deletedErr *ClusterSummaryDeletedError
			if errors.As(err, &deletedErr) {
				mu.Lock()
				matchingClusterSummaryDeleted = true
				mu.Unlock()
				return
			}
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
			return
		}
		if outcome == updateDeferred {
			mu.Lock()
			pausedClusters = append(pausedClusters, *cluster)
			mu.Unlock()
		}
	}

	if len(refs) <= 1 {
		for i := range refs {
			runOne(&refs[i])
		}
	} else {
		var g errgroup.Group
		g.SetLimit(maxParallelProfileOps)
		for i := range refs {
			idx := i
			g.Go(func() error {
				runOne(&refs[idx])
				return nil
			})
		}
		_ = g.Wait()
	}

	if firstErr != nil {
		return firstErr
	}
	if matchingClusterSummaryDeleted {
		return fmt.Errorf("some clusterSummaries are being deleted. Must reconcile again")
	}
	if len(pausedClusters) > 0 {
		if err := updateClusterSummariesOfPausedClusters(ctx, c, profileScope, pausedClusters, emptyUpdating); err != nil {
			return err
		}
	}
	if len(profileScope.GetStatus().UpdatedClusters.Clusters) > 0 ||
		len(profileScope.GetStatus().UpdatingClusters.Clusters) > 0 ||
		len(profileScope.GetStatus().UpdatedClusters.Hash) > 0 ||
		len(profileScope.GetStatus().UpdatingClusters.Hash) > 0 {

		profileScope.GetStatus().UpdatedClusters = configv1beta1.Clusters{}
		profileScope.GetStatus().UpdatingClusters = configv1beta1.Clusters{}
	}
	return nil
}

// updateClusterSummaries for each Sveltos/Cluster currently matching ClusterProfile/Profile:
// - creates corresponding ClusterSummary if one does not exist already
// - updates (eventually) corresponding ClusterSummary if one already exists
// When MaxUpdate is set, ClusterSummaries of paused clusters are updated last: only once all ClusterSummaries
// of clusters that are not paused have been updated and are provisioned. A paused cluster is never programmed,
// so it does not take one of the MaxUpdate slots. Updating its ClusterSummary only makes the new configuration
// visible (ClusterSummary.Status.PendingFeatures), it does not deploy anything.
// Return an error if due to MaxUpdate not all ClusterSummaries are synced
func prepareMaxUpdateClusterLists(profileScope *scope.ProfileScope, currentHash []byte) {
	if !reflect.DeepEqual(profileScope.GetStatus().UpdatedClusters.Hash, currentHash) {
		profileScope.GetStatus().UpdatedClusters = configv1beta1.Clusters{
			Hash:     currentHash,
			Clusters: []corev1.ObjectReference{},
		}
	}
	// Remove clusters non matching anymore from UpdatedClusters and UpdatingClusters
	reviseUpdatedAndUpdatingClusters(profileScope)
}

func updateClusterSummaries(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) error {
	// Fast path when MaxUpdate is unset: skip rollout spec hashing & bookkeeping
	// and fan out ClusterSummary create/update calls concurrently across matching clusters.
	if profileScope.GetSpec().MaxUpdate == nil {
		return updateClusterSummariesUnbounded(ctx, c, profileScope)
	}
	currentHash := getProfileSpecHash(profileScope)

	prepareMaxUpdateClusterLists(profileScope, currentHash)

	if err := reviseUpdatingClusterList(ctx, c, profileScope, currentHash); err != nil {
		return err
	}

	updatedClusters, updatingClusters := getUpdatedAndUpdatingClusters(profileScope)

	matchingClusterSummaryDeleted := false

	skippedUpdate := false
	var pausedClusters []corev1.ObjectReference
	// Consider matchingCluster number and MaxUpdate, walk remaining matching clusters.  If more clusters can be
	// updated, update ClusterSummary and add it to UpdatingClusters
	for i := range profileScope.GetStatus().MatchingClusterRefs {
		cluster := &profileScope.GetStatus().MatchingClusterRefs[i]

		logger := profileScope.Logger
		logger = logger.WithValues("cluster", fmt.Sprintf("%s:%s/%s", cluster.Kind, cluster.Namespace, cluster.Name))

		if updatedClusters.Has(cluster) {
			logger.V(logs.LogDebug).Info("Cluster is already updated")
			continue
		}

		outcome, err := updateClusterSummaryInstanceForCluster(ctx, c, cluster, profileScope,
			updatingClusters, logger)
		if err != nil {
			var clusterSummaryDeletedError *ClusterSummaryDeletedError
			if errors.As(err, &clusterSummaryDeletedError) {
				matchingClusterSummaryDeleted = true
				continue
			}
			return err
		}

		if outcome == updateThrottled {
			skippedUpdate = true
			continue
		}

		// Nothing was done for this cluster: it must not hold one of the maxUpdate slots
		if outcome == updateIgnored {
			continue
		}

		// Cluster already runs this version of the profile: it is updated, it needs neither a slot nor to wait for one
		if outcome == updateUpToDate {
			updatedClusters.Insert(cluster)
			profileScope.GetStatus().UpdatedClusters.Clusters =
				append(profileScope.GetStatus().UpdatedClusters.Clusters, *cluster)
			continue
		}

		// Cluster is paused: its ClusterSummary is updated once all other clusters are done
		if outcome == updateDeferred {
			pausedClusters = append(pausedClusters, *cluster)
			continue
		}

		if !updatingClusters.Has(cluster) {
			updatingClusters.Insert(cluster)
			profileScope.GetStatus().UpdatingClusters.Clusters =
				append(profileScope.GetStatus().UpdatingClusters.Clusters,
					*cluster)
		}
	}

	profileScope.GetStatus().UpdatingClusters.Hash = currentHash

	if skippedUpdate {
		return fmt.Errorf("not all clusters updated yet. %d still being updated",
			len(profileScope.GetStatus().UpdatingClusters.Clusters))
	}

	// If one or more ClusterSummary instances are being deleted, reconcile.
	// We cannot update those while being deleted.
	if matchingClusterSummaryDeleted {
		return fmt.Errorf("some clusterSummaries are being deleted. Must reconcile again")
	}

	err := updateClusterSummariesOfPausedClusters(ctx, c, profileScope, pausedClusters, updatingClusters)
	if err != nil {
		return err
	}

	// If all ClusterSummaries have been updated, reset Updated and Updating
	profileScope.GetStatus().UpdatedClusters = configv1beta1.Clusters{}
	profileScope.GetStatus().UpdatingClusters = configv1beta1.Clusters{}

	return nil
}

// updateOutcome is what updateClusterSummaryInstanceForCluster did for a cluster
type updateOutcome int

const (
	// updateDone: the ClusterSummary was created or patched. The cluster counts as being updated.
	updateDone updateOutcome = iota

	// updateThrottled: maxUpdate clusters are already being updated. The cluster must wait.
	updateThrottled

	// updateIgnored: nothing was done for the cluster because it is not ready.
	// The cluster is not counted as being updated. ClusterProfile/Profile reconciles again when the
	// cluster changes.
	updateIgnored

	// updateUpToDate: the ClusterSummary of the cluster already holds this version of the profile and is
	// provisioned. Nothing is done for the cluster and it does not take one of the maxUpdate slots: without
	// this, once the rollout is over (lists are reset) every cluster would go through the slots again.
	updateUpToDate

	// updateDeferred: nothing was done for the cluster yet because it is paused and maxUpdate is set.
	// The cluster is not counted as being updated. Its ClusterSummary is updated once all the clusters
	// that are not paused have been updated and are provisioned.
	updateDeferred
)

func updateClusterSummaryInstanceForCluster(ctx context.Context, c client.Client, cluster *corev1.ObjectReference,
	profileScope *scope.ProfileScope, updatingClusters *libsveltosset.Set, logger logr.Logger,
) (updateOutcome, error) {

	ready, err := clusterproxy.IsClusterReadyToBeConfigured(ctx, c, cluster, logger)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return updateIgnored, nil
		}
		return updateDone, err
	}
	if !ready {
		logger.V(logs.LogDebug).Info("Cluster is not ready yet")
		return updateIgnored, nil
	}

	maxUpdate := getMaxUpdate(profileScope)

	if maxUpdate != 0 {
		upToDate, err := isClusterUpdated(ctx, c, cluster, profileScope)
		if err != nil {
			return updateDone, err
		}
		if upToDate {
			profileScope.ClearFailedClusters(cluster)
			return updateUpToDate, nil
		}

		// maxUpdate is set. A paused cluster is not programmed, so it must not take one of the maxUpdate slots.
		// Defer it and try to pick any non paused cluster
		isClusterPaused, err := clusterproxy.IsClusterPaused(ctx, c, cluster.Namespace,
			cluster.Name, clusterproxy.GetClusterType(cluster))
		if err != nil {
			logger.V(logs.LogDebug).Info(fmt.Sprintf("failed to verify if cluster is paused: %v", err))
			return updateDone, err
		}
		if isClusterPaused {
			// Profile will react to a cluster switching from paused to unpaused
			logger.V(logs.LogDebug).Info("Cluster is paused and maxUpdate is set. Defer this cluster.")
			return updateDeferred, nil
		}
	}

	// if maxUpdate is set no more than maxUpdate clusters can be updated in parallel by ClusterProfile
	if maxUpdate != 0 && !updatingClusters.Has(cluster) && updatingClusters.Len() >= int(maxUpdate) {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("Already %d being updating", updatingClusters.Len()))
		return updateThrottled, nil
	}

	// ClusterProfile does not look at whether Cluster is paused or not (when maxUpdate is not set).
	// If a Cluster exists and it is a match, ClusterSummary is created (and ClusterSummary.Spec kept in sync if mode is
	// continuous).
	// ClusterSummary won't program cluster in paused state.
	return updateDone, syncClusterSummary(ctx, c, profileScope, cluster, logger)
}

// isClusterUpdated returns true when the ClusterSummary of the cluster already holds the current version of
// the profile and is provisioned: there is nothing to roll out to the cluster.
func isClusterUpdated(ctx context.Context, c client.Client, cluster *corev1.ObjectReference,
	profileScope *scope.ProfileScope) (bool, error) {

	clusterSummary, err := clusterops.GetClusterSummary(ctx, c, profileScope.GetKind(), profileScope.Name(),
		cluster.Namespace, cluster.Name, clusterproxy.GetClusterType(cluster))
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	if !clusterSummary.DeletionTimestamp.IsZero() {
		return false, nil
	}

	return isClusterSummaryUpToDate(profileScope, clusterSummary) && isCluterSummaryProvisioned(clusterSummary), nil
}

// syncClusterSummary creates or updates the ClusterSummary for the cluster, and tracks whether it failed
func syncClusterSummary(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	cluster *corev1.ObjectReference, logger logr.Logger) error {

	err := patchClusterSummary(ctx, c, profileScope, cluster, logger)
	if err != nil {
		profileScope.SetFailedClusters(cluster, err)
	} else {
		profileScope.ClearFailedClusters(cluster)
	}
	return err
}

// updateClusterSummariesOfPausedClusters creates or updates the ClusterSummary of each paused cluster
// (only paused clusters deferred because maxUpdate is set are passed). This is done only once no other
// cluster is being updated, so the new configuration reaches clusters that are not paused first.
// The ClusterSummaries of paused clusters are not tracked in UpdatingClusters: nothing is deployed
// to them, so they would never be provisioned.
func updateClusterSummariesOfPausedClusters(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	pausedClusters []corev1.ObjectReference, updatingClusters *libsveltosset.Set) error {

	if len(pausedClusters) == 0 {
		return nil
	}

	if updatingClusters.Len() != 0 {
		return fmt.Errorf("%d clusters still being updated. Paused clusters are updated afterwards",
			updatingClusters.Len())
	}

	clusterSummaryDeleted := false
	for i := range pausedClusters {
		cluster := &pausedClusters[i]
		logger := profileScope.WithValues("cluster",
			fmt.Sprintf("%s:%s/%s", cluster.Kind, cluster.Namespace, cluster.Name))

		err := syncClusterSummary(ctx, c, profileScope, cluster, logger)
		if err != nil {
			var clusterSummaryDeletedError *ClusterSummaryDeletedError
			if errors.As(err, &clusterSummaryDeletedError) {
				clusterSummaryDeleted = true
				continue
			}
			return err
		}
	}

	if clusterSummaryDeleted {
		return fmt.Errorf("some clusterSummaries are being deleted. Must reconcile again")
	}

	return nil
}

func patchClusterSummary(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	cluster *corev1.ObjectReference, logger logr.Logger) error {

	// ClusterProfile does not look at whether Cluster is paused or not.
	// If a Cluster exists and it is a match, ClusterSummary is created (and ClusterSummary.Spec kept in sync if mode is
	// continuous).
	// ClusterSummary won't program cluster in paused state.
	cs, err := clusterops.GetClusterSummary(ctx, c, profileScope.GetKind(), profileScope.Name(), cluster.Namespace,
		cluster.Name, clusterproxy.GetClusterType(cluster))
	if err != nil {
		if apierrors.IsNotFound(err) {
			err = createClusterSummary(ctx, c, profileScope, cluster)
			if err != nil {
				logger.Error(err, "failed to create ClusterSummary")
				return err
			}
		} else {
			logger.Error(err, "failed to get ClusterSummary")
			return err
		}
	} else {
		if !cs.DeletionTimestamp.IsZero() {
			msg := fmt.Sprintf("ClusterSummary %s/%s being deleted", cs.Namespace, cs.Name)
			logger.V(logs.LogInfo).Info(msg)
			return &ClusterSummaryDeletedError{Message: msg}
		}

		_, err = updateClusterSummary(ctx, c, profileScope, cs, cluster)
		if err != nil {
			logger.Error(err, "failed to update ClusterSummary")
			return err
		}
	}

	return nil
}

// cleanClusterSummaries finds all ClusterSummary currently owned by ClusterProfile/Profile.
// For each such ClusterSummary, if corresponding Sveltos/Cluster is not a match anymore, deletes ClusterSummary
func cleanClusterSummaries(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) error {
	matching := make(map[string]bool)

	getClusterInfo := func(clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType) string {
		return fmt.Sprintf("%s-%s-%s", clusterType, clusterNamespace, clusterName)
	}

	for i := range profileScope.GetStatus().MatchingClusterRefs {
		reference := profileScope.GetStatus().MatchingClusterRefs[i]
		clusterName := getClusterInfo(reference.Namespace, reference.Name, clusterproxy.GetClusterType(&reference))
		matching[clusterName] = true
	}

	listOptions := []client.ListOption{}
	if profileScope.Profile.GetObjectKind().GroupVersionKind().Kind == configv1beta1.ClusterProfileKind {
		listOptions = append(listOptions, client.MatchingLabels{clusterops.ClusterProfileLabelName: profileScope.Name()})
	} else {
		listOptions = append(listOptions,
			client.MatchingLabels{clusterops.ProfileLabelName: profileScope.Name()},
			client.InNamespace(profileScope.Profile.GetNamespace()))
	}

	clusterSummaryList := &configv1beta1.ClusterSummaryList{}
	if err := c.List(ctx, clusterSummaryList, listOptions...); err != nil {
		return err
	}

	targetGK := schema.GroupKind{
		Group: configv1beta1.GroupVersion.Group,
		Kind:  profileScope.Profile.GetObjectKind().GroupVersionKind().Kind,
	}

	// Check if any ClusterSummary instance that needs to be removed is still present.
	// Fan out disjoint ClusterSummary deletes concurrently for fast fleet teardown.
	var (
		mu                    sync.Mutex
		foundClusterSummaries bool
	)

	processItem := func(cs *configv1beta1.ClusterSummary) error {
		found, err := cleanClusterSummaryItem(ctx, c, profileScope, cs, targetGK, matching, getClusterInfo)
		if found {
			mu.Lock()
			foundClusterSummaries = true
			mu.Unlock()
		}
		return err
	}

	if len(clusterSummaryList.Items) <= 1 {
		for i := range clusterSummaryList.Items {
			if err := processItem(&clusterSummaryList.Items[i]); err != nil {
				return err
			}
		}
	} else {
		var g errgroup.Group
		g.SetLimit(maxParallelProfileOps)
		for i := range clusterSummaryList.Items {
			cs := &clusterSummaryList.Items[i]
			g.Go(func() error {
				return processItem(cs)
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
	}

	if foundClusterSummaries {
		return errClusterSummariesStillPresent
	}
	return nil
}

func cleanClusterSummaryItem(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	cs *configv1beta1.ClusterSummary, targetGK schema.GroupKind, matching map[string]bool,
	getClusterInfo func(string, string, libsveltosv1beta1.ClusterType) string,
) (bool, error) {

	found := false
	if util.IsOwnedByObject(cs, profileScope.Profile, targetGK) {
		if _, ok := matching[getClusterInfo(cs.Spec.ClusterNamespace, cs.Spec.ClusterName, cs.Spec.ClusterType)]; !ok {
			clusterRef := getClusterObjectReferenceFromClusterSummary(cs)

			if profileScope.IsDryRunSync() {
				// In DryRun mode do not delete the ClusterSummary. Instead clear its
				// helmCharts/policyRefs/kustomizationRefs and set syncMode to DryRun so
				// that the next DryRun reconciliation shows all resources as being removed.
				// The ClusterSummary stays alive so that if the user reverts the selector
				// change there is no unnecessary undeploy+redeploy cycle.
				if err := clearClusterSummaryRefs(ctx, c, cs, profileScope.GetSpec().SyncMode); err != nil {
					profileScope.Error(err, fmt.Sprintf("failed to clear ClusterSummary refs for cluster %s/%s",
						cs.Namespace, cs.Name))
					return false, err
				}
				if err := createClusterReport(ctx, c, profileScope.Profile, clusterRef); err != nil {
					profileScope.Error(err, fmt.Sprintf("failed to create ClusterReport for cluster %s/%s",
						cs.Namespace, cs.Name))
					return false, err
				}
				return false, nil
			}

			currentClusterSummary, err := updateClusterSummary(ctx, c, profileScope, cs, clusterRef)
			if err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				profileScope.Error(err, fmt.Sprintf("failed to update ClusterSummary for cluster %s/%s",
					cs.Namespace, cs.Name))
				return false, err
			}

			found = true
			// Skip redundant DELETE RPCs when the ClusterSummary is already terminating.
			if currentClusterSummary.DeletionTimestamp.IsZero() {
				err = c.Delete(ctx, currentClusterSummary)
				if err != nil && !apierrors.IsNotFound(err) {
					profileScope.Error(err, fmt.Sprintf("failed to delete ClusterSummary for cluster %s/%s",
						cs.Namespace, cs.Name))
					return true, err
				}
			}
		}
	}
	return found, updateClusterSummarySyncMode(ctx, c, cs, profileScope.GetSpec().SyncMode)
}

// clearClusterSummaryRefs zeros out the deployable content of a ClusterSummary and sets its
// syncMode without deleting it. Used in DryRun mode when a cluster stops matching: the next
// DryRun reconciliation will report all resources as pending removal, while the ClusterSummary
// remains so it can be recovered cheaply if the selector is reverted.
func clearClusterSummaryRefs(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary, syncMode configv1beta1.SyncMode) error {

	cs := &configv1beta1.ClusterSummary{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name}, cs); err != nil {
		return err
	}

	if cs.Spec.ClusterProfileSpec.HelmCharts == nil &&
		cs.Spec.ClusterProfileSpec.PolicyRefs == nil &&
		cs.Spec.ClusterProfileSpec.KustomizationRefs == nil &&
		cs.Spec.ClusterProfileSpec.SyncMode == syncMode {

		return nil
	}

	cs.Spec.ClusterProfileSpec.HelmCharts = nil
	cs.Spec.ClusterProfileSpec.PolicyRefs = nil
	cs.Spec.ClusterProfileSpec.KustomizationRefs = nil
	cs.Spec.ClusterProfileSpec.SyncMode = syncMode
	return c.Update(ctx, cs)
}

func updateClusterSummarySyncMode(ctx context.Context, c client.Client,
	clusterSummary *configv1beta1.ClusterSummary, syncMode configv1beta1.SyncMode) error {

	if clusterSummary.Spec.ClusterProfileSpec.SyncMode == syncMode {
		return nil
	}

	currentClusterSummary := &configv1beta1.ClusterSummary{}
	err := c.Get(ctx,
		types.NamespacedName{Namespace: clusterSummary.Namespace, Name: clusterSummary.Name},
		currentClusterSummary)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	clusterSummary.Spec.ClusterProfileSpec.SyncMode = syncMode
	return c.Update(ctx, clusterSummary)
}

// ClusterReports

// updateClusterReports for each Sveltos/Cluster currently matching ClusterProfile/Profile:
// - if syncMode is DryRun, creates corresponding ClusterReport if one does not exist already;
// - if syncMode is DryRun, deletes ClusterReports for any Sveltos/Cluster not matching anymore;
// - if syncMode is not DryRun, deletes ClusterReports created by this ClusterProfile instance
func updateClusterReports(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) error {
	if profileScope.IsDryRunSync() {
		err := createClusterReports(ctx, c, profileScope)
		if err != nil {
			profileScope.Error(err, "failed to create ClusterReports")
			return err
		}
	} else {
		// delete all ClusterReports created by this ClusterProfile/Profile instance
		err := cleanClusterReports(ctx, c, profileScope)
		if err != nil {
			profileScope.Error(err, "failed to delete ClusterReports")
			return err
		}
	}

	return nil
}

// createClusterReports creates a ClusterReport for each matching Cluster
func createClusterReports(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) error {
	for i := range profileScope.GetStatus().MatchingClusterRefs {
		cluster := profileScope.GetStatus().MatchingClusterRefs[i]

		// Create ClusterReport if not already existing.
		err := createClusterReport(ctx, c, profileScope.Profile, &cluster)
		if err != nil {
			return err
		}
	}
	return nil
}

// createClusterReport creates ClusterReport given a Sveltos/Cluster.
// If already existing, return nil
func createClusterReport(ctx context.Context, c client.Client, profile client.Object,
	cluster *corev1.ObjectReference) error {

	clusterType := clusterproxy.GetClusterType(cluster)

	lbls := map[string]string{
		configv1beta1.ClusterNameLabel: cluster.Name,
		configv1beta1.ClusterTypeLabel: string(clusterproxy.GetClusterType(cluster)),
	}
	if profile.GetObjectKind().GroupVersionKind().Kind == configv1beta1.ClusterProfileKind {
		lbls[clusterops.ClusterProfileLabelName] = profile.GetName()
	} else {
		lbls[clusterops.ProfileLabelName] = profile.GetName()
	}

	clusterReport := &configv1beta1.ClusterReport{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: cluster.Namespace,
			Name: clusterops.GetClusterReportName(profile.GetObjectKind().GroupVersionKind().Kind, profile.GetName(),
				cluster.Name, clusterType),
			Labels: lbls,
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind:       profile.GetObjectKind().GroupVersionKind().Kind,
					UID:        profile.GetUID(),
					APIVersion: configv1beta1.GroupVersion.String(),
					Name:       profile.GetName(),
				},
			},
		},
		Spec: configv1beta1.ClusterReportSpec{
			ClusterNamespace: cluster.Namespace,
			ClusterName:      cluster.Name,
		},
	}

	err := c.Create(ctx, clusterReport)
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
	}

	return err
}

// cleanClusterReports deletes ClusterReports created by this ClusterProfile/Profile instance.
func cleanClusterReports(ctx context.Context, c client.Client, profileScope *scope.ProfileScope) error {
	listOptions := []client.ListOption{}

	if profileScope.IsDryRunSync() {
		return nil
	}

	if profileScope.GetKind() == configv1beta1.ClusterProfileKind {
		listOptions = append(listOptions, client.MatchingLabels{clusterops.ClusterProfileLabelName: profileScope.Name()})
	} else {
		listOptions = append(listOptions,
			client.MatchingLabels{clusterops.ProfileLabelName: profileScope.Name()},
			client.InNamespace(profileScope.Namespace()))
	}

	clusterReportList := &configv1beta1.ClusterReportList{}
	err := c.List(ctx, clusterReportList, listOptions...)
	if err != nil {
		return err
	}

	if len(clusterReportList.Items) <= 1 {
		for i := range clusterReportList.Items {
			cr := &clusterReportList.Items[i]
			if err = c.Delete(ctx, cr); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		return nil
	}

	var g errgroup.Group
	g.SetLimit(maxParallelProfileOps)
	for i := range clusterReportList.Items {
		cr := &clusterReportList.Items[i]
		g.Go(func() error {
			if dErr := c.Delete(ctx, cr); dErr != nil && !apierrors.IsNotFound(dErr) {
				return dErr
			}
			return nil
		})
	}
	return g.Wait()
}

// getProfileSpecHash returns hash of current clusterProfile/Profile Spec.
// All slice fields are sorted before marshaling so the hash is stable
// regardless of the order in which items appear in the original spec.
func getProfileSpecHash(profileScope *scope.ProfileScope) []byte {
	h := sha256.New()

	specCopy := *profileScope.GetSpec()
	specCopy.HelmCharts = getSortedHelmCharts(specCopy.HelmCharts)
	specCopy.PolicyRefs = getSortedPolicyRefs(specCopy.PolicyRefs)
	specCopy.KustomizationRefs = getSortedKustomizationRefs(specCopy.KustomizationRefs)
	specCopy.TemplateResourceRefs = getSortedTemplateResourceRefs(specCopy.TemplateResourceRefs)
	specCopy.ValidateHealths = getSortedValidateHealths(specCopy.ValidateHealths)
	specCopy.PreDeployChecks = getSortedValidateHealths(specCopy.PreDeployChecks)
	specCopy.PreDeleteChecks = getSortedValidateHealths(specCopy.PreDeleteChecks)
	specCopy.PostDeleteChecks = getSortedValidateHealths(specCopy.PostDeleteChecks)
	specCopy.Patches = getSortedPatches(specCopy.Patches)
	specCopy.PatchesFrom = getSortedValueFroms(specCopy.PatchesFrom)
	specCopy.DriftExclusions = getSortedDriftExclusions(specCopy.DriftExclusions)
	specCopy.DependsOn = make([]string, len(specCopy.DependsOn))
	copy(specCopy.DependsOn, profileScope.GetSpec().DependsOn)
	sort.Strings(specCopy.DependsOn)
	specCopy.TransitionFrom = make([]string, len(specCopy.TransitionFrom))
	copy(specCopy.TransitionFrom, profileScope.GetSpec().TransitionFrom)
	sort.Strings(specCopy.TransitionFrom)

	if data, err := json.Marshal(specCopy); err == nil {
		h.Write(data)
	}
	return h.Sum(nil)
}

// reviseUpdatedAndUpdatingClusters updates ClusterProfile Status UpdatedClusters and UpdatingClusters fields
// by removing clusters non matching ClusterProfile/Profile anymore.
// - UpdatedClusters represents list of matching clusters already updated since last ClusterProfile/Profile change
// - UpdatingClusters represents list of matching clusters being updated since last ClusterProfile/Profile change
func reviseUpdatedAndUpdatingClusters(profileScope *scope.ProfileScope) {
	matchingCluster := libsveltosset.Set{}
	for i := range profileScope.GetStatus().MatchingClusterRefs {
		cluster := profileScope.GetStatus().MatchingClusterRefs[i]
		matchingCluster.Insert(&cluster)
	}

	currentUpdatedClusters := make([]corev1.ObjectReference, 0, len(profileScope.GetStatus().UpdatedClusters.Clusters))
	for i := range profileScope.GetStatus().UpdatedClusters.Clusters {
		cluster := &profileScope.GetStatus().UpdatedClusters.Clusters[i]
		if matchingCluster.Has(cluster) {
			currentUpdatedClusters = append(currentUpdatedClusters, *cluster)
		}
	}

	profileScope.GetStatus().UpdatedClusters.Clusters = currentUpdatedClusters

	currentUpdatingClusters := make([]corev1.ObjectReference, 0, len(profileScope.GetStatus().UpdatingClusters.Clusters))
	for i := range profileScope.GetStatus().UpdatingClusters.Clusters {
		cluster := &profileScope.GetStatus().UpdatingClusters.Clusters[i]
		if matchingCluster.Has(cluster) {
			currentUpdatingClusters = append(currentUpdatingClusters, *cluster)
		}
	}

	profileScope.GetStatus().UpdatingClusters.Clusters = currentUpdatingClusters
}

func getMaxUpdate(profileScope *scope.ProfileScope) int32 {
	if profileScope.GetSpec().MaxUpdate == nil {
		return int32(0)
	}

	// Check the Type field to determine if it is an int or a string.
	switch profileScope.GetSpec().MaxUpdate.Type {
	case intstr.Int:
		return profileScope.GetSpec().MaxUpdate.IntVal
	case intstr.String:
		maxUpdateString := profileScope.GetSpec().MaxUpdate.StrVal
		maxUpdateString = strings.ReplaceAll(maxUpdateString, "%s", "")
		var maxUpdateInt int
		if _, err := fmt.Sscanf(maxUpdateString, "%d", &maxUpdateInt); err != nil {
			// There is a validation on format accepted so this should never happen
			profileScope.V(logs.LogInfo).Info(fmt.Sprintf("incorrect MaxUpdate %s: %v",
				profileScope.GetSpec().MaxUpdate.StrVal, err))
			return int32(0)
		}
		return int32(math.Ceil(percent.Percent(
			maxUpdateInt,
			len(profileScope.GetStatus().MatchingClusterRefs),
		)))
	}

	return int32(0)
}

func getUpdatedAndUpdatingClusters(profileScope *scope.ProfileScope,
) (updatedClusters, updatingClusters *libsveltosset.Set) {

	updatedClusters = &libsveltosset.Set{}
	for i := range profileScope.GetStatus().UpdatedClusters.Clusters {
		cluster := &profileScope.GetStatus().UpdatedClusters.Clusters[i]
		updatedClusters.Insert(cluster)
	}

	updatingClusters = &libsveltosset.Set{}
	for i := range profileScope.GetStatus().UpdatingClusters.Clusters {
		cluster := &profileScope.GetStatus().UpdatingClusters.Clusters[i]
		updatingClusters.Insert(cluster)
	}

	return
}

// reviseUpdatingClusterList walks over list of clusters in updating state.
// If all features are marked as provisioned, cluster is moved to updated list.
// Otherwise it is left in the updating list.
// When MaxUpdate is set, a paused cluster is removed from the updating list: its ClusterSummary
// is not reconciled while the cluster is paused, so it would never be provisioned and would hold
// one of the MaxUpdate slots forever.
func reviseUpdatingClusterList(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	currentHash []byte) error {

	if !reflect.DeepEqual(profileScope.GetStatus().UpdatingClusters.Hash, currentHash) {
		// Since ClusterProfile/Profile Spec hash has changed, even if ClusterSummary are in
		// Provisioned state those cannot be moved to UpdatedClusters. Due to ClusterProfile/Profile
		// Spec change new updates are needed
		return nil
	}

	updatedClusters := libsveltosset.Set{}
	for i := range profileScope.GetStatus().UpdatedClusters.Clusters {
		updatedClusters.Insert(&profileScope.GetStatus().UpdatedClusters.Clusters[i])
	}

	// Walk UpdatingClusters:
	// - if hash is same and cluster is provisioned, moved to UpdatedClusters. Remove from UpdatingClusters
	// - if hash is different, update ClusterSummary and leave it in UpdatingClusters
	clusterSummaryDeletedOutOfBand := false
	maxUpdate := getMaxUpdate(profileScope)

	updatingClusters := []corev1.ObjectReference{}
	for i := range profileScope.GetStatus().UpdatingClusters.Clusters {
		cluster := profileScope.GetStatus().UpdatingClusters.Clusters[i]
		clusterType := clusterproxy.GetClusterType(&cluster)
		clusterSumary, err := clusterops.GetClusterSummary(ctx, c, profileScope.GetKind(), profileScope.Name(),
			cluster.Namespace, cluster.Name, clusterType)
		if err != nil {
			if apierrors.IsNotFound(err) {
				// ClusterSummary was deleted out of band. Drop the cluster from updatingClusters
				// so the main loop recreates the ClusterSummary on the next pass.
				clusterSummaryDeletedOutOfBand = true
				continue
			}
			return err
		}
		if isCluterSummaryProvisioned(clusterSumary) {
			if !updatedClusters.Has(&cluster) {
				profileScope.GetStatus().UpdatedClusters.Clusters =
					append(profileScope.GetStatus().UpdatedClusters.Clusters, cluster)
			}
		} else {
			if maxUpdate != 0 {
				isClusterPaused, err := clusterproxy.IsClusterPaused(ctx, c, cluster.Namespace, cluster.Name, clusterType)
				if err != nil && !apierrors.IsNotFound(err) {
					return err
				}
				if err == nil && isClusterPaused {
					// Profile will react to a cluster switching from paused to unpaused
					profileScope.Logger.V(logs.LogDebug).Info(fmt.Sprintf(
						"Cluster %s:%s/%s is paused and maxUpdate is set. Not counting it as updating.",
						cluster.Kind, cluster.Namespace, cluster.Name))
					continue
				}
			}
			updatingClusters = append(updatingClusters, cluster)
		}
	}

	profileScope.GetStatus().UpdatingClusters.Clusters = updatingClusters

	if clusterSummaryDeletedOutOfBand {
		return fmt.Errorf("some ClusterSummaries were deleted out of band. Must reconcile again")
	}

	return nil
}

func addFinalizer(ctx context.Context, profileScope *scope.ProfileScope, finalizer string) error {
	controllerutil.AddFinalizer(profileScope.Profile, finalizer)
	if err := profileScope.PatchObject(ctx); err != nil {
		profileScope.Error(err, "Failed to add finalizer")
		return fmt.Errorf("failed to add finalizer for %s: %w", profileScope.Name(), err)
	}
	return nil
}

func isProfilePaused(profileScope *scope.ProfileScope) bool {
	return hasProfilePausedAnnotation(profileScope.Profile)
}

func reconcileDeleteCommon(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	finalizer string, logger logr.Logger) error {

	profileScope.SetMatchingClusterRefs(nil)

	depManager, err := dependencymanager.GetManagerInstance()
	if err != nil {
		return err
	}
	profileRef := getKeyFromObject(c.Scheme(), profileScope.Profile)
	depManager.UpdateDependencies(profileRef, nil, nil, logger)

	if err := cleanClusterSummaries(ctx, c, profileScope); err != nil {
		if errors.Is(err, errClusterSummariesStillPresent) {
			if waitErr := getWaitingForPausedClustersError(ctx, c, profileScope, logger); waitErr != nil {
				return waitErr
			}
			logger.V(logs.LogDebug).Info("waiting for ClusterSummaries to finish terminating")
			return err
		}
		logger.V(logs.LogInfo).Error(err, "failed to clean ClusterSummaries")
		return err
	}

	if !allClusterSummariesGone(ctx, c, profileScope) {
		msg := "not all clusterSummaries are gone"
		logger.V(logs.LogInfo).Info(msg)
		return fmt.Errorf("%s", msg)
	}

	if err := cleanClusterConfigurations(ctx, c, profileScope); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to clean ClusterConfigurations")
		return err
	}

	profile := profileScope.Profile
	if err := cleanClusterReports(ctx, c, profileScope); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to clean ClusterReports")
		return err
	}

	if !canRemoveFinalizer(ctx, c, profileScope) {
		msg := "cannot remove finalizer yet"
		logger.V(logs.LogInfo).Info(msg)
		return fmt.Errorf("%s", msg)
	}

	if controllerutil.ContainsFinalizer(profile, finalizer) {
		controllerutil.RemoveFinalizer(profile, finalizer)
	}

	return nil
}

func reconcileNormalCommon(ctx context.Context, c client.Client, profileScope *scope.ProfileScope,
	logger logr.Logger) error {

	// For each matching Sveltos/Cluster, create/update corresponding ClusterConfiguration
	if err := updateClusterConfigurations(ctx, c, profileScope); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to update ClusterConfigurations")
		return err
	}
	// For each matching Sveltos/Cluster, create or delete corresponding ClusterReport if needed
	if err := updateClusterReports(ctx, c, profileScope); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to update ClusterReports")
		return err
	}
	// For each matching Sveltos/Cluster, create/update corresponding ClusterSummary
	if err := updateClusterSummaries(ctx, c, profileScope); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to update ClusterSummaries")
		return err
	}

	// For Sveltos/Cluster not matching, deletes corresponding ClusterSummary
	if err := cleanClusterSummaries(ctx, c, profileScope); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to clean ClusterSummaries")
		return err
	}

	// For Sveltos/Cluster not matching, removes ClusterProfile/Profile as OwnerReference
	// from corresponding ClusterConfiguration
	if err := cleanClusterConfigurations(ctx, c, profileScope); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to clean ClusterConfigurations")
		return err
	}

	depManager, err := dependencymanager.GetManagerInstance()
	if err != nil {
		return err
	}
	profileRef := getKeyFromObject(c.Scheme(), profileScope.Profile)
	depManager.UpdateDependencies(profileRef, profileScope.GetStatus().MatchingClusterRefs,
		getPrerequesites(profileScope), logger)

	return nil
}

func getCurrentClusterSet(matchingClusterRefs []corev1.ObjectReference) *libsveltosset.Set {
	currentClusters := &libsveltosset.Set{}
	for i := range matchingClusterRefs {
		cluster := matchingClusterRefs[i]
		clusterInfo := &corev1.ObjectReference{
			Namespace:  cluster.Namespace,
			Name:       cluster.Name,
			Kind:       cluster.Kind,
			APIVersion: cluster.APIVersion}
		currentClusters.Insert(clusterInfo)
	}

	return currentClusters
}

func getConsumersForEntry(currentMap map[corev1.ObjectReference]*libsveltosset.Set,
	entry *corev1.ObjectReference) *libsveltosset.Set {

	s := currentMap[*entry]
	if s == nil {
		s = &libsveltosset.Set{}
		currentMap[*entry] = s
	}
	return s
}

func getPrerequesites(profileScope *scope.ProfileScope) []corev1.ObjectReference {
	spec := profileScope.GetSpec()

	prerequesites := make([]corev1.ObjectReference, len(spec.DependsOn))
	for i := range spec.DependsOn {
		prerequesites[i] = corev1.ObjectReference{
			Namespace:  profileScope.Namespace(),
			Name:       spec.DependsOn[i],
			Kind:       profileScope.GetKind(),
			APIVersion: configv1beta1.GroupVersion.String(),
		}
	}

	return prerequesites
}

func getClusterObjectReferenceFromClusterSummary(cs *configv1beta1.ClusterSummary) *corev1.ObjectReference {
	cluster := &corev1.ObjectReference{
		Namespace:  cs.Spec.ClusterNamespace,
		Name:       cs.Spec.ClusterName,
		Kind:       clusterv1.ClusterKind,
		APIVersion: clusterv1.GroupVersion.String(),
	}
	if cs.Spec.ClusterType == libsveltosv1beta1.ClusterTypeSveltos {
		cluster.Kind = libsveltosv1beta1.SveltosClusterKind
		cluster.APIVersion = libsveltosv1beta1.GroupVersion.String()
	}

	return cluster
}
