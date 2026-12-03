/*
Copyright 2026. projectsveltos.io. All rights reserved.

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
	"sort"

	corev1 "k8s.io/api/core/v1"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
)

const (
	// shortHashLength is the number of hex characters kept of the hash of a referenced resource.
	// A short hash is enough: it is used to tell which resource changed after the hash of the whole
	// configuration already told that something changed. If the hashes of two different contents ever
	// collided, the change would still be reported, just not attributed to the resource.
	shortHashLength = 8
)

// getShortHash returns a short hash of content
func getShortHash(content string) string {
	hash := sha256.Sum256([]byte(content))
	return hex.EncodeToString(hash[:])[:shortHashLength]
}

// newReferenceHash returns the ReferenceHash of a referenced resource, given its content.
func newReferenceHash(source configv1beta1.ReferenceSource, reference *corev1.ObjectReference,
	content string) configv1beta1.ReferenceHash {

	return configv1beta1.ReferenceHash{
		Source:    source,
		Kind:      reference.Kind,
		Namespace: reference.Namespace,
		Name:      reference.Name,
		Hash:      getShortHash(content),
	}
}

// getTemplateResourceReferenceHashes returns the ReferenceHash of each resource in the management cluster
// referenced in the TemplateResourceRefs section. Their content is part of the hash of every feature.
func getTemplateResourceReferenceHashes(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
) ([]configv1beta1.ReferenceHash, error) {

	mgmtResources, err := collectTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		return nil, err
	}

	references := make([]configv1beta1.ReferenceHash, 0, len(mgmtResources))
	for _, resource := range mgmtResources {
		content, err := getUnstructuredHash(resource)
		if err != nil {
			return nil, err
		}

		reference := &corev1.ObjectReference{
			Kind: resource.GetKind(), Namespace: resource.GetNamespace(), Name: resource.GetName(),
		}
		references = append(references,
			newReferenceHash(configv1beta1.ReferenceSourceTemplateResourceRef, reference, content))
	}

	sortReferenceHashes(references)

	return references, nil
}

// sortReferenceHashes sorts references so the result does not depend on the order resources were
// collected in. This keeps the status stable when nothing changed.
func sortReferenceHashes(references []configv1beta1.ReferenceHash) {
	sort.Slice(references, func(i, j int) bool {
		a, b := &references[i], &references[j]
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
}
