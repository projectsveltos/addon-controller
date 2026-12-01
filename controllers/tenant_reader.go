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
	"fmt"
	"sync"

	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
)

// tenantReaders caches, per ServiceAccount (key: namespace/name), the client reading as that
// ServiceAccount. A client is cheap (the HTTP transport is shared with the management client)
// but building one for every read would be wasteful. The entry never goes stale: the
// impersonated identity is derived from the key and the management cluster configuration does
// not change while the process runs.
var (
	tenantReaders sync.Map
)

// tenantReadClient is the client used to read what a ClusterSummary of a tenant references.
// A tenant is a ClusterProfile/Profile with the ServiceAccount labels set.
//
// ConfigMaps, Secrets and Flux sources (policyRefs, kustomizationRefs, valuesFrom, patchesFrom,
// registry credentials...) are read as the ServiceAccount, so Kubernetes RBAC decides what a
// tenant can reference. Any other read (the Cluster, needed to instantiate names and namespaces)
// is done with the addon-controller own permissions: a tenant is not expected to have access
// to those.
type tenantReadClient struct {
	// client is the management cluster client: reads everything but the referenced resources
	client.Client
	// serviceAccountReader reads as the tenant ServiceAccount
	serviceAccountReader client.Client
}

func (t *tenantReadClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object,
	opts ...client.GetOption) error {

	if isReferencedResource(obj) {
		return t.serviceAccountReader.Get(ctx, key, obj, opts...)
	}

	return t.Client.Get(ctx, key, obj, opts...)
}

// isReferencedResource returns true for the kinds a tenant can reference.
func isReferencedResource(obj client.Object) bool {
	switch obj.(type) {
	case *corev1.ConfigMap, *corev1.Secret,
		*sourcev1.GitRepository, *sourcev1.OCIRepository, *sourcev1.Bucket:

		return true
	default:
		return false
	}
}

// getReferenceClient returns the client to use to read the resources referenced by clusterSummary.
// When the ClusterSummary has no ServiceAccount labels (platform admin), c is returned: nothing
// changes. Otherwise the referenced resources are read as the ServiceAccount.
// validateClusterSummaryAdmin has already rejected empty or incomplete labels by the time any
// feature is processed.
func getReferenceClient(c client.Client, clusterSummary *configv1beta1.ClusterSummary,
) (client.Client, error) {

	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	if adminName == "" {
		return c, nil
	}

	serviceAccountReader, err := getServiceAccountReader(adminNamespace, adminName)
	if err != nil {
		return nil, err
	}

	return &tenantReadClient{Client: c, serviceAccountReader: serviceAccountReader}, nil
}

// getReferenceConfig returns the rest config to read, with a dynamic client, the resources
// referenced by clusterSummary (templateResourceRefs): the management cluster one for a platform
// admin, the one impersonating the ServiceAccount for a tenant.
func getReferenceConfig(clusterSummary *configv1beta1.ClusterSummary) *rest.Config {
	adminNamespace, adminName := getClusterSummaryAdmin(clusterSummary)
	if adminName == "" {
		return getManagementClusterConfig()
	}

	return getServiceAccountConfig(adminNamespace, adminName)
}

func getServiceAccountConfig(serviceAccountNamespace, serviceAccountName string) *rest.Config {
	config := rest.CopyConfig(getManagementClusterConfig())
	config.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%s:%s", serviceAccountNamespace, serviceAccountName),
	}

	return config
}

func getServiceAccountReader(serviceAccountNamespace, serviceAccountName string) (client.Client, error) {
	key := fmt.Sprintf("%s/%s", serviceAccountNamespace, serviceAccountName)
	if reader, ok := tenantReaders.Load(key); ok {
		return reader.(client.Client), nil
	}

	config := getServiceAccountConfig(serviceAccountNamespace, serviceAccountName)

	// The mapper is shared with the management client: no discovery is needed to build this client
	managementClient := getManagementClusterClient()
	reader, err := client.New(config, client.Options{
		Scheme: managementClient.Scheme(),
		Mapper: managementClient.RESTMapper(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create client for ServiceAccount %s: %w", key, err)
	}

	tenantReaders.Store(key, reader)
	return reader, nil
}
