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

// Package fastdeployer provides an event-driven, O(1), zero-sleep implementation
// of libsveltos/lib/deployer.DeployerInterface.
//
// Compared to libsveltos/lib/deployer:
//   - Workers wake immediately via sync.Cond instead of sleeping 1s between jobs.
//   - dirty, inProgress, and queued lookups are O(1) map operations instead of O(N) slice scans.
//   - Fast features (Resources, Kustomize) are prioritized ahead of slow Helm jobs with
//     weighted fairness so Helm jobs are never starved under continuous fast-lane load.
//   - Re-submissions while a job is in progress preserve the latest handler/options and
//     deduplicate identical configurationHash submissions to prevent duplicate runs.
//   - An optional OnComplete callback notifies reconcilers immediately when a job
//     finishes, eliminating the 10-second polling delay.
package fastdeployer

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

const (
	// fastBurstLimit caps consecutive fast-lane pops when slowQueue is non-empty,
	// preventing Helm jobs from ever starving under heavy Resources/Kustomize load.
	fastBurstLimit = 4
	// configurationHashOptionKey matches controllers.configurationHash.
	configurationHashOptionKey = "configurationHash"
	// ForceRedeployOption, when set to true in deployer.Options.HandlerOptions,
	// bypasses in-flight same-hash deduplication so drift-triggered or dry-run
	// redeploys are always queued to run again after the current execution completes.
	ForceRedeployOption = "fastdeployer.forceRedeploy"
	// SkipOnCompleteOption, when set to true in deployer.Options.HandlerOptions,
	// suppresses the OnComplete wakeup callback for that request (used in pull mode,
	// where the worker only stages a ConfigurationGroup for the remote agent to apply).
	SkipOnCompleteOption = "fastdeployer.skipOnComplete"
	minWorkersForSplit   = 4
	queueCompactMinCap   = 64
	queueCompactRatio    = 4
)

// CompletionCallback is invoked after a worker finishes a request and stores its result
// (i.e., when the key is not dirty and re-queued).
type CompletionCallback func(
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
	err error,
)

type requestParams struct {
	key              string
	clusterNamespace string
	clusterName      string
	applicant        string
	featureID        string
	clusterType      libsveltosv1beta1.ClusterType
	cleanup          bool
	handler          deployer.RequestHandler
	metric           deployer.MetricHandler
	handlerOptions   deployer.Options
}

// FastDeployer implements deployer.DeployerInterface with O(1) queues,
// immediate condition-variable worker wakeup, weighted priority scheduling,
// and completion callbacks.
type FastDeployer struct {
	log    logr.Logger
	client client.Client

	mu   sync.Mutex
	cond *sync.Cond

	// O(1) state tracking
	dirty      map[string]*requestParams // latest re-queued params while inProgress
	inProgress map[string]*requestParams // currently executing request per key
	queued     map[string]*requestParams // currently queued request per key
	results    map[string]error
	features   map[string]struct{}

	// Two FIFO queues with head-compaction to avoid retaining backing arrays.
	fastQueue      []*requestParams
	slowQueue      []*requestParams
	fastBurst      int
	slowInProgress int
	maxSlowWorkers int

	onCompleteMu sync.RWMutex
	onComplete   CompletionCallback

	closed bool
}

// New creates and starts a FastDeployer with numWorkers worker goroutines.
func New(ctx context.Context, logger logr.Logger, c client.Client, numWorkers int) *FastDeployer {
	if numWorkers < 1 {
		numWorkers = 1
	}
	// Reserve 25% of workers for the fast lane (Resources/Kustomize) when numWorkers >= 4
	// so bursts of slow Helm installs/upgrades cannot head-of-line block fast deploys.
	maxSlow := numWorkers
	if numWorkers >= minWorkersForSplit {
		reservedFast := numWorkers / minWorkersForSplit
		if reservedFast < 1 {
			reservedFast = 1
		}
		maxSlow = numWorkers - reservedFast
	}
	d := &FastDeployer{
		log:            logger,
		client:         c,
		dirty:          make(map[string]*requestParams),
		inProgress:     make(map[string]*requestParams),
		queued:         make(map[string]*requestParams),
		results:        make(map[string]error),
		features:       make(map[string]struct{}),
		maxSlowWorkers: maxSlow,
	}
	d.cond = sync.NewCond(&d.mu)

	// Wake workers cleanly on context cancellation.
	go func() {
		<-ctx.Done()
		d.mu.Lock()
		d.closed = true
		d.cond.Broadcast()
		d.mu.Unlock()
	}()

	for i := 0; i < numWorkers; i++ {
		go d.workerLoop(ctx, i, logger)
	}
	return d
}

// SetOnComplete registers a callback fired immediately after any request completes
// and stores its result.
func (d *FastDeployer) SetOnComplete(cb CompletionCallback) {
	d.onCompleteMu.Lock()
	d.onComplete = cb
	d.onCompleteMu.Unlock()
}

func (d *FastDeployer) fireOnComplete(req *requestParams, err error) {
	if isSkipOnComplete(req.handlerOptions) {
		return
	}
	d.onCompleteMu.RLock()
	cb := d.onComplete
	d.onCompleteMu.RUnlock()
	if cb != nil {
		cb(req.clusterNamespace, req.clusterName, req.applicant, req.featureID, req.clusterType, req.cleanup, err)
	}
}

func isSkipOnComplete(o deployer.Options) bool {
	if o.HandlerOptions == nil {
		return false
	}
	v, _ := o.HandlerOptions[SkipOnCompleteOption].(bool)
	return v
}

func (d *FastDeployer) RegisterFeatureID(featureID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.features[featureID]; ok {
		return fmt.Errorf("featureID %s is already registered", featureID)
	}
	d.features[featureID] = struct{}{}
	return nil
}

func isSlowFeature(featureID string) bool {
	return featureID == string(libsveltosv1beta1.FeatureHelm)
}

func sameConfigHash(a, b deployer.Options) bool {
	if a.HandlerOptions == nil || b.HandlerOptions == nil {
		return false
	}
	ha, oka := a.HandlerOptions[configurationHashOptionKey].([]byte)
	hb, okb := b.HandlerOptions[configurationHashOptionKey].([]byte)
	if !oka || !okb || len(ha) == 0 || len(hb) == 0 {
		return false
	}
	return bytes.Equal(ha, hb)
}

func (d *FastDeployer) enqueueLocked(req *requestParams) {
	d.queued[req.key] = req
	if isSlowFeature(req.featureID) {
		d.slowQueue = append(d.slowQueue, req)
	} else {
		d.fastQueue = append(d.fastQueue, req)
	}
	d.cond.Signal()
}

func popQueueSlice(q *[]*requestParams, queued map[string]*requestParams) *requestParams {
	s := *q
	for len(s) > 0 {
		req := s[0]
		s[0] = nil
		s = s[1:]
		if len(s) == 0 {
			s = s[:0]
		} else if cap(s) > queueCompactMinCap && len(s)*queueCompactRatio < cap(s) {
			// Compact backing array so steady-state queues never leak memory.
			compacted := make([]*requestParams, len(s))
			copy(compacted, s)
			s = compacted
		}
		if cur, ok := queued[req.key]; ok && cur == req {
			delete(queued, req.key)
			*q = s
			return req
		}
	}
	*q = s
	return nil
}

func (d *FastDeployer) canPopSlowLocked() bool {
	return len(d.slowQueue) > 0 && d.slowInProgress < d.maxSlowWorkers
}

func (d *FastDeployer) popLocked() *requestParams {
	// Weighted fairness: serve slowQueue at least once every fastBurstLimit fast pops
	// when slowQueue has work and is within maxSlowWorkers, while keeping fast-lane
	// workers immediately available for Resources/Kustomize under Helm bursts.
	if d.canPopSlowLocked() && (len(d.fastQueue) == 0 || d.fastBurst >= fastBurstLimit) {
		if req := popQueueSlice(&d.slowQueue, d.queued); req != nil {
			d.fastBurst = 0
			d.slowInProgress++
			return req
		}
	}
	if len(d.fastQueue) > 0 {
		if req := popQueueSlice(&d.fastQueue, d.queued); req != nil {
			if len(d.slowQueue) > 0 {
				d.fastBurst++
			}
			return req
		}
	}
	if d.canPopSlowLocked() {
		if req := popQueueSlice(&d.slowQueue, d.queued); req != nil {
			d.fastBurst = 0
			d.slowInProgress++
			return req
		}
	}
	return nil
}

func isForceRedeploy(o deployer.Options) bool {
	if o.HandlerOptions == nil {
		return false
	}
	v, _ := o.HandlerOptions[ForceRedeployOption].(bool)
	return v
}

func (d *FastDeployer) Deploy(
	_ context.Context,
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
	f deployer.RequestHandler,
	m deployer.MetricHandler,
	o deployer.Options,
) error {

	key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)

	d.mu.Lock()
	defer d.mu.Unlock()

	if _, ok := d.features[featureID]; !ok {
		return fmt.Errorf("featureID %s is not registered", featureID)
	}

	// If already queued, update handler/metric/options in-place in O(1).
	if existing, ok := d.queued[key]; ok {
		existing.handler = f
		existing.metric = m
		existing.handlerOptions = o
		return nil
	}

	req := &requestParams{
		key:              key,
		clusterNamespace: clusterNamespace,
		clusterName:      clusterName,
		applicant:        applicant,
		featureID:        featureID,
		clusterType:      clusterType,
		cleanup:          cleanup,
		handler:          f,
		metric:           m,
		handlerOptions:   o,
	}

	// If currently in progress:
	// - If the submitted configurationHash matches the in-progress request (and no dirty
	//   update is already pending, and ForceRedeployOption is not set), deduplicate instead
	//   of forcing a redundant second run.
	// - Otherwise store the latest requestParams in dirty so storeResult re-queues it
	//   with the updated handler/options once the current execution finishes.
	if running, ok := d.inProgress[key]; ok {
		if _, hasDirty := d.dirty[key]; !hasDirty && !isForceRedeploy(o) && sameConfigHash(running.handlerOptions, o) {
			return nil
		}
		delete(d.results, key)
		d.dirty[key] = req
		return nil
	}

	// Clear any previous result and enqueue immediately.
	delete(d.results, key)
	delete(d.dirty, key)
	d.enqueueLocked(req)
	return nil
}

func (d *FastDeployer) GetResult(
	_ context.Context,
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
) deployer.Result {

	key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)

	d.mu.Lock()
	if err, ok := d.results[key]; ok {
		delete(d.results, key)
		d.mu.Unlock()
		if err != nil {
			return deployer.Result{ResultStatus: deployer.Failed, Err: err}
		}
		if cleanup {
			return deployer.Result{ResultStatus: deployer.Removed}
		}
		return deployer.Result{ResultStatus: deployer.Deployed}
	}

	if _, ok := d.inProgress[key]; ok {
		d.mu.Unlock()
		return deployer.Result{ResultStatus: deployer.InProgress}
	}
	if _, ok := d.queued[key]; ok {
		d.mu.Unlock()
		return deployer.Result{ResultStatus: deployer.InProgress}
	}
	d.mu.Unlock()

	return deployer.Result{ResultStatus: deployer.Unavailable}
}

func (d *FastDeployer) IsInProgress(
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
) bool {

	key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
	d.mu.Lock()
	_, ok := d.inProgress[key]
	d.mu.Unlock()
	return ok
}

func (d *FastDeployer) CleanupEntries(
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
) {

	key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
	d.mu.Lock()
	delete(d.dirty, key)
	delete(d.queued, key)
	delete(d.results, key)
	d.mu.Unlock()
}

func (d *FastDeployer) workerLoop(ctx context.Context, id int, logger logr.Logger) {
	logger.V(logs.LogDebug).Info("started fastdeployer worker", "worker", id)
	for {
		d.mu.Lock()
		var req *requestParams
		for {
			if d.closed {
				d.mu.Unlock()
				return
			}
			req = d.popLocked()
			if req != nil {
				d.inProgress[req.key] = req
				delete(d.dirty, req.key)
				break
			}
			d.cond.Wait()
		}
		d.mu.Unlock()

		l := logger.WithValues("key", req.key)
		start := time.Now()
		err := req.handler(ctx, d.client,
			req.clusterNamespace, req.clusterName, req.applicant, req.featureID,
			req.clusterType, req.handlerOptions, l)
		elapsed := time.Since(start)

		shouldNotify := d.storeResult(req, err)
		if req.metric != nil {
			req.metric(elapsed, req.clusterNamespace, req.clusterName, req.featureID, req.clusterType, l)
		}
		if shouldNotify {
			d.fireOnComplete(req, err)
		}
	}
}

// storeResult updates inProgress/dirty/results and returns true if a final result
// was stored and completion callbacks should be invoked.
func (d *FastDeployer) storeResult(req *requestParams, err error) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.inProgress, req.key)
	if isSlowFeature(req.featureID) {
		d.slowInProgress--
		if len(d.slowQueue) > 0 {
			d.cond.Signal()
		}
	}

	if dirtyReq, isDirty := d.dirty[req.key]; isDirty {
		delete(d.dirty, req.key)
		delete(d.results, req.key)
		d.enqueueLocked(dirtyReq)
		return false
	}

	d.results[req.key] = err
	return true
}
