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

package controllers

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	memory "k8s.io/client-go/discovery/cached"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
)

var (
	managementClusterClient client.Client
	// managementClusterAPIReader reads from the API server, never from a cache
	managementClusterAPIReader client.Reader

	managementClusterConfig          *rest.Config
	managementClusterConfigHost      string
	managementClusterDynamicClient   dynamic.Interface
	managementClusterMapper          *restmapper.DeferredDiscoveryRESTMapper
	managementClusterCachedDiscovery discovery.CachedDiscoveryInterface

	sveltosNamespace         string
	driftdetectionConfigMap  string
	luaConfigMap             string
	capiOnboardAnnotation    string
	driftDetectionRegistry   string
	agentInMgmtCluster       bool
	sveltosAgentDisabled     bool
	agentClustersPerInstance int
	luaCallStackSize         int
	luaRegistrySize          int
)

func SetManagementClusterAccess(c client.Client, config *rest.Config, dc *discovery.DiscoveryClient) {
	managementClusterClient = c
	managementClusterConfig = config
	managementClusterConfigHost = ""
	managementClusterDynamicClient = nil
	if config != nil {
		managementClusterConfigHost = config.Host
		if dynClient, err := dynamic.NewForConfig(config); err == nil {
			managementClusterDynamicClient = dynClient
		}
	}

	managementClusterCachedDiscovery = memory.NewMemCacheClient(dc)
	managementClusterMapper = restmapper.NewDeferredDiscoveryRESTMapper(managementClusterCachedDiscovery)
}

func isManagementClusterRestConfig(restConfig *rest.Config) bool {
	return restConfig != nil &&
		managementClusterMapper != nil &&
		managementClusterConfigHost != "" &&
		restConfig.Host == managementClusterConfigHost
}

func isUnimpersonatedManagementConfig(restConfig *rest.Config) bool {
	return isManagementClusterRestConfig(restConfig) &&
		managementClusterDynamicClient != nil &&
		restConfig.Impersonate.UserName == "" &&
		len(restConfig.Impersonate.Groups) == 0 &&
		len(restConfig.Impersonate.Extra) == 0 &&
		restConfig.Impersonate.UID == ""
}

// getManagementClusterDynamicResourceInterface resolves gvk through the cached
// management-cluster RESTMapper (resetting once on NoMatchError for newly
// installed CRDs) and builds a dynamic.ResourceInterface using restConfig.
// Reuses managementClusterDynamicClient when restConfig is unimpersonated, and
// falls back to k8s_utils.GetDynamicResourceInterface for non-matching hosts.
func getManagementClusterDynamicResourceInterface(restConfig *rest.Config,
	gvk schema.GroupVersionKind, namespace string) (dynamic.ResourceInterface, error) {

	if !isManagementClusterRestConfig(restConfig) {
		return k8s_utils.GetDynamicResourceInterface(restConfig, gvk, namespace)
	}

	mapping, err := managementClusterMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil && meta.IsNoMatchError(err) {
		invalidateManagementClusterCachedDiscover()
		resetManagementClusterMapper()
		mapping, err = managementClusterMapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	}
	if err != nil {
		return nil, err
	}

	var dynClient dynamic.Interface
	if isUnimpersonatedManagementConfig(restConfig) {
		dynClient = managementClusterDynamicClient
	} else {
		dynClient, err = dynamic.NewForConfig(restConfig)
		if err != nil {
			return nil, err
		}
	}

	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		return dynClient.Resource(mapping.Resource).Namespace(namespace), nil
	}
	return dynClient.Resource(mapping.Resource), nil
}

// SetManagementClusterAPIReader sets the reader, not served from a cache, used to decide in which
// drift-detection-manager group a cluster is placed. Without it the client passed to the
// functions managing the groups is used.
func SetManagementClusterAPIReader(reader client.Reader) {
	managementClusterAPIReader = reader
	resetDriftDetectionAssigner()
}

func SetDriftdetectionConfigMap(name string) {
	driftdetectionConfigMap = name
}

func SetLuaConfigMap(name string) {
	luaConfigMap = name
}

func SetLuaCallStackSize(callStackSize int) {
	luaCallStackSize = callStackSize
}

func SetLuaRegistrySize(registrySize int) {
	luaRegistrySize = registrySize
}

func SetCAPIOnboardAnnotation(key string) {
	capiOnboardAnnotation = key
}

func SetDriftDetectionRegistry(reg string) {
	driftDetectionRegistry = reg
}

func SetAgentInMgmtCluster(isInMgmtCluster bool) {
	agentInMgmtCluster = isInMgmtCluster
}

// SetSveltosAgentDisabled sets whether sveltos-agent is not deployed in the clusters (classifier is
// started with --disable-sveltos-agent). Features relying on it (health monitoring, reloader) are disabled.
func SetSveltosAgentDisabled(disabled bool) {
	sveltosAgentDisabled = disabled
}

// SetAgentClustersPerInstance sets how many clusters one agent instance serves in agentless mode.
// A value lower than 2 keeps one instance per cluster.
func SetAgentClustersPerInstance(clustersPerInstance int) {
	agentClustersPerInstance = clustersPerInstance
}

func SetSveltosNamespace(namespace string) {
	sveltosNamespace = namespace
}

func getManagementClusterConfig() *rest.Config {
	return managementClusterConfig
}

func getManagementClusterClient() client.Client {
	return managementClusterClient
}

func getManagementClusterMapper() *restmapper.DeferredDiscoveryRESTMapper {
	return managementClusterMapper
}

func getDriftDetectionConfigMap() string {
	return driftdetectionConfigMap
}

func getLuaConfigMap() string {
	return luaConfigMap
}

func getLuaCallStackSize() int {
	return luaCallStackSize
}

func getLuaRegistrySize() int {
	return luaRegistrySize
}

func getCAPIOnboardAnnotation() string {
	return capiOnboardAnnotation
}

func getDriftDetectionRegistry() string {
	return driftDetectionRegistry
}

func getAgentClustersPerInstance() int {
	return agentClustersPerInstance
}

func getSveltosAgentDisabled() bool {
	return sveltosAgentDisabled
}

func getAgentInMgmtCluster() bool {
	return agentInMgmtCluster
}

func getSveltosNamespace() string {
	return sveltosNamespace
}

func updateResourceNamespace(policy *unstructured.Unstructured, namespace string) error {
	if policy.GetKind() == namespaceKind {
		policy.SetName(namespace)
		return nil
	}

	if policy.GetNamespace() != "" {
		policy.SetNamespace(namespace)
	}

	if policy.GetKind() != clusterRoleBindingKind {
		return nil
	}

	subjects, found, err := unstructured.NestedSlice(policy.Object, "subjects")
	if err != nil || !found {
		return err
	}

	for i := range subjects {
		subject, ok := subjects[i].(map[string]interface{})
		if !ok {
			continue
		}
		if subject["kind"] == "ServiceAccount" {
			subject["namespace"] = namespace
			subjects[i] = subject
		}
	}

	return unstructured.SetNestedSlice(policy.Object, subjects, "subjects")
}

func resetManagementClusterMapper() {
	managementClusterMapper.Reset()
}

func invalidateManagementClusterCachedDiscover() {
	managementClusterCachedDiscovery.Invalidate()
}

func collectDriftDetectionConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	c := getManagementClusterClient()
	configMap := &corev1.ConfigMap{}

	err := c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: getDriftDetectionConfigMap()},
		configMap)
	if err != nil {
		return nil, err
	}

	return configMap, nil
}

func collectLuaConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	c := getManagementClusterClient()
	configMap := &corev1.ConfigMap{}

	err := c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: getLuaConfigMap()},
		configMap)
	if err != nil {
		return nil, err
	}

	return configMap, nil
}
