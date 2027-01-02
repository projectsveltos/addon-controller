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
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configv1beta1 "github.com/projectsveltos/addon-controller/api/v1beta1"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

const (
	maxParallelPolicyApplies = 16
	defaultPolicyWaveCap     = 4
)

type policyDeployParams struct {
	deployingToMgmtCluster bool
	destConfig             *rest.Config
	destClient             client.Client
	referencedObject       *corev1.ObjectReference
	profile                client.Object
	profileTier            int32
	referenceTier          int32
	skipNamespaceCreation  bool
	forceRecreate          bool
	featureID              libsveltosv1beta1.FeatureID
	clusterSummary         *configv1beta1.ClusterSummary
	subresources           []string
	logger                 logr.Logger
}

type policyDeployResult struct {
	reports     []libsveltosv1beta1.ResourceReport
	conflictMsg string
	continueErr string
	fatalErr    error
}

// splitSameGVKRuns partitions policies into contiguous runs sharing the same
// GroupVersionKind, preserving order across kinds. CustomResourceDefinitions
// are always placed in single-element runs so they are applied serially before
// any dependent custom resources.
func splitSameGVKRuns(policies []*unstructured.Unstructured) [][]*unstructured.Unstructured {
	if len(policies) == 0 {
		return nil
	}

	runs := make([][]*unstructured.Unstructured, 0, defaultPolicyWaveCap)
	start := 0
	curGVK := policies[0].GroupVersionKind()
	curIsCRD := isCustomResourceDefinition(policies[0])

	for i := 1; i < len(policies); i++ {
		gvk := policies[i].GroupVersionKind()
		isCRD := isCustomResourceDefinition(policies[i])
		if curIsCRD || isCRD || gvk != curGVK {
			runs = append(runs, policies[start:i])
			start = i
			curGVK = gvk
			curIsCRD = isCRD
		}
	}
	runs = append(runs, policies[start:])
	return runs
}

// splitUniquePolicyWaves partitions a same-GVK run (whose namespaces have already
// been finalized by adjustNamespace) into contiguous sub-waves containing no
// duplicate (namespace, name) pairs.
func splitUniquePolicyWaves(policies []*unstructured.Unstructured) [][]*unstructured.Unstructured {
	if len(policies) == 0 {
		return nil
	}

	waves := make([][]*unstructured.Unstructured, 0, 1)
	start := 0
	seen := map[types.NamespacedName]struct{}{
		{Namespace: policies[0].GetNamespace(), Name: policies[0].GetName()}: {},
	}

	for i := 1; i < len(policies); i++ {
		key := types.NamespacedName{Namespace: policies[i].GetNamespace(), Name: policies[i].GetName()}
		if _, dup := seen[key]; dup {
			waves = append(waves, policies[start:i])
			start = i
			clear(seen)
		}
		seen[key] = struct{}{}
	}
	waves = append(waves, policies[start:])
	return waves
}

func deployPolicyWave(ctx context.Context, wave []*unstructured.Unstructured,
	params *policyDeployParams) []policyDeployResult {

	results := make([]policyDeployResult, len(wave))
	var requeueMu sync.Mutex

	// Resolve one dynamic.ResourceInterface per unique namespace for this same-GVK
	// wave so management-cluster and tenant paths do not trigger concurrent discovery
	// bursts or bypass shared client rate limiting.
	drs := make([]dynamic.ResourceInterface, len(wave))
	drByNS := make(map[string]dynamic.ResourceInterface, 1)
	for i, policy := range wave {
		ns := policy.GetNamespace()
		dr, ok := drByNS[ns]
		if !ok {
			var err error
			dr, err = getDynamicResourceInterface(ctx, params.deployingToMgmtCluster, params.destConfig,
				params.clusterSummary, policy.GroupVersionKind(), ns, params.logger)
			if err != nil {
				errorPrefix := fmt.Sprintf("deploying resource %s %s/%s (deploy to management cluster: %v) failed",
					policy.GetKind(), ns, policy.GetName(), params.deployingToMgmtCluster)
				results[i].fatalErr = fmt.Errorf("%s: %w", errorPrefix, err)
				return results
			}
			drByNS[ns] = dr
		}
		drs[i] = dr
	}

	if len(wave) == 1 {
		results[0] = deploySinglePolicy(ctx, wave[0], drs[0], params, &requeueMu)
		return results
	}

	sem := make(chan struct{}, min(maxParallelPolicyApplies, len(wave)))
	var stopLaunching atomic.Bool
	var wg sync.WaitGroup
launch:
	for i, policy := range wave {
		if stopLaunching.Load() {
			break
		}
		if ctx.Err() != nil {
			results[i].fatalErr = ctx.Err()
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			results[i].fatalErr = ctx.Err()
			break launch
		}
		if stopLaunching.Load() {
			<-sem
			break
		}
		if ctx.Err() != nil {
			<-sem
			results[i].fatalErr = ctx.Err()
			break
		}
		wg.Add(1)
		go func(idx int, p *unstructured.Unstructured, dr dynamic.ResourceInterface) {
			defer wg.Done()
			defer func() { <-sem }()
			r := deploySinglePolicy(ctx, p, dr, params, &requeueMu)
			results[idx] = r
			if r.fatalErr != nil {
				stopLaunching.Store(true)
			}
		}(i, policy, drs[i])
	}
	wg.Wait()
	return results
}

func deploySinglePolicy(ctx context.Context, policy *unstructured.Unstructured, dr dynamic.ResourceInterface,
	params *policyDeployParams, requeueMu *sync.Mutex) policyDeployResult {

	var res policyDeployResult
	clusterSummary := params.clusterSummary
	isDryRun := clusterSummary.Spec.ClusterProfileSpec.SyncMode == configv1beta1.SyncModeDryRun
	errorPrefix := fmt.Sprintf("deploying resource %s %s/%s (deploy to management cluster: %v) failed",
		policy.GetKind(), policy.GetNamespace(), policy.GetName(), params.deployingToMgmtCluster)

	params.logger.V(logs.LogDebug).Info(fmt.Sprintf("deploying resource %s %s/%s (deploy to management cluster: %v)",
		policy.GetKind(), policy.GetNamespace(), policy.GetName(), params.deployingToMgmtCluster))

	resource, policyHash := deployer.GetResource(policy, deployer.HasIgnoreConfigurationDriftAnnotation(policy),
		params.referencedObject, params.profile, params.profileTier, params.referenceTier,
		string(params.featureID), params.logger)

	resourceInfo, requeue, err := deployer.CanDeployResource(
		ctx,
		dr,
		policy,
		params.referencedObject,
		params.profile,
		params.profileTier,
		params.referenceTier,
		clusterSummary.Spec.ClusterProfileSpec.TransitionFrom,
		params.logger,
	)
	if err != nil {
		var conflictErr *deployer.ConflictError
		if errors.As(err, &conflictErr) {
			conflictResourceReport := deployer.GenerateConflictResourceReport(ctx, dr, resource)
			if isDryRun {
				res.reports = append(res.reports, *conflictResourceReport)
				return res
			}
			res.conflictMsg = conflictResourceReport.Message
			if !clusterSummary.Spec.ClusterProfileSpec.ContinueOnConflict {
				res.fatalErr = deployer.NewConflictError(conflictResourceReport.Message)
			}
			return res
		}
		res.fatalErr = fmt.Errorf("%s: %w", errorPrefix, err)
		return res
	}

	deployer.AddMetadata(policy, resourceInfo.GetResourceVersion(), params.profile,
		clusterSummary.Spec.ClusterProfileSpec.ExtraLabels, clusterSummary.Spec.ClusterProfileSpec.ExtraAnnotations)

	addStaleResourceScopingAnnotations(policy, params.deployingToMgmtCluster, clusterSummary)

	if requeue && !isDryRun {
		// Serialize and retry old-owner requeues on 409 conflicts: back-to-back takeovers
		// of resources from the same previous owner can read a stale ClusterSummary RV from
		// the informer cache right after the prior requeue updated its status.
		requeueMu.Lock()
		requeueErr := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			return requeueAllOldOwners(ctx, resourceInfo, params.featureID, clusterSummary, params.logger)
		})
		requeueMu.Unlock()
		if requeueErr != nil {
			res.fatalErr = fmt.Errorf("%s: %w", errorPrefix, requeueErr)
			return res
		}
	}

	updatedPolicy, err := updateResourceCreatingNamespace(ctx, params.destClient, dr, clusterSummary,
		params.forceRecreate, params.skipNamespaceCreation, policy, params.subresources, params.logger)
	if updatedPolicy != nil {
		resource.LastAppliedTime = &metav1.Time{Time: time.Now()}
		res.reports = append(res.reports, *deployer.GenerateResourceReport(policyHash, resourceInfo, updatedPolicy, resource))
	}

	if err != nil {
		params.logger.Error(err, fmt.Sprintf("failed to deploy resource %s %s/%s",
			policy.GetKind(), policy.GetNamespace(), policy.GetName()))
		res.reports = recordResourceApplyError(res.reports, clusterSummary.Spec.ClusterProfileSpec.SyncMode, resource, err)
		if clusterSummary.Spec.ClusterProfileSpec.ContinueOnError {
			res.continueErr = fmt.Sprintf("%s: %v", errorPrefix, err)
			return res
		}
		res.fatalErr = fmt.Errorf("%s: %w", errorPrefix, err)
		return res
	}

	return res
}
