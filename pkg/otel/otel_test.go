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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	sveltosotel "github.com/projectsveltos/addon-controller/pkg/otel"
)

var _ = Describe("OpenTelemetry", func() {
	It("remains disabled when OTLP endpoint is empty", func() {
		shutdown, err := sveltosotel.Init(context.Background(), sveltosotel.Config{})
		Expect(err).To(BeNil())
		Expect(sveltosotel.Enabled()).To(BeFalse())

		_, span := sveltosotel.StartSpan(context.Background(), "noop.op")
		sveltosotel.EndSpan(span, nil)
		Expect(shutdown(context.Background())).To(Succeed())
	})

	DescribeTable("handles unreachable OTLP endpoints without hanging",
		func(endpoint string) {
			shutdown, err := sveltosotel.Init(context.Background(), sveltosotel.Config{
				ServiceName:  "test-otlp-resilience",
				OTLPEndpoint: endpoint,
				OTLPInsecure: true,
				SampleRatio:  1.0,
			})
			Expect(err).To(BeNil())

			_, span := sveltosotel.StartSpan(context.Background(), "test.op")
			sveltosotel.EndSpan(span, nil)

			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			// Shutdown may return an export error when collector is down, but must return
			// promptly without hanging or leaving tracingEnabled stuck true.
			_ = shutdown(shutdownCtx)
			Expect(sveltosotel.Enabled()).To(BeFalse())
		},
		Entry("with http URL scheme", "http://127.0.0.1:1"),
		Entry("with bare host:port", "127.0.0.1:1"),
	)
})
