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

package otel_test

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"

	sveltosotel "github.com/projectsveltos/addon-controller/pkg/otel"
)

// dedupDeployer mimics the libsveltos deployer: a request for a key that is already queued only
// replaces the handler. Handlers run when the test calls runJob.
type dedupDeployer struct {
	mu        sync.Mutex
	handlers  map[string]deployer.RequestHandler
	deployErr error
	result    deployer.Result
}

func newDedupDeployer() *dedupDeployer {
	return &dedupDeployer{handlers: map[string]deployer.RequestHandler{}}
}

func (f *dedupDeployer) RegisterFeatureID(string) error { return nil }

func (f *dedupDeployer) Deploy(_ context.Context, clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType, cleanup bool, h deployer.RequestHandler,
	_ deployer.MetricHandler, _ deployer.Options) error {

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deployErr != nil {
		return f.deployErr
	}
	key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
	f.handlers[key] = h
	return nil
}

func (f *dedupDeployer) IsInProgress(string, string, string, string, libsveltosv1beta1.ClusterType, bool) bool {
	return false
}

func (f *dedupDeployer) GetResult(context.Context, string, string, string, string,
	libsveltosv1beta1.ClusterType, bool) deployer.Result {

	return f.result
}

func (f *dedupDeployer) CleanupEntries(string, string, string, string, libsveltosv1beta1.ClusterType, bool) {
}

// runJob is what a libsveltos worker does: run the handler currently stored for the key.
func (f *dedupDeployer) runJob(clusterNamespace, clusterName, applicant, featureID string,
	clusterType libsveltosv1beta1.ClusterType, cleanup bool) error {

	f.mu.Lock()
	key := deployer.GetKey(clusterNamespace, clusterName, applicant, featureID, clusterType, cleanup)
	h := f.handlers[key]
	f.mu.Unlock()
	return h(context.Background(), nil, clusterNamespace, clusterName, applicant, featureID, clusterType,
		deployer.Options{}, logr.Discard())
}

func noopHandler(context.Context, client.Client, string, string, string, string,
	libsveltosv1beta1.ClusterType, deployer.Options, logr.Logger) error {

	return nil
}

var _ = Describe("InstrumentedDeployer", func() {
	const (
		ns        = "cluster-ns"
		name      = "cluster-name"
		applicant = "clustersummary"
		feature   = "Resources"
	)
	clusterType := libsveltosv1beta1.ClusterTypeSveltos

	var (
		recorder *tracetest.SpanRecorder
		restore  func()
		fake     *dedupDeployer
		wrapped  *sveltosotel.InstrumentedDeployer
	)

	BeforeEach(func() {
		recorder = tracetest.NewSpanRecorder()
		restore = sveltosotel.EnableForTest(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
		fake = newDedupDeployer()
		wrapped = sveltosotel.WrapDeployer(fake)
	})

	AfterEach(func() {
		restore()
	})

	endedByName := func(spanName string) []sdktrace.ReadOnlySpan {
		var result []sdktrace.ReadOnlySpan
		for _, s := range recorder.Ended() {
			if s.Name() == spanName {
				result = append(result, s)
			}
		}
		return result
	}

	deploy := func(ctx context.Context) error {
		return wrapped.Deploy(ctx, ns, name, applicant, feature, clusterType, false, noopHandler, nil, deployer.Options{})
	}

	It("emits queue_wait, execute and result_pickup_wait under the span that queued the request", func() {
		parentCtx, parent := sveltosotel.Tracer().Start(context.Background(), "cs.deploy_feature")
		Expect(deploy(parentCtx)).To(Succeed())
		Expect(wrapped.StateCount()).To(Equal(1))

		Expect(fake.runJob(ns, name, applicant, feature, clusterType, false)).To(Succeed())

		fake.result = deployer.Result{ResultStatus: deployer.Deployed}
		wrapped.GetResult(context.Background(), ns, name, applicant, feature, clusterType, false)
		parent.End()

		for _, spanName := range []string{"deployer.queue_wait", "deployer.execute", "deployer.result_pickup_wait"} {
			spans := endedByName(spanName)
			Expect(spans).To(HaveLen(1), spanName)
			Expect(spans[0].Parent().SpanID()).To(Equal(parent.SpanContext().SpanID()), spanName)
		}
		Expect(wrapped.StateCount()).To(Equal(0))
	})

	It("measures queue_wait from the first request when a second one is deduplicated", func() {
		Expect(deploy(context.Background())).To(Succeed())
		time.Sleep(50 * time.Millisecond)
		secondRequest := time.Now()
		Expect(deploy(context.Background())).To(Succeed())
		Expect(wrapped.StateCount()).To(Equal(1))

		Expect(fake.runJob(ns, name, applicant, feature, clusterType, false)).To(Succeed())

		queueWait := endedByName("deployer.queue_wait")
		Expect(queueWait).To(HaveLen(1))
		Expect(queueWait[0].StartTime()).To(BeTemporally("<", secondRequest))
		Expect(queueWait[0].EndTime().Sub(queueWait[0].StartTime())).To(BeNumerically(">=", 50*time.Millisecond))
	})

	It("does not attribute a finished run to a newer request", func() {
		Expect(deploy(context.Background())).To(Succeed())
		Expect(fake.runJob(ns, name, applicant, feature, clusterType, false)).To(Succeed())

		// A new request after the run finished starts a new entry, which has not run yet.
		Expect(deploy(context.Background())).To(Succeed())
		Expect(wrapped.StateCount()).To(Equal(1))

		// GetResult must not emit result_pickup_wait for the newer request, nor drop its entry.
		fake.result = deployer.Result{ResultStatus: deployer.Deployed}
		wrapped.GetResult(context.Background(), ns, name, applicant, feature, clusterType, false)
		Expect(endedByName("deployer.result_pickup_wait")).To(BeEmpty())
		Expect(wrapped.StateCount()).To(Equal(1))
	})

	It("does not keep an entry when the inner deployer rejects the request", func() {
		fake.deployErr = errors.New("featureID not registered")
		Expect(deploy(context.Background())).ToNot(Succeed())
		Expect(wrapped.StateCount()).To(Equal(0))
	})

	It("keeps the entry of a queued request when a later request is rejected", func() {
		Expect(deploy(context.Background())).To(Succeed())
		fake.deployErr = errors.New("featureID not registered")
		Expect(deploy(context.Background())).ToNot(Succeed())
		Expect(wrapped.StateCount()).To(Equal(1))
	})

	It("does not track anything when tracing is disabled", func() {
		restore()
		Expect(deploy(context.Background())).To(Succeed())
		Expect(wrapped.StateCount()).To(Equal(0))
	})
})
