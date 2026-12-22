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

package fastdeployer_test

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectsveltos/addon-controller/pkg/fastdeployer"
	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"
)

var _ = Describe("FastDeployer", func() {
	It("picks up jobs immediately and invokes OnComplete callback", func() {
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)

		d := fastdeployer.New(ctx, logr.Discard(), nil, 4)
		Expect(d.RegisterFeatureID(string(libsveltosv1beta1.FeatureResources))).To(Succeed())

		doneCh := make(chan string, 1)
		d.SetOnComplete(func(_, _, applicant, _ string, _ libsveltosv1beta1.ClusterType, cleanup bool, err error) {
			if err == nil && !cleanup {
				doneCh <- applicant
			}
		})

		start := time.Now()
		err := d.Deploy(ctx, "ns1", "c1", "cs1", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false,
			func(_ context.Context, _ client.Client, _, _, _, _ string, _ libsveltosv1beta1.ClusterType,
				_ deployer.Options, _ logr.Logger) error {
				return nil
			}, nil, deployer.Options{})
		Expect(err).To(BeNil())

		Eventually(doneCh, time.Second).Should(Receive(Equal("cs1")))
		Expect(time.Since(start)).To(BeNumerically("<", 100*time.Millisecond))

		res := d.GetResult(ctx, "ns1", "c1", "cs1", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false)
		Expect(res.ResultStatus).To(Equal(deployer.Deployed))
	})

	It("re-queues dirty in-progress jobs and reports failures", func() {
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)

		d := fastdeployer.New(ctx, logr.Discard(), nil, 2)
		Expect(d.RegisterFeatureID(string(libsveltosv1beta1.FeatureResources))).To(Succeed())

		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var runs atomic.Int32

		doneCh := make(chan error, 1)
		d.SetOnComplete(func(_, _, _, _ string, _ libsveltosv1beta1.ClusterType, _ bool, err error) {
			doneCh <- err
		})

		handler := func(_ context.Context, _ client.Client, _, _, _, _ string, _ libsveltosv1beta1.ClusterType,
			_ deployer.Options, _ logr.Logger) error {
			if runs.Add(1) == 1 {
				started <- struct{}{}
				<-release
				return nil
			}
			return errors.New("second run failed")
		}

		Expect(d.Deploy(ctx, "ns", "c", "cs", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false, handler, nil, deployer.Options{})).To(Succeed())

		Eventually(started, time.Second).Should(Receive())
		Expect(d.IsInProgress("ns", "c", "cs", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false)).To(BeTrue())

		// Enqueue again while inProgress -> marks dirty and re-runs once run 1 finishes.
		Expect(d.Deploy(ctx, "ns", "c", "cs", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false, handler, nil, deployer.Options{})).To(Succeed())
		close(release)

		var gotErr error
		Eventually(doneCh, time.Second).Should(Receive(&gotErr))
		Expect(gotErr).To(MatchError("second run failed"))
		Expect(runs.Load()).To(Equal(int32(2)))
	})

	It("deduplicates same-hash in-progress deploys unless ForceRedeployOption is set", func() {
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)

		d := fastdeployer.New(ctx, logr.Discard(), nil, 2)
		Expect(d.RegisterFeatureID(string(libsveltosv1beta1.FeatureResources))).To(Succeed())

		hash := []byte{1, 2, 3, 4}
		const configHashOptKey = "configurationHash"

		// Normal mode: same hash while in progress deduplicates to 1 run.
		started1 := make(chan struct{}, 1)
		release1 := make(chan struct{})
		done1 := make(chan struct{}, 2)
		var runs1 atomic.Int32
		d.SetOnComplete(func(_, _, _, _ string, _ libsveltosv1beta1.ClusterType, _ bool, _ error) {
			done1 <- struct{}{}
		})
		h1 := func(_ context.Context, _ client.Client, _, _, _, _ string, _ libsveltosv1beta1.ClusterType,
			_ deployer.Options, _ logr.Logger) error {
			if runs1.Add(1) == 1 {
				started1 <- struct{}{}
				<-release1
			}
			return nil
		}
		normalOpts := deployer.Options{HandlerOptions: map[string]any{configHashOptKey: hash}}
		Expect(d.Deploy(ctx, "ns", "c", "cs-dedupe", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false, h1, nil, normalOpts)).To(Succeed())
		Eventually(started1, time.Second).Should(Receive())
		Expect(d.Deploy(ctx, "ns", "c", "cs-dedupe", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false, h1, nil, normalOpts)).To(Succeed())
		close(release1)
		Eventually(done1, time.Second).Should(Receive())
		Expect(runs1.Load()).To(Equal(int32(1)))

		// ForceRedeployOption: same hash while in progress must re-run (2 runs).
		started2 := make(chan struct{}, 1)
		release2 := make(chan struct{})
		done2 := make(chan struct{}, 2)
		var runs2 atomic.Int32
		d.SetOnComplete(func(_, _, _, _ string, _ libsveltosv1beta1.ClusterType, _ bool, _ error) {
			done2 <- struct{}{}
		})
		h2 := func(_ context.Context, _ client.Client, _, _, _, _ string, _ libsveltosv1beta1.ClusterType,
			_ deployer.Options, _ logr.Logger) error {
			if runs2.Add(1) == 1 {
				started2 <- struct{}{}
				<-release2
			}
			return nil
		}
		driftOpts := deployer.Options{HandlerOptions: map[string]any{
			configHashOptKey:                 hash,
			fastdeployer.ForceRedeployOption: true,
		}}
		Expect(d.Deploy(ctx, "ns", "c", "cs-drift", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false, h2, nil, driftOpts)).To(Succeed())
		Eventually(started2, time.Second).Should(Receive())
		Expect(d.Deploy(ctx, "ns", "c", "cs-drift", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false, h2, nil, driftOpts)).To(Succeed())
		close(release2)
		Eventually(done2, time.Second).Should(Receive())
		Expect(runs2.Load()).To(Equal(int32(2)))
	})

	It("reserves fast-lane capacity so slow Helm bursts do not block Resources", func() {
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)

		d := fastdeployer.New(ctx, logr.Discard(), nil, 4)
		Expect(d.RegisterFeatureID(string(libsveltosv1beta1.FeatureHelm))).To(Succeed())
		Expect(d.RegisterFeatureID(string(libsveltosv1beta1.FeatureResources))).To(Succeed())

		slowStarted := make(chan struct{}, 6)
		releaseSlow := make(chan struct{})
		DeferCleanup(func() { close(releaseSlow) })
		fastDone := make(chan struct{}, 1)

		slowHandler := func(_ context.Context, _ client.Client, _, _, _, _ string, _ libsveltosv1beta1.ClusterType,
			_ deployer.Options, _ logr.Logger) error {
			slowStarted <- struct{}{}
			<-releaseSlow
			return nil
		}
		fastHandler := func(_ context.Context, _ client.Client, _, _, _, _ string, _ libsveltosv1beta1.ClusterType,
			_ deployer.Options, _ logr.Logger) error {
			fastDone <- struct{}{}
			return nil
		}

		for i := range 6 {
			Expect(d.Deploy(ctx, "ns", "c", "helm-"+string(rune('a'+i)), string(libsveltosv1beta1.FeatureHelm),
				libsveltosv1beta1.ClusterTypeSveltos, false, slowHandler, nil, deployer.Options{})).To(Succeed())
		}
		for range 3 {
			Eventually(slowStarted, time.Second).Should(Receive())
		}

		Expect(d.Deploy(ctx, "ns", "c", "fast-cm", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false, fastHandler, nil, deployer.Options{})).To(Succeed())
		Eventually(fastDone, 300*time.Millisecond).Should(Receive())
	})

	It("suppresses OnComplete callback when SkipOnCompleteOption is set", func() {
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)

		d := fastdeployer.New(ctx, logr.Discard(), nil, 2)
		Expect(d.RegisterFeatureID(string(libsveltosv1beta1.FeatureResources))).To(Succeed())

		woken := make(chan string, 4)
		d.SetOnComplete(func(_, _, applicant, _ string, _ libsveltosv1beta1.ClusterType, _ bool, _ error) {
			woken <- applicant
		})

		ran := make(chan struct{}, 1)
		h := func(_ context.Context, _ client.Client, _, _, _, _ string, _ libsveltosv1beta1.ClusterType,
			_ deployer.Options, _ logr.Logger) error {
			ran <- struct{}{}
			return nil
		}

		skipOpts := deployer.Options{
			HandlerOptions: map[string]any{fastdeployer.SkipOnCompleteOption: true},
		}
		Expect(d.Deploy(ctx, "ns", "c", "pull-cs", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false, h, nil, skipOpts)).To(Succeed())

		Eventually(ran, time.Second).Should(Receive())
		Consistently(woken, 50*time.Millisecond).ShouldNot(Receive())

		res := d.GetResult(ctx, "ns", "c", "pull-cs", string(libsveltosv1beta1.FeatureResources),
			libsveltosv1beta1.ClusterTypeSveltos, false)
		Expect(res.ResultStatus).To(Equal(deployer.Deployed))
	})
})
