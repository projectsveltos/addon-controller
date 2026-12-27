/*
Copyright 2024. projectsveltos.io. All rights reserved.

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

package v1beta1

import (
	"context"
	"fmt"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

const (
	// ClusterSummaryFinalizer allows ClusterSummaryReconciler to clean up resources associated with
	// ClusterSummary before removing it from the apiserver.
	ClusterSummaryFinalizer = "clustersummaryfinalizer.projectsveltos.io"

	ClusterSummaryKind = "ClusterSummary"
)

// FeatureSummary contains a summary of the state of a workload
// cluster feature.
type FeatureSummary struct {
	// FeatureID is an identifier of the feature whose status is reported
	FeatureID libsveltosv1beta1.FeatureID `json:"featureID"`

	// Hash represents of a unique value for a feature at a fixed point in
	// time
	// +optional
	Hash []byte `json:"hash,omitempty"`

	// HashComputedBy is the Sveltos version of the addon-controller that computed Hash. When the
	// addon-controller restarts running the same version the way Hash is computed cannot have
	// changed, so Hash is kept as is. A different or missing value means Hash might have been
	// computed differently and it is refreshed at startup, without redeploying.
	// +optional
	HashComputedBy string `json:"hashComputedBy,omitempty"`

	// ReferenceHashes records, for each resource the feature configuration depends on (referenced
	// ConfigMaps, Secrets and sources, templateResourceRefs), a short hash of its content at the time
	// Hash was computed. Comparing it with the current content tells which resource changed when the
	// feature has changes not deployed yet (see ClusterSummary Status.PendingFeatures).
	// It always describes the configuration Hash was computed from. Not used by the Helm feature:
	// HelmReleaseSummaries already records the same information.
	// +listType=atomic
	// +optional
	ReferenceHashes []ReferenceHash `json:"referenceHashes,omitempty"`

	// ReferencesRecorded is true when ReferenceHashes was recorded together with Hash. An empty
	// ReferenceHashes then means the feature depends on no resource. It is false for a feature last
	// deployed by a version that did not record ReferenceHashes.
	// +optional
	ReferencesRecorded bool `json:"referencesRecorded,omitempty"`

	// The number of consecutive deployment failures.
	// +optional
	ConsecutiveFailures uint `json:"consecutiveFailures,omitempty"`

	// Status represents the state of the feature in the workload cluster
	// +optional
	Status libsveltosv1beta1.FeatureStatus `json:"status,omitempty"`

	// FailureReason indicates the type of error that occurred.
	// +optional
	FailureReason *string `json:"failureReason,omitempty"`

	// FailureMessage provides more information about the error.
	// +optional
	FailureMessage *string `json:"failureMessage,omitempty"`

	// DeployedGroupVersionKind contains all GroupVersionKinds deployed in either
	// the workload cluster or the management cluster because of this feature.
	// Each element has format kind.version.group
	//
	// Deprecated: Replaced by FeatureDeploymentInfo field instead
	// +optional
	DeployedGroupVersionKind []string `json:"deployedGroupVersionKind,omitempty"`

	// LastAppliedTime is the time feature was last reconciled
	// +optional
	LastAppliedTime *metav1.Time `json:"lastAppliedTime,omitempty"`

	// ResourceSummaryDeployed tracks whether a ResourceSummary was deployed
	// to the managed cluster for drift detection. nil means unknown (upgrade
	// scenario); true means currently deployed; false means removed.
	// +optional
	ResourceSummaryDeployed *bool `json:"resourceSummaryDeployed,omitempty"`

	// DriftHistory records the configuration drifts detected on the resources this feature
	// deployed. Only set when SyncMode is ContinuousWithDriftDetection. It is kept after a
	// drift has been corrected by a redeploy, and every new drift is added to it.
	// +optional
	DriftHistory *DriftHistory `json:"driftHistory,omitempty"`
}

// ReferenceSource tells where a resource a feature depends on is referenced from
// +kubebuilder:validation:Enum:=PolicyRef;KustomizationRef;TemplateResourceRef
type ReferenceSource string

const (
	// ReferenceSourcePolicyRef is a resource referenced in the PolicyRefs section
	ReferenceSourcePolicyRef = ReferenceSource("PolicyRef")

	// ReferenceSourceKustomizationRef is a resource referenced in the KustomizationRefs section
	ReferenceSourceKustomizationRef = ReferenceSource("KustomizationRef")

	// ReferenceSourceTemplateResourceRef is a management cluster resource referenced in the
	// TemplateResourceRefs section
	ReferenceSourceTemplateResourceRef = ReferenceSource("TemplateResourceRef")
)

// ReferenceHash is a short hash of the content of a resource a feature depends on.
type ReferenceHash struct {
	// Source tells where the resource is referenced from
	Source ReferenceSource `json:"source"`

	// Kind of the resource
	Kind string `json:"kind"`

	// Namespace of the resource. Empty for cluster scoped resources.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Name of the resource
	Name string `json:"name"`

	// Hash is a short hash of the content of the resource
	Hash string `json:"hash"`
}

// DriftHistory describes the configuration drifts detected on the resources deployed by a feature.
type DriftHistory struct {
	// LastDetectedTime is when the most recent drift was detected. When the component that
	// detected it did not report a time, it is the time the drift was collected.
	LastDetectedTime metav1.Time `json:"lastDetectedTime"`

	// Resources lists the resources that drifted, the most recently drifted first. A resource
	// that drifts again is listed once, with the time of its latest drift. When more than
	// MaxDriftedResources resources drifted, the oldest ones are dropped. Empty when the
	// component that detected the drift did not report which resources changed.
	// +optional
	Resources []DriftedResourceRef `json:"resources,omitempty"`

	// Truncated is true when the most recent drift involved more resources than the component
	// that detected it could report, so some of the resources that drifted are not listed.
	// +optional
	Truncated bool `json:"truncated,omitempty"`
}

// DriftedResourceRef identifies a resource that drifted.
type DriftedResourceRef struct {
	// Group of the resource.
	Group string `json:"group,omitempty"`

	// Kind of the resource.
	Kind string `json:"kind"`

	// Namespace of the resource. Empty for cluster scoped resources.
	Namespace string `json:"namespace,omitempty"`

	// Name of the resource.
	Name string `json:"name"`

	// HelmReleaseNamespace is the namespace of the Helm release that deployed the resource.
	// Only set for the Helm feature.
	// +optional
	HelmReleaseNamespace string `json:"helmReleaseNamespace,omitempty"`

	// HelmReleaseName is the name of the Helm release that deployed the resource.
	// Only set for the Helm feature.
	// +optional
	HelmReleaseName string `json:"helmReleaseName,omitempty"`

	// DetectedTime is when the latest drift of this resource was detected.
	DetectedTime metav1.Time `json:"detectedTime"`
}

// HelChartStatus specifies whether ClusterSummary is successfully managing
// an helm chart or not
// +kubebuilder:validation:Enum:=Managing;Conflict
type HelmChartStatus string

const (
	// HelChartStatusManaging indicates helm chart is successfully being managed
	HelmChartStatusManaging = HelmChartStatus("Managing")

	// HelChartStatusConflict indicates there is a conflict with another
	// ClusterSummary to manage the helm chart
	HelmChartStatusConflict = HelmChartStatus("Conflict")
)

type HelmChartSummary struct {
	// ReleaseName is the chart release
	// +kubebuilder:validation:MinLength=1
	ReleaseName string `json:"releaseName"`

	// ReleaseNamespace is the namespace release will be installed
	// +kubebuilder:validation:MinLength=1
	ReleaseNamespace string `json:"releaseNamespace"`

	// Status indicates whether ClusterSummary can manage the helm
	// chart or there is a conflict
	Status HelmChartStatus `json:"status"`

	// ValuesHash represents of a unique value for the values section
	// +optional
	ValuesHash []byte `json:"valuesHash,omitempty"`

	// PatchesHash represents of a unique value for the patches section
	// +optional
	PatchesHash []byte `json:"patchesHash,omitempty"`

	// Status indicates whether ClusterSummary can manage the helm
	// chart or there is a conflict
	// +optional
	ConflictMessage string `json:"conflictMessage,omitempty"`

	// +optional
	// FailureMessage provides the specific error from the Helm engine for this release
	FailureMessage *string `json:"failureMessage,omitempty"`

	// ChartName, RepositoryName, RepoURL, and ChartVersion mirror the fully resolved
	// (post-template) HelmChart entry that produced this release, captured at deploy time.
	// Never set for Flux-source-backed charts (Flux owns version resolution there).
	// +optional
	ChartName string `json:"chartName,omitempty"`

	// +optional
	RepositoryName string `json:"repositoryName,omitempty"`

	// +optional
	RepoURL string `json:"repoURL,omitempty"`

	// +optional
	ChartVersion string `json:"chartVersion,omitempty"`

	// CredentialsSecretRef is the resolved secret reference (if any) used to authenticate
	// against RepoURL, captured at deploy time. Only the reference is stored, never secret
	// contents.
	// +optional
	CredentialsSecretRef *corev1.SecretReference `json:"credentialsSecretRef,omitempty"`

	// LatestVersion is the highest version currently published upstream for this chart, if
	// greater than ChartVersion. Populated by a periodic background check, independent of
	// the reconcile loop. Detection only: Sveltos never mutates ChartVersion based on this.
	// +optional
	LatestVersion *string `json:"latestVersion,omitempty"`

	// LatestPatchVersion is the highest published version sharing ChartVersion's
	// major.minor, if greater than ChartVersion. Distinguishes "a same-minor patch bump is
	// available" from "a newer minor/major line exists" (LatestVersion).
	// +optional
	LatestPatchVersion *string `json:"latestPatchVersion,omitempty"`

	// LastCheckedTime is when LatestVersion/LatestPatchVersion were last evaluated.
	// +optional
	LastCheckedTime *metav1.Time `json:"lastCheckedTime,omitempty"`

	// NeedsRedeploy is set to true when drift-detection reports that a resource deployed by
	// this chart changed out of band. Only meaningful when SyncMode is ContinuousWithDriftDetection.
	// When true, this chart is upgraded on the next reconciliation regardless of whether its
	// desired values/version changed; cleared once the upgrade succeeds.
	// +optional
	NeedsRedeploy bool `json:"needsRedeploy,omitempty"`

	// AppliedContentHash is, in pull mode, the hash of what sveltos-applier last confirmed as applied
	// for this chart: the rendered resources plus the settings that change how they are applied.
	// While it matches the hash of the chart about to be applied, and drift-detection has not
	// reported the chart, sveltos-applier is told not to apply it again.
	// Not set in push mode.
	// +optional
	AppliedContentHash []byte `json:"appliedContentHash,omitempty"`

	// StagedContentHash is, in pull mode, the hash of what has been staged for sveltos-applier and
	// is not yet confirmed as applied. It becomes AppliedContentHash once sveltos-applier reports
	// success. While set, the chart is never skipped, so a failed apply is retried.
	// Not set in push mode.
	// +optional
	StagedContentHash []byte `json:"stagedContentHash,omitempty"`
}

// ClusterSummarySpec defines the desired state of ClusterSummary
type ClusterSummarySpec struct {
	// ClusterNamespace is the namespace of the workload Cluster this
	// ClusterSummary is for.
	ClusterNamespace string `json:"clusterNamespace"`

	// ClusterName is the name of the workload Cluster this ClusterSummary is for.
	ClusterName string `json:"clusterName"`

	// ClusterType is the type of Cluster
	ClusterType libsveltosv1beta1.ClusterType `json:"clusterType"`

	// ClusterProfileSpec represent the configuration that will be applied to
	// the workload cluster.
	ClusterProfileSpec Spec `json:"clusterProfileSpec,omitempty"`
}

// ClusterSummaryStatus defines the observed state of ClusterSummary
type ClusterSummaryStatus struct {
	// Dependencies is a summary reporting the status of the dependencies
	// for the associated ClusterProfile
	Dependencies *string `json:"dependencies,omitempty"`

	// FeatureSummaries reports the status of each workload cluster feature
	// directly managed by ClusterProfile.
	// +listType=map
	// +listMapKey=featureID
	// +optional
	FeatureSummaries []FeatureSummary `json:"featureSummaries,omitempty"`

	// LastHandledRequest is the value of the profile.projectsveltos.io/request annotation
	// the ClusterSummary had the last time it was reconciled with all its features deployed and in sync
	// with the current configuration (spec and content of the referenced resources).
	// A client changes what is deployed, then sets a new value for the annotation on the
	// Profile/ClusterProfile: once LastHandledRequest is equal to that value, FeatureSummaries
	// describes the outcome of the change.
	// +optional
	LastHandledRequest string `json:"lastHandledRequest,omitempty"`

	// DeployedGVKs reports the list of GVKs deployed by ClusterSummary
	// in a managed cluster
	// +listType=map
	// +listMapKey=featureID
	// +optional
	DeployedGVKs []libsveltosv1beta1.FeatureDeploymentInfo `json:"deployedGVKs,omitempty"`

	// HelmReleaseSummaries reports the status of each helm chart
	// directly managed by ClusterProfile.
	// +listType=atomic
	// +optional
	HelmReleaseSummaries []HelmChartSummary `json:"helmReleaseSummaries,omitempty"`

	// NextReconcileTime is the earliest time when this resource should be reconciled again.
	// Controller skips reconciliation if current time is before this timestamp.
	// If not set, reconciliations will happen as usual.
	// +optional
	NextReconcileTime *metav1.Time `json:"nextReconcileTime,omitempty"`

	// FailureMessage reports any error encountered during the reconciliation of the ClusterSummary
	// instance itself, *excluding* errors related to the deployment of individual features.
	// +optional
	FailureMessage *string `json:"failureMessage,omitempty"`

	// ReconciliationSuspended indicates whether the reconciliation loop for this
	// ClusterSummary is currently paused due to an external action (e.g., a user annotation).
	// When true, the status will not be updated unless the pause is lifted.
	// +optional
	ReconciliationSuspended bool `json:"reconciliationSuspended,omitempty"`

	// SuspensionReason provides a brief explanation of why the reconciliation is suspended.
	// +optional
	SuspensionReason *string `json:"suspensionReason,omitempty"`

	// PendingFeatures lists the features whose desired configuration differs from what is currently
	// deployed. It is only populated while reconciliation is suspended (for instance because the
	// cluster is paused): in that state nothing is deployed, so this tells which features will be
	// redeployed once reconciliation resumes. It is evaluated each time the ClusterSummary is
	// reconciled while suspended, so it reflects the state at that moment. Cleared when reconciliation
	// resumes.
	// +listType=map
	// +listMapKey=featureID
	// +optional
	PendingFeatures []PendingFeature `json:"pendingFeatures,omitempty"`
}

// PendingFeatureReason explains why a feature is listed in ClusterSummary Status.PendingFeatures
// +kubebuilder:validation:Enum:=ConfigurationChanged;NotDeployed;PendingRemoval;EvaluationFailed
type PendingFeatureReason string

const (
	// PendingReasonConfigurationChanged indicates the feature is deployed but its desired
	// configuration is different from the one deployed
	PendingReasonConfigurationChanged = PendingFeatureReason("ConfigurationChanged")

	// PendingReasonNotDeployed indicates the feature is configured but has not been successfully
	// deployed yet
	PendingReasonNotDeployed = PendingFeatureReason("NotDeployed")

	// PendingReasonPendingRemoval indicates the feature is deployed but it is not configured
	// anymore, so it will be removed
	PendingReasonPendingRemoval = PendingFeatureReason("PendingRemoval")

	// PendingReasonEvaluationFailed indicates it was not possible to establish whether the
	// feature has pending changes. Message contains the error.
	PendingReasonEvaluationFailed = PendingFeatureReason("EvaluationFailed")
)

// PendingFeature describes a feature with changes that are not deployed yet.
type PendingFeature struct {
	// FeatureID is an identifier of the feature with pending changes
	FeatureID libsveltosv1beta1.FeatureID `json:"featureID"`

	// Reason is why the feature has pending changes
	Reason PendingFeatureReason `json:"reason"`

	// Message provides more information. Set when Reason is EvaluationFailed, or when Items does not
	// tell the whole story (for instance Items is empty because what changed cannot be attributed
	// to a referenced resource).
	// +optional
	Message *string `json:"message,omitempty"`

	// Items lists what changed in the feature configuration, when it can be established.
	// For raw YAML and Kustomize a referenced resource is reported as a whole: which part of it
	// changed is not reported. Changes that cannot be attributed to an item (the profile settings,
	// or content fetched from a remote URL) are not listed.
	// +listType=atomic
	// +optional
	Items []PendingItem `json:"items,omitempty"`

	// ItemsTruncated is true when more than MaxPendingItems items changed, so Items is not complete.
	// +optional
	ItemsTruncated bool `json:"itemsTruncated,omitempty"`
}

const (
	// MaxPendingItems is the maximum number of items reported for a feature
	MaxPendingItems = 50
)

// PendingChange is what happened to an item since the feature was last deployed
// +kubebuilder:validation:Enum:=Added;Removed;Changed
type PendingChange string

const (
	// PendingChangeAdded indicates the item is part of the configuration but was not deployed yet
	PendingChangeAdded = PendingChange("Added")

	// PendingChangeRemoved indicates the item is not part of the configuration anymore but is still deployed
	PendingChangeRemoved = PendingChange("Removed")

	// PendingChangeChanged indicates the item is deployed but its desired content is different
	PendingChangeChanged = PendingChange("Changed")
)

// PendingItem describes one change not deployed yet.
type PendingItem struct {
	// Kind of the item: the kind of the referenced resource, or HelmChart
	Kind string `json:"kind"`

	// Namespace of the item. For a HelmChart it is the release namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Name of the item. For a HelmChart it is the release name.
	Name string `json:"name"`

	// Change is what happened to the item
	Change PendingChange `json:"change"`

	// Detail provides more information, for instance what changed in a HelmChart
	// +optional
	Detail string `json:"detail,omitempty"`
}

//nolint: lll // marker
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=clustersummaries,scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time duration since creation of ClusterSummary"
// +kubebuilder:printcolumn:name="Pending",type="string",JSONPath=".status.pendingFeatures[*].featureID",description="Features with changes not deployed because reconciliation is suspended"
// +kubebuilder:printcolumn:name="HelmCharts",type="string",JSONPath=".status.featureSummaries[?(@.featureID==\"Helm\")].status",description="Indicates whether HelmCharts are all provisioned",priority=2
// +kubebuilder:printcolumn:name="KustomizeRefs",type="string",JSONPath=".status.featureSummaries[?(@.featureID==\"Kustomize\")].status",description="Indicates whether KustomizeRefs are all provisioned",priority=2
// +kubebuilder:printcolumn:name="PolicyRefs",type="string",JSONPath=".status.featureSummaries[?(@.featureID==\"Resources\")].status",description="Indicates whether PolicyRefs are all provisioned",priority=2

// ClusterSummary is the Schema for the clustersummaries API
type ClusterSummary struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterSummarySpec   `json:"spec,omitempty"`
	Status ClusterSummaryStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// ClusterSummaryList contains a list of ClusterSummary
type ClusterSummaryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterSummary `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(scheme *runtime.Scheme) error {
		scheme.AddKnownTypes(GroupVersion,
			&ClusterSummary{},
			&ClusterSummaryList{},
		)
		return nil
	})
}

func GetClusterSummary(ctx context.Context, c client.Client, namespace, name string,
) (*ClusterSummary, error) {

	clusterSummary := &ClusterSummary{}
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, clusterSummary)
	if err != nil {
		return nil, err
	}

	return clusterSummary, nil
}

// GetProfileOwnerReference returns the ClusterProfile/Profile owning a given ClusterSummary
func GetProfileOwnerReference(clusterSummary *ClusterSummary) (*metav1.OwnerReference, error) {
	for _, ref := range clusterSummary.OwnerReferences {
		if ref.Kind != ClusterProfileKind &&
			ref.Kind != ProfileKind {

			continue
		}
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		if gv.Group == GroupVersion.Group {
			return &ref, nil
		}
	}

	return nil, fmt.Errorf("(Cluster)Profile owner not found")
}

// GetProfileOwnerReference returns the ClusterProfile/Profile owning a given ClusterSummary
func GetProfileRef(clusterSummary *ClusterSummary) (*corev1.ObjectReference, error) {
	profileOwnerRef, err := GetProfileOwnerReference(clusterSummary)
	if err != nil {
		return nil, err
	}

	return &corev1.ObjectReference{
		Kind:       profileOwnerRef.Kind,
		APIVersion: profileOwnerRef.APIVersion,
		Name:       profileOwnerRef.Name,
		UID:        profileOwnerRef.UID,
	}, nil
}

// GetProfileOwnerAndTier returns the (Cluster)Profile owning this clusterSummary and its tier.
// Returns nil if (Cluster)Profile does not exist anymore.
func GetProfileOwnerAndTier(ctx context.Context, c client.Client, clusterSummary *ClusterSummary,
) (profileOwner client.Object, tier int32, err error) {

	for _, ref := range clusterSummary.OwnerReferences {
		gv, err := schema.ParseGroupVersion(ref.APIVersion)
		if err != nil {
			return nil, 0, errors.WithStack(err)
		}
		if gv.Group != GroupVersion.Group {
			continue
		}

		switch ref.Kind {
		case ClusterProfileKind:
			clusterProfile := &ClusterProfile{}
			err := c.Get(ctx, types.NamespacedName{Name: ref.Name}, clusterProfile)
			if err != nil {
				if apierrors.IsNotFound(err) {
					return nil, 0, nil
				}
				return nil, 0, err
			}
			return clusterProfile, clusterProfile.Spec.Tier, nil
		case ProfileKind:
			profile := &Profile{}
			err := c.Get(ctx,
				types.NamespacedName{Namespace: clusterSummary.Namespace, Name: ref.Name},
				profile)
			if err != nil {
				if apierrors.IsNotFound(err) {
					return nil, 0, nil
				}
				return nil, 0, err
			}
			return profile, profile.Spec.Tier, nil
		}
	}
	return nil, 0, nil
}
