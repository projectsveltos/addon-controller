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

package otel

import (
	"context"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"
)

type deployerTraceState struct {
	parentSpanCtx trace.SpanContext
	enqueuedAt    time.Time
	finishedAt    time.Time
	hasFinished   bool
}

// InstrumentedDeployer wraps any deployer.DeployerInterface with OpenTelemetry
// distributed tracing across the async worker queue boundary, emitting:
//   - deployer.queue_wait: enqueue -> worker pickup latency
//   - deployer.execute: worker RequestHandler execution (propagating trace context)
//   - deployer.result_pickup_wait: worker finish -> reconciler GetResult latency
type InstrumentedDeployer struct {
	inner deployer.DeployerInterface

	mu     sync.Mutex
	states map[string]*deployerTraceState
}

// WrapDeployer wraps inner with OpenTelemetry span instrumentation.
func WrapDeployer(inner deployer.DeployerInterface) *InstrumentedDeployer {
	return &InstrumentedDeployer{
		inner:  inner,
		states: make(map[string]*deployerTraceState),
	}
}

func (d *InstrumentedDeployer) RegisterFeatureID(featureID string) error {
	return d.inner.RegisterFeatureID(featureID)
}

func (d *InstrumentedDeployer) Deploy(
	ctx context.Context,
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
	f deployer.RequestHandler,
	m deployer.MetricHandler,
	o deployer.Options,
) error {

	if !Enabled() {
		return d.inner.Deploy(ctx, clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup, f, m, o)
	}

	key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
	parentSC := trace.SpanFromContext(ctx).SpanContext()
	now := time.Now()

	d.mu.Lock()
	d.states[key] = &deployerTraceState{
		parentSpanCtx: parentSC,
		enqueuedAt:    now,
	}
	d.mu.Unlock()

	wrappedHandler := func(
		workerCtx context.Context, c client.Client,
		ns, name, app, fID string, cType libsveltosv1beta1.ClusterType,
		opts deployer.Options, logger logr.Logger,
	) error {

		pickupTime := time.Now()
		d.mu.Lock()
		st := d.states[key]
		var enqueuedAt time.Time
		var pSC trace.SpanContext
		if st != nil {
			enqueuedAt = st.enqueuedAt
			pSC = st.parentSpanCtx
		}
		d.mu.Unlock()

		spanParentCtx := workerCtx
		if pSC.IsValid() {
			spanParentCtx = trace.ContextWithRemoteSpanContext(workerCtx, pSC)
		}

		attrs := []attribute.KeyValue{
			attribute.String("sveltos.cluster.namespace", ns),
			attribute.String("sveltos.cluster.name", name),
			attribute.String("sveltos.cluster.type", string(cType)),
			attribute.String("sveltos.applicant", app),
			attribute.String("sveltos.feature", fID),
			attribute.Bool("sveltos.cleanup", cleanup),
		}

		if !enqueuedAt.IsZero() {
			_, qSpan := Tracer().Start(spanParentCtx, "deployer.queue_wait",
				trace.WithTimestamp(enqueuedAt),
				trace.WithAttributes(attrs...),
			)
			qSpan.End(trace.WithTimestamp(pickupTime))
		}

		execCtx, execSpan := Tracer().Start(spanParentCtx, "deployer.execute",
			trace.WithTimestamp(pickupTime),
			trace.WithAttributes(attrs...),
		)
		err := f(execCtx, c, ns, name, app, fID, cType, opts, logger)
		finishTime := time.Now()
		if err != nil {
			msg := sanitizeErrorMessage(err)
			execSpan.SetStatus(codes.Error, msg)
			execSpan.SetAttributes(attribute.String("error.message", msg))
		} else {
			execSpan.SetStatus(codes.Ok, "")
		}
		execSpan.End(trace.WithTimestamp(finishTime))

		d.mu.Lock()
		if cur := d.states[key]; cur != nil {
			cur.finishedAt = finishTime
			cur.hasFinished = true
		}
		d.mu.Unlock()

		return err
	}

	return d.inner.Deploy(ctx, clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup, wrappedHandler, m, o)
}

func (d *InstrumentedDeployer) IsInProgress(
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
) bool {

	return d.inner.IsInProgress(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
}

func (d *InstrumentedDeployer) GetResult(
	ctx context.Context,
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
) deployer.Result {

	res := d.inner.GetResult(ctx, clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
	if !Enabled() {
		return res
	}
	if res.ResultStatus == deployer.Deployed || res.ResultStatus == deployer.Removed || res.ResultStatus == deployer.Failed {
		key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
		now := time.Now()
		d.mu.Lock()
		st := d.states[key]
		if st != nil && st.hasFinished {
			delete(d.states, key)
		} else {
			st = nil
		}
		d.mu.Unlock()

		if st != nil {
			parentCtx := ctx
			if st.parentSpanCtx.IsValid() {
				parentCtx = trace.ContextWithRemoteSpanContext(ctx, st.parentSpanCtx)
			}
			_, waitSpan := Tracer().Start(parentCtx, "deployer.result_pickup_wait",
				trace.WithTimestamp(st.finishedAt),
				trace.WithAttributes(
					attribute.String("sveltos.cluster.namespace", clusterNamespace),
					attribute.String("sveltos.cluster.name", clusterName),
					attribute.String("sveltos.applicant", applicant),
					attribute.String("sveltos.feature", featureID),
					attribute.Bool("sveltos.cleanup", cleanup),
					attribute.String("sveltos.result_status", res.String()),
				),
			)
			waitSpan.End(trace.WithTimestamp(now))
		}
	}
	return res
}

func (d *InstrumentedDeployer) CleanupEntries(
	clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType,
	cleanup bool,
) {

	if Enabled() {
		key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
		d.mu.Lock()
		delete(d.states, key)
		d.mu.Unlock()
	}
	d.inner.CleanupEntries(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
}
