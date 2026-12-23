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
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clustercache"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
)

const (
	driftManagerFingerprintTTL  = 5 * time.Minute
	driftManagerCacheMaxEntries = 4096
)

type driftManagerCacheKey struct {
	clusterType        libsveltosv1beta1.ClusterType
	clusterNamespace   string
	clusterName        string
	startInMgmtCluster bool
}

type driftManagerCacheEntry struct {
	fingerprint [32]byte
	expiresAt   time.Time
}

var (
	driftManagerCacheMu sync.RWMutex
	driftManagerCache   = map[driftManagerCacheKey]driftManagerCacheEntry{}
)

func computeDriftManagerFingerprint(startInMgmtCluster, grouped bool, shardKey, sveltosNS, registry string,
	watchNamespaces []string, patches []libsveltosv1beta1.Patch, targetIdentity string) [32]byte {

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%v|%v|%s|%s|%s|%s|",
		startInMgmtCluster, grouped, shardKey, sveltosNS, registry, targetIdentity)
	for _, ns := range watchNamespaces {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ns))
	}
	if len(patches) > 0 {
		if b, err := json.Marshal(patches); err == nil {
			_, _ = h.Write([]byte{1})
			_, _ = h.Write(b)
		}
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func isDriftManagerFingerprintFresh(key driftManagerCacheKey, fp [32]byte) bool {
	driftManagerCacheMu.RLock()
	entry, ok := driftManagerCache[key]
	driftManagerCacheMu.RUnlock()
	return ok && entry.fingerprint == fp && time.Now().Before(entry.expiresAt)
}

func recordDriftManagerFingerprint(key driftManagerCacheKey, fp [32]byte) {
	driftManagerCacheMu.Lock()
	if len(driftManagerCache) >= driftManagerCacheMaxEntries {
		clear(driftManagerCache)
	}
	driftManagerCache[key] = driftManagerCacheEntry{
		fingerprint: fp,
		expiresAt:   time.Now().Add(driftManagerFingerprintTTL),
	}
	driftManagerCacheMu.Unlock()
}

func forgetDriftManagerFingerprint(clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType) {
	driftManagerCacheMu.Lock()
	delete(driftManagerCache, driftManagerCacheKey{
		clusterType:        clusterType,
		clusterNamespace:   clusterNamespace,
		clusterName:        clusterName,
		startInMgmtCluster: false,
	})
	delete(driftManagerCache, driftManagerCacheKey{
		clusterType:        clusterType,
		clusterNamespace:   clusterNamespace,
		clusterName:        clusterName,
		startInMgmtCluster: true,
	})
	driftManagerCacheMu.Unlock()
}

func clearDriftManagerFingerprintCache() {
	driftManagerCacheMu.Lock()
	clear(driftManagerCache)
	driftManagerCacheMu.Unlock()
}

// buildDriftManagerFingerprint computes a cache key and fingerprint for the current
// drift-detection-manager configuration. ok is false if pull mode is active or the
// target cluster identity cannot be determined (in which case callers skip caching).
func buildDriftManagerFingerprint(ctx context.Context, c client.Client,
	clusterNamespace, clusterName string, clusterType libsveltosv1beta1.ClusterType,
	isPullMode, startInMgmtCluster bool, watchNamespaces []string, patches []libsveltosv1beta1.Patch,
	logger logr.Logger,
) (key driftManagerCacheKey, fp [32]byte, shardKey string, ok bool, err error) {

	if isPullMode {
		return key, fp, "", false, nil
	}

	grouped := startInMgmtCluster && isDriftDetectionGroupingEnabled()
	cluster, clusterErr := clusterproxy.GetCluster(ctx, c, clusterNamespace, clusterName, clusterType)
	if clusterErr != nil {
		if grouped {
			return key, fp, "", false, clusterErr
		}
		return key, fp, "", false, nil
	}

	if grouped {
		shardKey = cluster.GetAnnotations()[libsveltosv1beta1.ShardAnnotation]
	}

	targetIdentity := string(cluster.GetUID())
	if !startInMgmtCluster {
		remoteCfg, cfgErr := clustercache.GetManager().GetKubernetesRestConfig(ctx, getManagementClusterClient(),
			clusterNamespace, clusterName, "", "", clusterType, logger)
		if cfgErr != nil || remoteCfg == nil {
			return key, fp, shardKey, false, nil
		}
		targetIdentity += "|" + remoteCfg.Host
	}

	key = driftManagerCacheKey{
		clusterType:        clusterType,
		clusterNamespace:   clusterNamespace,
		clusterName:        clusterName,
		startInMgmtCluster: startInMgmtCluster,
	}
	fp = computeDriftManagerFingerprint(startInMgmtCluster, grouped, shardKey,
		getSveltosNamespace(), getDriftDetectionRegistry(), watchNamespaces, patches, targetIdentity)
	return key, fp, shardKey, true, nil
}
