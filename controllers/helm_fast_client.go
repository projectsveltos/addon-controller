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
	"io"
	"sync"
	"sync/atomic"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/kube"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/resource"
)

const (
	maxHelmParallelApply = 16
	defaultWaveSliceCap  = 4
)

// wrapActionConfigFast wraps actionConfig.KubeClient with fastHelmKubeClient.
// Capabilities are left nil so Helm refreshes them after installing CRDs and
// charts gating objects on .Capabilities.APIVersions.Has see newly added CRDs.
func wrapActionConfigFast(actionConfig *action.Configuration) {
	if actionConfig == nil {
		return
	}
	if kc, ok := actionConfig.KubeClient.(*kube.Client); ok {
		actionConfig.KubeClient = &fastHelmKubeClient{Client: kc}
	}
}

// enableFastSSAUpgrade enables parallel SSA updates on actionConfig's
// fastHelmKubeClient and returns a restore function. Callers must only enable
// this for non-DryRun, non-ForceReplace upgrades whose previous release used SSA.
func enableFastSSAUpgrade(actionConfig *action.Configuration) func() {
	if actionConfig == nil {
		return func() {}
	}
	fk, ok := actionConfig.KubeClient.(*fastHelmKubeClient)
	if !ok {
		return func() {}
	}
	prev := fk.fastSSAUpdate.Swap(true)
	return func() {
		fk.fastSSAUpdate.Store(prev)
	}
}

// fastHelmKubeClient wraps Helm's *kube.Client to:
//   - skip the redundant /version ping in IsReachable (real API calls surface unreachability immediately),
//   - skip client-side OpenAPI schema downloads in Build (server-side Strict SSA validates on apply),
//   - skip per-object pre-GETs and apply consecutive same-kind resource waves concurrently during
//     steady-state SSA upgrades when no resources are being deleted.
type fastHelmKubeClient struct {
	*kube.Client
	fastSSAUpdate atomic.Bool
}

func (f *fastHelmKubeClient) IsReachable() error {
	return nil
}

func (f *fastHelmKubeClient) Build(reader io.Reader, _ bool) (kube.ResourceList, error) {
	return f.Client.Build(reader, false)
}

func (f *fastHelmKubeClient) Update(originals, targets kube.ResourceList,
	options ...kube.ClientUpdateOption) (*kube.Result, error) {

	if !f.fastSSAUpdate.Load() || len(originals.Difference(targets)) > 0 {
		return f.Client.Update(originals, targets, options...)
	}

	origSet := make(map[helmResourceKey]struct{}, len(originals))
	for _, info := range originals {
		origSet[helmInfoKey(info)] = struct{}{}
	}

	ssaOpts := []kube.ClientCreateOption{kube.ClientCreateOptionServerSideApply(true, true)}
	res := &kube.Result{
		Created: make(kube.ResourceList, 0),
		Updated: make(kube.ResourceList, 0, len(targets)),
	}

	for _, wave := range splitSameKindWaves(targets) {
		applied, err := f.applyWaveParallel(wave, ssaOpts...)
		for _, info := range applied {
			if _, existed := origSet[helmInfoKey(info)]; existed {
				res.Updated = append(res.Updated, info)
			} else {
				res.Created = append(res.Created, info)
			}
		}
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

func (f *fastHelmKubeClient) applyWaveParallel(wave kube.ResourceList,
	options ...kube.ClientCreateOption) (kube.ResourceList, error) {

	if len(wave) == 1 {
		if _, err := f.Create(wave, options...); err != nil {
			return nil, err
		}
		return wave, nil
	}

	errs := make([]error, len(wave))
	sem := make(chan struct{}, min(maxHelmParallelApply, len(wave)))
	var wg sync.WaitGroup
	for i, info := range wave {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, item *resource.Info) {
			defer wg.Done()
			defer func() { <-sem }()
			_, errs[idx] = f.Create(kube.ResourceList{item}, options...)
		}(i, info)
	}
	wg.Wait()

	succeeded := make(kube.ResourceList, 0, len(wave))
	var firstErr error
	for i, info := range wave {
		if errs[i] != nil {
			if firstErr == nil {
				firstErr = errs[i]
			}
			continue
		}
		succeeded = append(succeeded, info)
	}
	return succeeded, firstErr
}

type helmResourceKey struct {
	gvk       schema.GroupVersionKind
	namespace string
	name      string
}

func helmInfoKey(info *resource.Info) helmResourceKey {
	if info == nil {
		return helmResourceKey{}
	}
	var gvk schema.GroupVersionKind
	if info.Mapping != nil {
		gvk = info.Mapping.GroupVersionKind
	} else if info.Object != nil {
		gvk = info.Object.GetObjectKind().GroupVersionKind()
	}
	return helmResourceKey{
		gvk:       gvk,
		namespace: info.Namespace,
		name:      info.Name,
	}
}

// splitSameKindWaves partitions resources into contiguous runs sharing the same GVK
// with no duplicate (GVK, namespace, name) within a wave, preserving Helm's install order.
func splitSameKindWaves(resources kube.ResourceList) []kube.ResourceList {
	if len(resources) == 0 {
		return nil
	}
	waves := make([]kube.ResourceList, 0, defaultWaveSliceCap)
	start := 0
	curGVK := helmInfoKey(resources[0]).gvk
	seen := map[helmResourceKey]struct{}{helmInfoKey(resources[0]): {}}

	for i := 1; i < len(resources); i++ {
		k := helmInfoKey(resources[i])
		_, dup := seen[k]
		if k.gvk != curGVK || dup {
			waves = append(waves, resources[start:i])
			start = i
			curGVK = k.gvk
			clear(seen)
		}
		seen[k] = struct{}{}
	}
	waves = append(waves, resources[start:])
	return waves
}
