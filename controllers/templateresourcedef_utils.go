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
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	libsveltostemplate "github.com/projectsveltos/libsveltos/lib/template"
)

// The TemplateResource namespace can be specified or it will inherit the cluster namespace
func getTemplateResourceNamespace(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	ref *configv1beta1.TemplateResourceRef) (string, error) {

	return libsveltostemplate.GetReferenceResourceNamespace(ctx, getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, ref.Resource.Namespace,
		clusterSummary.Spec.ClusterType)
}

// Resources referenced in the management cluster can have their name expressed in function
// of cluster field
func getTemplateResourceName(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
	ref *configv1beta1.TemplateResourceRef) (string, error) {

	return libsveltostemplate.GetReferenceResourceName(ctx, getManagementClusterClient(),
		clusterSummary.Spec.ClusterNamespace, clusterSummary.Spec.ClusterName, ref.Resource.Name,
		clusterSummary.Spec.ClusterType)
}

// collectTemplateResourceRefs collects clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs
// from management cluster
func collectTemplateResourceRefs(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
) (map[string]*unstructured.Unstructured, error) {

	cache := getInitPassCache(ctx)
	if cache == nil {
		return fetchTemplateResourceRefs(ctx, clusterSummary)
	}

	// Callers are free to modify the resources they get (instantiating a template does, for instance:
	// it clears managedFields, resourceVersion and uid in place), so the cache keeps its own copy
	// and always hands out copies.
	cacheKey := templateResourcesCacheKey(clusterSummary)
	if cached, ok := cache.templateResources[cacheKey]; ok {
		return deepCopyTemplateResources(cached), nil
	}

	result, err := fetchTemplateResourceRefs(ctx, clusterSummary)
	if err != nil {
		return nil, err
	}

	cache.templateResources[cacheKey] = deepCopyTemplateResources(result)
	return result, nil
}

func deepCopyTemplateResources(resources map[string]*unstructured.Unstructured,
) map[string]*unstructured.Unstructured {

	if resources == nil {
		return nil
	}

	result := make(map[string]*unstructured.Unstructured, len(resources))
	for identifier, resource := range resources {
		result[identifier] = resource.DeepCopy()
	}
	return result
}

func fetchTemplateResourceRefs(ctx context.Context, clusterSummary *configv1beta1.ClusterSummary,
) (map[string]*unstructured.Unstructured, error) {

	if clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs == nil {
		return nil, nil
	}

	restConfig := getReferenceConfig(clusterSummary)

	result := make(map[string]*unstructured.Unstructured)
	for i := range clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs {
		ref := clusterSummary.Spec.ClusterProfileSpec.TemplateResourceRefs[i]
		var err error
		ref.Resource.Namespace, err = getTemplateResourceNamespace(ctx, clusterSummary, &ref)
		if err != nil {
			return nil, err
		}
		ref.Resource.Name, err = getTemplateResourceName(ctx, clusterSummary, &ref)
		if err != nil {
			return nil, err
		}

		dr, err := k8s_utils.GetDynamicResourceInterface(restConfig, ref.Resource.GroupVersionKind(), ref.Resource.Namespace)
		if err != nil {
			return nil, err
		}

		var u *unstructured.Unstructured
		u, err = dr.Get(ctx, ref.Resource.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) && ref.Optional {
				continue
			}
			if apierrors.IsNotFound(err) {
				// Wrap with a descriptive message so callers can surface a clear failure.
				// Use %w so apierrors.IsNotFound still returns true for existing callers.
				return nil, fmt.Errorf("referenced resource: %s %s/%s does not exist: %w",
					ref.Resource.Kind, ref.Resource.Namespace, ref.Resource.Name, err)
			}
			return nil, err
		}

		if len(ref.WatchFields) > 0 {
			u = extractWatchedFields(u, ref.WatchFields)
		} else if ref.IgnoreStatusChanges {
			unstructured.RemoveNestedField(u.Object, "status")
			// Status update changes resourceVersion and managedFields. Since the goal
			// is to ignore status changes, implicitly remove those fields
			unstructured.RemoveNestedField(u.Object, "metadata", "resourceVersion")
			unstructured.RemoveNestedField(u.Object, "metadata", "managedFields")
		}

		result[ref.Identifier] = u
	}

	return result, nil
}

// extractWatchedFields returns a new Unstructured that contains only the field
// paths listed in watchFields. Paths are dot-separated (e.g. "status.readyReplicas").
// Missing or unreadable paths are silently skipped.
func extractWatchedFields(u *unstructured.Unstructured, watchFields []string) *unstructured.Unstructured {
	extracted := map[string]interface{}{}
	for _, path := range watchFields {
		parts := strings.Split(path, ".")
		val, found, err := unstructured.NestedFieldNoCopy(u.Object, parts...)
		if err != nil || !found {
			continue
		}
		_ = unstructured.SetNestedField(extracted, val, parts...)
	}
	return &unstructured.Unstructured{Object: extracted}
}
