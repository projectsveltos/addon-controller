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

package scope

import (
	"bytes"
	"context"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

// ClusterSummaryScopeParams defines the input parameters used to create a new ClusterSummary Scope.
type ClusterSummaryScopeParams struct {
	Client         client.Client
	Logger         logr.Logger
	Profile        client.Object
	ClusterSummary *configv1beta1.ClusterSummary
	ControllerName string
}

// rvCapturingClient wraps client.Client for patch.Helper so we capture the
// server-returned ResourceVersion after Patch/Status().Patch calls (since
// CAPI's patch.Helper patches an internal copy rather than mutating the caller's object).
type rvCapturingClient struct {
	client.Client
	lastRV *string
}

func (c *rvCapturingClient) Patch(ctx context.Context, obj client.Object, p client.Patch,
	opts ...client.PatchOption) error {

	if err := c.Client.Patch(ctx, obj, p, opts...); err != nil {
		return err
	}
	if rv := obj.GetResourceVersion(); rv != "" {
		*c.lastRV = rv
	}
	return nil
}

func (c *rvCapturingClient) Status() client.SubResourceWriter {
	return &rvCapturingStatusWriter{SubResourceWriter: c.Client.Status(), lastRV: c.lastRV}
}

type rvCapturingStatusWriter struct {
	client.SubResourceWriter
	lastRV *string
}

func (w *rvCapturingStatusWriter) Patch(ctx context.Context, obj client.Object, p client.Patch,
	opts ...client.SubResourcePatchOption) error {

	if err := w.SubResourceWriter.Patch(ctx, obj, p, opts...); err != nil {
		return err
	}
	if rv := obj.GetResourceVersion(); rv != "" {
		*w.lastRV = rv
	}
	return nil
}

// NewClusterSummaryScope creates a new ClusterSummary Scope from the supplied parameters.
// This is meant to be called for each reconcile iteration.
func NewClusterSummaryScope(params *ClusterSummaryScopeParams) (*ClusterSummaryScope, error) {
	if params.Client == nil {
		return nil, errors.New("client is required when creating a ClusterSummaryScope")
	}
	if params.ClusterSummary == nil {
		return nil, errors.New("failed to generate new scope from nil ClusterSummary")
	}

	s := &ClusterSummaryScope{
		Logger:         params.Logger,
		client:         params.Client,
		Profile:        params.Profile,
		ClusterSummary: params.ClusterSummary,
		controllerName: params.ControllerName,
	}

	helper, err := patch.NewHelper(params.ClusterSummary, &rvCapturingClient{
		Client: params.Client,
		lastRV: &s.lastPatchedRV,
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to init patch helper")
	}
	s.patchHelper = helper
	return s, nil
}

// ClusterSummaryScope defines the basic context for an actuator to operate upon.
type ClusterSummaryScope struct {
	logr.Logger
	client         client.Client
	patchHelper    *patch.Helper
	Profile        client.Object
	ClusterSummary *configv1beta1.ClusterSummary
	controllerName string
	lastPatchedRV  string

	// stagedReferences holds, per feature, the ReferenceHashes computed together with a configuration hash
	// but not yet recorded in the status. See StageReferenceHashes.
	stagedReferences map[libsveltosv1beta1.FeatureID]stagedReferenceHashes
}

// LastPatchedResourceVersion returns the most recent ResourceVersion returned by the
// API server from PatchObject/Close on this scope, or "" if no patch was sent.
func (s *ClusterSummaryScope) LastPatchedResourceVersion() string {
	return s.lastPatchedRV
}

// stagedReferenceHashes are the ReferenceHashes computed together with hash
type stagedReferenceHashes struct {
	hash       []byte
	references []configv1beta1.ReferenceHash
}

// PatchObject persists the cluster configuration and status.
func (s *ClusterSummaryScope) PatchObject(ctx context.Context) error {
	return s.patchHelper.Patch(
		ctx,
		s.ClusterSummary,
	)
}

// Close closes the current scope persisting the clusterprofile configuration and status.
func (s *ClusterSummaryScope) Close(ctx context.Context) error {
	return s.PatchObject(ctx)
}

// Name returns the ClusterSummary name.
func (s *ClusterSummaryScope) Name() string {
	return s.ClusterSummary.Name
}

// Namespace returns the ClusterSummary namespace.
func (s *ClusterSummaryScope) Namespace() string {
	return s.ClusterSummary.Namespace
}

func (s *ClusterSummaryScope) initializeFeatureStatusSummary() {
	if s.ClusterSummary.Status.FeatureSummaries == nil {
		s.ClusterSummary.Status.FeatureSummaries = make([]configv1beta1.FeatureSummary, 0)
	}
}

// StageReferenceHashes remembers the ReferenceHashes computed together with hash, the hash of the
// configuration of the feature. SetFeatureStatus records them, with the hash, when it stores that
// same hash. Staging them, instead of passing them to SetFeatureStatus, keeps the references always
// consistent with the hash they were computed from.
func (s *ClusterSummaryScope) StageReferenceHashes(featureID libsveltosv1beta1.FeatureID, hash []byte,
	references []configv1beta1.ReferenceHash) {

	if s.stagedReferences == nil {
		s.stagedReferences = make(map[libsveltosv1beta1.FeatureID]stagedReferenceHashes)
	}
	s.stagedReferences[featureID] = stagedReferenceHashes{hash: hash, references: references}
}

// syncReferenceHashes makes the ReferenceHashes of featureSummary consistent with its Hash, which is
// being changed from previousHash. They are replaced by the staged ones if those were computed from the
// hash being stored. Otherwise they are dropped if the hash changed: they describe a configuration
// that is not the one the hash is about anymore.
func (s *ClusterSummaryScope) syncReferenceHashes(featureSummary *configv1beta1.FeatureSummary, previousHash []byte) {
	staged, ok := s.stagedReferences[featureSummary.FeatureID]
	if ok && len(staged.hash) != 0 && bytes.Equal(staged.hash, featureSummary.Hash) {
		featureSummary.ReferenceHashes = staged.references
		featureSummary.ReferencesRecorded = true
		return
	}

	if !bytes.Equal(previousHash, featureSummary.Hash) {
		featureSummary.ReferenceHashes = nil
		featureSummary.ReferencesRecorded = false
	}
}

// updateFeatureSummary sets status and hash of an existing FeatureSummary
func (s *ClusterSummaryScope) updateFeatureSummary(featureSummary *configv1beta1.FeatureSummary,
	status libsveltosv1beta1.FeatureStatus, hash []byte, failed *bool) {

	previousHash := featureSummary.Hash
	featureSummary.Status = status
	featureSummary.Hash = hash
	s.syncReferenceHashes(featureSummary, previousHash)

	// In DryRun mode we always get an error back. Do not increase ConsecutiveFailures
	if s.ClusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun || failed == nil {
		return
	}

	if *failed {
		featureSummary.ConsecutiveFailures++
	} else {
		featureSummary.ConsecutiveFailures = 0
	}
}

// SetFeatureStatus sets the feature status.
func (s *ClusterSummaryScope) SetFeatureStatus(featureID libsveltosv1beta1.FeatureID,
	status libsveltosv1beta1.FeatureStatus, hash []byte, failed *bool) {

	for i := range s.ClusterSummary.Status.FeatureSummaries {
		if s.ClusterSummary.Status.FeatureSummaries[i].FeatureID != featureID {
			continue
		}

		s.updateFeatureSummary(&s.ClusterSummary.Status.FeatureSummaries[i], status, hash, failed)
		return
	}

	s.initializeFeatureStatusSummary()

	consecutiveFailures := uint(0)
	if failed != nil && *failed {
		consecutiveFailures = 1
	}

	featureSummary := configv1beta1.FeatureSummary{
		FeatureID:           featureID,
		Status:              status,
		Hash:                hash,
		ConsecutiveFailures: consecutiveFailures,
	}
	if !s.IsContinuousWithDriftDetection() {
		notDeployed := false
		featureSummary.ResourceSummaryDeployed = &notDeployed
	}
	s.syncReferenceHashes(&featureSummary, nil)

	s.ClusterSummary.Status.FeatureSummaries = append(s.ClusterSummary.Status.FeatureSummaries, featureSummary)
}

// ResetConsecutiveFailures reset status consecutiveFailures
func (s *ClusterSummaryScope) ResetConsecutiveFailures(featureID libsveltosv1beta1.FeatureID) {
	for i := range s.ClusterSummary.Status.FeatureSummaries {
		if s.ClusterSummary.Status.FeatureSummaries[i].FeatureID == featureID {
			s.ClusterSummary.Status.FeatureSummaries[i].ConsecutiveFailures = 0
			return
		}
	}
}

// SetDependenciesMessage sets the dependencies status.
func (s *ClusterSummaryScope) SetDependenciesMessage(message *string) {
	s.ClusterSummary.Status.Dependencies = message
}

// SetFailureMessage sets the infrastructure status failure message.
func (s *ClusterSummaryScope) SetFailureMessage(featureID libsveltosv1beta1.FeatureID, failureMessage *string) {
	for i := range s.ClusterSummary.Status.FeatureSummaries {
		if s.ClusterSummary.Status.FeatureSummaries[i].FeatureID == featureID {
			s.ClusterSummary.Status.FeatureSummaries[i].FailureMessage = failureMessage
			return
		}
	}

	s.initializeFeatureStatusSummary()

	s.ClusterSummary.Status.FeatureSummaries = append(
		s.ClusterSummary.Status.FeatureSummaries,
		configv1beta1.FeatureSummary{
			FeatureID:      featureID,
			FailureMessage: failureMessage,
		},
	)
}

// SetFailureReason sets the feature status failure reason.
func (s *ClusterSummaryScope) SetFailureReason(featureID libsveltosv1beta1.FeatureID,
	failureReason *string) {

	for i := range s.ClusterSummary.Status.FeatureSummaries {
		if s.ClusterSummary.Status.FeatureSummaries[i].FeatureID == featureID {
			s.ClusterSummary.Status.FeatureSummaries[i].FailureReason = failureReason
			return
		}
	}

	s.initializeFeatureStatusSummary()

	s.ClusterSummary.Status.FeatureSummaries = append(
		s.ClusterSummary.Status.FeatureSummaries,
		configv1beta1.FeatureSummary{
			FeatureID:     featureID,
			FailureReason: failureReason,
		},
	)
}

func (s *ClusterSummaryScope) SetLastAppliedTime(featureID libsveltosv1beta1.FeatureID,
	lastAppliedTime *metav1.Time) {

	for i := range s.ClusterSummary.Status.FeatureSummaries {
		if s.ClusterSummary.Status.FeatureSummaries[i].FeatureID == featureID {
			s.ClusterSummary.Status.FeatureSummaries[i].LastAppliedTime = lastAppliedTime
			return
		}
	}

	s.initializeFeatureStatusSummary()

	s.ClusterSummary.Status.FeatureSummaries = append(
		s.ClusterSummary.Status.FeatureSummaries,
		configv1beta1.FeatureSummary{
			FeatureID:       featureID,
			LastAppliedTime: lastAppliedTime,
		},
	)
}

// IsContinuousWithDriftDetection returns true if ClusterProfile is set to SyncModeContinuousWithDriftDetection
func (s *ClusterSummaryScope) IsContinuousWithDriftDetection() bool {
	return s.ClusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection
}

// ShouldRemoveResourceSummary returns true if the FeatureSummary for featureID indicates
// that a ResourceSummary section may still be present in the managed cluster:
// nil means unknown (e.g. after an upgrade), true means currently deployed.
// Returns false when the entry is explicitly marked false (already removed) or absent.
func (s *ClusterSummaryScope) ShouldRemoveResourceSummary(featureID libsveltosv1beta1.FeatureID) bool {
	for i := range s.ClusterSummary.Status.FeatureSummaries {
		fs := &s.ClusterSummary.Status.FeatureSummaries[i]
		if fs.FeatureID == featureID {
			return fs.ResourceSummaryDeployed == nil || *fs.ResourceSummaryDeployed
		}
	}
	return false
}

// SetResourceSummaryDeployed sets ResourceSummaryDeployed on the FeatureSummary for featureID.
// No-op if no FeatureSummary entry exists for featureID yet.
func (s *ClusterSummaryScope) SetResourceSummaryDeployed(featureID libsveltosv1beta1.FeatureID, deployed bool) {
	for i := range s.ClusterSummary.Status.FeatureSummaries {
		if s.ClusterSummary.Status.FeatureSummaries[i].FeatureID == featureID {
			s.ClusterSummary.Status.FeatureSummaries[i].ResourceSummaryDeployed = &deployed
			return
		}
	}
}

// IsContinuousSync returns true if ClusterProfile is set to keep updating workload cluster
func (s *ClusterSummaryScope) IsContinuousSync() bool {
	return s.ClusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuous ||
		s.ClusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeContinuousWithDriftDetection
}

// IsOneTimeSync returns true if ClusterProfile sync mod is set to one time
func (s *ClusterSummaryScope) IsOneTimeSync() bool {
	return s.ClusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeOneTime
}

// IsDryRunSync returns true if ClusterProfile sync mod is set to dryRun
func (s *ClusterSummaryScope) IsDryRunSync() bool {
	return s.ClusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
}
