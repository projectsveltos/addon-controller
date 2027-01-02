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
	"time"

	"github.com/go-logr/logr"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

// A ClusterProfile/Profile/ClusterSet/Set with spec.restrictToAccessibleClusters set to true and
// the ServiceAccount labels set only matches the clusters that ServiceAccount is allowed to get.
// Clusters are first found as usual (selector, references, sets, dependencies), then the ones the
// ServiceAccount cannot get are discarded.
//
// Whether a ServiceAccount can get a cluster is a question for Kubernetes RBAC in the management
// cluster, asked with a SubjectAccessReview. Nothing watches Roles/ClusterRoles/bindings: a change
// of permissions is detected when the object is periodically re-evaluated.

const (
	// defaultClusterAccessReevaluationInterval is how often a (Cluster)Profile/(Cluster)Set with
	// spec.restrictToAccessibleClusters set is re-evaluated, unless --cluster-access-reevaluation-interval is set
	defaultClusterAccessReevaluationInterval = 5 * time.Minute

	// maxConcurrentAccessChecks is the number of SubjectAccessReviews in flight at the same time
	maxConcurrentAccessChecks = 20

	// accessCacheTTLDivisor: results are cached for a fraction of the re-evaluation interval,
	// so a cached result never outlives the next periodic re-evaluation.
	accessCacheTTLDivisor = 5
)

// clusterAccessChecker tells whether a ServiceAccount is allowed to get a cluster
type clusterAccessChecker interface {
	CanGetCluster(ctx context.Context, serviceAccountNamespace, serviceAccountName string,
		cluster *corev1.ObjectReference) (bool, error)
}

var (
	clusterAccessCheckerMutex sync.Mutex
	currentClusterAccessCheck clusterAccessChecker
)

// getClusterAccessChecker returns the checker, creating it on first use: it needs the management
// cluster client, which is set after the package is loaded.
func getClusterAccessChecker() clusterAccessChecker {
	clusterAccessCheckerMutex.Lock()
	defer clusterAccessCheckerMutex.Unlock()

	if currentClusterAccessCheck == nil {
		ttl := getClusterAccessReevaluationInterval() / accessCacheTTLDivisor
		currentClusterAccessCheck = newCachedClusterAccessChecker(
			&subjectAccessReviewChecker{client: getManagementClusterClient()}, ttl)
	}

	return currentClusterAccessCheck
}

// getClusterAccessReconcileResult returns the result a reconciler returns on success: objects with
// spec.restrictToAccessibleClusters set are requeued, since changes of permissions are not watched.
func getClusterAccessReconcileResult(restrictToAccessibleClusters bool) reconcile.Result {
	if restrictToAccessibleClusters {
		return reconcile.Result{RequeueAfter: getClusterAccessReevaluationInterval()}
	}

	return reconcile.Result{}
}

// restrictClustersToServiceAccount is called by the (Cluster)Profile and (Cluster)Set reconcilers with
// the clusters they found. When restrictToAccessibleClusters is false, clusters is returned as is.
// Otherwise only the clusters the ServiceAccount named by labels can get are returned.
// objectNamespace is the namespace of the (Cluster)Profile/(Cluster)Set: empty if cluster scoped.
// A namespaced object can only use a ServiceAccount of its own namespace.
// No cluster is returned if the ServiceAccount cannot be identified.
// An error is returned when the permissions cannot be verified: callers must not change anything.
func restrictClustersToServiceAccount(ctx context.Context, restrictToAccessibleClusters bool,
	objectNamespace string, labels map[string]string, clusters []corev1.ObjectReference,
	logger logr.Logger) ([]corev1.ObjectReference, error) {

	if !restrictToAccessibleClusters {
		return clusters, nil
	}

	serviceAccountNamespace := labels[libsveltosv1beta1.ServiceAccountNamespaceLabel]
	serviceAccountName := labels[libsveltosv1beta1.ServiceAccountNameLabel]
	if serviceAccountNamespace == "" || serviceAccountName == "" {
		logger.V(logs.LogInfo).Info(fmt.Sprintf(
			"restrictToAccessibleClusters is set but labels %s and %s are not both set: no cluster is selected",
			libsveltosv1beta1.ServiceAccountNamespaceLabel, libsveltosv1beta1.ServiceAccountNameLabel))
		return nil, nil
	}

	if objectNamespace != "" && serviceAccountNamespace != objectNamespace {
		logger.V(logs.LogInfo).Info(fmt.Sprintf(
			"restrictToAccessibleClusters is set but the ServiceAccount %s/%s is not in the namespace %s: "+
				"no cluster is selected", serviceAccountNamespace, serviceAccountName, objectNamespace))
		return nil, nil
	}

	accessible, err := filterAccessibleClusters(ctx, getClusterAccessChecker(),
		serviceAccountNamespace, serviceAccountName, clusters)
	if err != nil {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to verify the permissions of ServiceAccount %s/%s: %v",
			serviceAccountNamespace, serviceAccountName, err))
		return nil, err
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("ServiceAccount %s/%s can get %d out of %d matching clusters",
		serviceAccountNamespace, serviceAccountName, len(accessible), len(clusters)))
	return accessible, nil
}

// filterAccessibleClusters returns, in the same order, the clusters the ServiceAccount can get.
func filterAccessibleClusters(ctx context.Context, checker clusterAccessChecker,
	serviceAccountNamespace, serviceAccountName string, clusters []corev1.ObjectReference,
) ([]corev1.ObjectReference, error) {

	allowed := make([]bool, len(clusters))
	errs := make([]error, len(clusters))

	var wg sync.WaitGroup
	inFlight := make(chan struct{}, maxConcurrentAccessChecks)
	for i := range clusters {
		inFlight <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-inFlight }()
			allowed[i], errs[i] = checker.CanGetCluster(ctx, serviceAccountNamespace, serviceAccountName,
				&clusters[i])
		}(i)
	}
	wg.Wait()

	accessible := make([]corev1.ObjectReference, 0, len(clusters))
	for i := range clusters {
		if errs[i] != nil {
			return nil, errs[i]
		}
		if allowed[i] {
			accessible = append(accessible, clusters[i])
		}
	}

	return accessible, nil
}

// subjectAccessReviewChecker asks the management cluster kube-apiserver whether a ServiceAccount
// can get a cluster
type subjectAccessReviewChecker struct {
	client client.Client
}

func (s *subjectAccessReviewChecker) CanGetCluster(ctx context.Context,
	serviceAccountNamespace, serviceAccountName string, cluster *corev1.ObjectReference) (bool, error) {

	group, resource, err := getClusterGroupAndResource(cluster)
	if err != nil {
		return false, err
	}

	// The groups a ServiceAccount belongs to are added by the kube-apiserver when it authenticates
	// the ServiceAccount. A SubjectAccessReview must list them, or a binding to one of them would not
	// be considered.
	review := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: fmt.Sprintf("system:serviceaccount:%s:%s", serviceAccountNamespace, serviceAccountName),
			Groups: []string{
				"system:serviceaccounts",
				fmt.Sprintf("system:serviceaccounts:%s", serviceAccountNamespace),
				"system:authenticated",
			},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb:      "get",
				Group:     group,
				Resource:  resource,
				Namespace: cluster.Namespace,
				Name:      cluster.Name,
			},
		},
	}

	if err := s.client.Create(ctx, review); err != nil {
		return false, fmt.Errorf("failed to verify ServiceAccount %s/%s can get %s %s/%s: %w",
			serviceAccountNamespace, serviceAccountName, cluster.Kind, cluster.Namespace, cluster.Name, err)
	}

	return review.Status.Allowed, nil
}

// getClusterGroupAndResource returns the API group and the resource of the cluster
func getClusterGroupAndResource(cluster *corev1.ObjectReference) (group, resource string, err error) {
	gvk := schema.FromAPIVersionAndKind(cluster.APIVersion, cluster.Kind)

	switch {
	case gvk.Group == libsveltosv1beta1.GroupVersion.Group && gvk.Kind == libsveltosv1beta1.SveltosClusterKind:
		return libsveltosv1beta1.GroupVersion.Group, "sveltosclusters", nil
	case gvk.Group == clusterv1.GroupVersion.Group && gvk.Kind == "Cluster":
		return clusterv1.GroupVersion.Group, "clusters", nil
	default:
		return "", "", fmt.Errorf("unsupported cluster %s %s/%s: %s", cluster.Kind,
			cluster.Namespace, cluster.Name, cluster.APIVersion)
	}
}

// accessCacheKey identifies the question: can this ServiceAccount get this cluster?
type accessCacheKey struct {
	serviceAccountNamespace string
	serviceAccountName      string
	cluster                 corev1.ObjectReference
}

type accessCacheEntry struct {
	allowed bool
	expires time.Time
}

// accessCall is a check in flight. Callers asking the same question wait for done, then read the result.
type accessCall struct {
	done    chan struct{}
	allowed bool
	err     error
}

// cachedClusterAccessChecker remembers answers for a short time. A ClusterProfile is reconciled for
// many reasons, and many profiles of the same ServiceAccount target the same clusters: without a
// cache each reconciliation would ask the kube-apiserver again for every matching cluster.
// Only answers are cached: an error is never remembered.
// Checking many clusters takes long (the requests are rate limited), so the answer is often still
// missing when another reconciliation asks the same question. That one waits for the check in
// flight instead of sending the same request again. If the check in flight fails, the ones waiting
// fail as well: their reconciliation is retried.
type cachedClusterAccessChecker struct {
	checker clusterAccessChecker
	ttl     time.Duration
	now     func() time.Time

	mutex     sync.Mutex
	entries   map[accessCacheKey]accessCacheEntry
	inFlight  map[accessCacheKey]*accessCall
	lastSweep time.Time
}

func newCachedClusterAccessChecker(checker clusterAccessChecker, ttl time.Duration,
) *cachedClusterAccessChecker {

	return &cachedClusterAccessChecker{
		checker:  checker,
		ttl:      ttl,
		now:      time.Now,
		entries:  make(map[accessCacheKey]accessCacheEntry),
		inFlight: make(map[accessCacheKey]*accessCall),
	}
}

func (c *cachedClusterAccessChecker) CanGetCluster(ctx context.Context,
	serviceAccountNamespace, serviceAccountName string, cluster *corev1.ObjectReference) (bool, error) {

	key := accessCacheKey{
		serviceAccountNamespace: serviceAccountNamespace,
		serviceAccountName:      serviceAccountName,
		cluster: corev1.ObjectReference{
			APIVersion: cluster.APIVersion, Kind: cluster.Kind,
			Namespace: cluster.Namespace, Name: cluster.Name,
		},
	}

	allowed, call, owner := c.lookupOrStart(&key)
	if call == nil {
		return allowed, nil // answer in the cache
	}

	if !owner {
		select {
		case <-call.done:
			return call.allowed, call.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}

	call.allowed, call.err = c.checker.CanGetCluster(ctx, serviceAccountNamespace, serviceAccountName, cluster)
	c.finish(&key, call)

	return call.allowed, call.err
}

// lookupOrStart returns the cached answer, if any. Otherwise it returns the check in flight for key.
// If there is none, a new one is registered and owner is true: the caller must run the check and then
// call finish.
func (c *cachedClusterAccessChecker) lookupOrStart(key *accessCacheKey) (allowed bool, call *accessCall, owner bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if entry, ok := c.entries[*key]; ok && c.now().Before(entry.expires) {
		return entry.allowed, nil, false
	}

	if inFlight, ok := c.inFlight[*key]; ok {
		return false, inFlight, false
	}

	call = &accessCall{done: make(chan struct{})}
	c.inFlight[*key] = call
	return false, call, true
}

// finish stores the answer, unless the check failed, and wakes up whoever is waiting for it.
func (c *cachedClusterAccessChecker) finish(key *accessCacheKey, call *accessCall) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if call.err == nil {
		now := c.now()
		c.removeExpired(now)
		c.entries[*key] = accessCacheEntry{allowed: call.allowed, expires: now.Add(c.ttl)}
	}

	delete(c.inFlight, *key)
	close(call.done)
}

// removeExpired drops expired entries, at most once for each ttl: so the cache does not grow with
// clusters that are gone.
func (c *cachedClusterAccessChecker) removeExpired(now time.Time) {
	if now.Sub(c.lastSweep) < c.ttl {
		return
	}

	for key := range c.entries {
		if !now.Before(c.entries[key].expires) {
			delete(c.entries, key)
		}
	}
	c.lastSweep = now
}
