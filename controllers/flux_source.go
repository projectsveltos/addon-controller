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

package controllers

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/fluxcd/pkg/http/fetch"
	"github.com/fluxcd/pkg/tar"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

const (
	gitRepositoryScheme = "gitrepository"
	ociRepositoryScheme = "ocirepository"
	bucketScheme        = "bucket"
)

func prepareFileSystemWithFluxSource(ctx context.Context, source sourcev1.Source, logger logr.Logger,
) (string, error) {

	if source.GetArtifact() == nil {
		msg := "Source is not ready, artifact not found"
		logger.V(logs.LogInfo).Info(msg)
		return "", fmt.Errorf("prepareFileSystemWithFluxSource: %s", msg)
	}

	// Update status with the reconciliation progress.
	// revision := source.GetArtifact().Revision

	// Sanitize revision string by replacing invalid filesystem characters
	// Git artifact revisions contain characters like '/', ':', '@' which are not valid in directory names
	sanitizedRevision := strings.NewReplacer("/", "-", ":", "-", "@", "-").Replace(source.GetArtifact().Revision)

	// Create tmp dir.
	tmpDir, err := os.MkdirTemp("", fmt.Sprintf("kustomization-%s", sanitizedRevision))
	if err != nil {
		err = fmt.Errorf("prepareFileSystemWithFluxSource: tmp dir error: %w", err)
		return "", err
	}

	artifactFetcher := fetch.New(
		fetch.WithRetries(1),
		fetch.WithMaxDownloadSize(tar.UnlimitedUntarSize),
		fetch.WithUntar(tar.WithMaxUntarSize(tar.UnlimitedUntarSize)),
		fetch.WithHostnameOverwrite(os.Getenv("SOURCE_CONTROLLER_LOCALHOST")))

	// Download artifact and extract files to the tmp dir.
	err = artifactFetcher.FetchWithContext(ctx, source.GetArtifact().URL, source.GetArtifact().Digest, tmpDir)
	if err != nil {
		return "", err
	}

	return tmpDir, nil
}

// newSourceNotFoundError returns the NotFound error to use when getSource finds no Flux source.
// getSource returns a nil object, and no error, when the source does not exist. Feeding this error
// to handleReferenceError makes a missing Flux source be handled like any other missing referenced
// resource: NonRetriableError, unless the reference is optional.
func newSourceNotFoundError(sourceKind, sourceName string) error {
	return apierrors.NewNotFound(
		schema.GroupResource{Group: sourcev1.GroupVersion.Group, Resource: strings.ToLower(sourceKind)}, sourceName)
}

func getSource(ctx context.Context, c client.Client, namespace, sourceName, sourceKind string,
) (client.Object, error) {

	namespacedName := types.NamespacedName{
		Namespace: namespace,
		Name:      sourceName,
	}

	switch sourceKind {
	case sourcev1.GitRepositoryKind:
		var repository sourcev1.GitRepository
		err := c.Get(ctx, namespacedName, &repository)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("unable to get source '%s': %w", namespacedName, err)
		}
		return &repository, nil
	case sourcev1.OCIRepositoryKind:
		var repository sourcev1.OCIRepository
		err := c.Get(ctx, namespacedName, &repository)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("unable to get source '%s': %w", namespacedName, err)
		}
		return &repository, nil
	case sourcev1.BucketKind:
		var bucket sourcev1.Bucket
		err := c.Get(ctx, namespacedName, &bucket)
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("unable to get source '%s': %w", namespacedName, err)
		}
		return &bucket, nil
	default:
		return nil, fmt.Errorf("source `%s` kind '%s' not supported",
			sourceName, sourceKind)
	}
}

func isReferencingFluxSource(hc *configv1beta1.HelmChart) bool {
	lowerRepoURL := strings.ToLower(hc.RepositoryURL)
	return strings.HasPrefix(lowerRepoURL, fmt.Sprintf("%s://", gitRepositoryScheme)) ||
		strings.HasPrefix(lowerRepoURL, fmt.Sprintf("%s://", ociRepositoryScheme)) ||
		strings.HasPrefix(lowerRepoURL, fmt.Sprintf("%s://", bucketScheme))
}

// validateFluxSourceNamespace returns an error if clusterSummary is owned by a Profile and the
// instantiated chart references a Flux source outside the Profile namespace.
//
// The Profile reconciler pins the namespace of a Flux source referenced by repositoryURL, but it
// can only do so when the URL starts with the source scheme. A repositoryURL whose scheme is
// produced by a template (e.g. {{ "gitrepository" }}://other/name/path) is not recognized as a
// Flux source at that point, so its namespace is not pinned and only becomes a Flux source
// once the template is instantiated. This must therefore be checked on the instantiated chart.
// A ClusterProfile is admin-level and can reference a source in any namespace.
func validateFluxSourceNamespace(clusterSummary *configv1beta1.ClusterSummary,
	instantiatedChart *configv1beta1.HelmChart) error {

	if !isReferencingFluxSource(instantiatedChart) {
		return nil
	}

	owner, err := configv1beta1.GetProfileOwnerReference(clusterSummary)
	if err != nil || owner.Kind != configv1beta1.ProfileKind {
		return nil
	}

	sourceRef, _, err := getReferencedFluxSourceFromURL(instantiatedChart)
	if err != nil {
		return err
	}

	if sourceRef.Namespace != clusterSummary.Namespace {
		return fmt.Errorf("profile %s/%s can only reference a Flux source in its own namespace. "+
			"repositoryURL %q references namespace %q",
			clusterSummary.Namespace, owner.Name, instantiatedChart.RepositoryURL, sourceRef.Namespace)
	}

	return nil
}

func getReferencedFluxSourceFromURL(hc *configv1beta1.HelmChart) (*corev1.ObjectReference, string, error) {
	const repoURLParts = 2
	parts := strings.SplitN(hc.RepositoryURL, "://", repoURLParts)
	if len(parts) != repoURLParts {
		return nil, "", fmt.Errorf(
			"incorrect format: %q. Expected format sourceKind://sourceNamespace/sourceName/sourcePath",
			hc.RepositoryURL,
		)
	}

	sourceKind := parts[0]
	remainingParts := strings.Split(parts[1], "/")
	if len(remainingParts) < 3 { //nolint: mnd // expected namespace, name and path
		return nil, "", fmt.Errorf(
			"incorrect format: %q. Expected format sourceKind://sourceNamespace/sourceName/sourcePath",
			hc.RepositoryURL,
		)
	}

	sourceNamespace := remainingParts[0]
	sourceName := remainingParts[1]
	sourcePath := strings.Join(remainingParts[2:], "/")

	sourceRef := &corev1.ObjectReference{
		Namespace: sourceNamespace,
		Name:      sourceName,
	}

	switch strings.ToLower(sourceKind) {
	case strings.ToLower(sourcev1.GitRepositoryKind):
		sourceRef.Kind = sourcev1.GitRepositoryKind
		sourceRef.APIVersion = sourcev1.GroupVersion.String()
	case strings.ToLower(sourcev1.OCIRepositoryKind):
		sourceRef.Kind = sourcev1.OCIRepositoryKind
		sourceRef.APIVersion = sourcev1.GroupVersion.String()
	case strings.ToLower(sourcev1.BucketKind):
		sourceRef.Kind = sourcev1.BucketKind
		sourceRef.APIVersion = sourcev1.GroupVersion.String()
	}
	return sourceRef, sourcePath, nil
}
