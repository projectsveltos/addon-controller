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
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	sveltosotel "github.com/projectsveltos/addon-controller/pkg/otel"
)

type statusRoundTripper struct {
	statusCode int
	err        error
}

func (s *statusRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &http.Response{StatusCode: s.statusCode, Status: fmt.Sprintf("%d status", s.statusCode),
		Body: http.NoBody}, nil
}

func hasAttribute(span sdktrace.ReadOnlySpan, key string, value attribute.Value) bool {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key && kv.Value == value {
			return true
		}
	}
	return false
}

var _ = Describe("OpenTelemetry helpers", func() {
	Context("sanitizeErrorMessage", func() {
		It("returns an empty string for a nil error", func() {
			Expect(sveltosotel.SanitizeErrorMessage(nil)).To(BeEmpty())
		})

		It("leaves a short message untouched", func() {
			Expect(sveltosotel.SanitizeErrorMessage(errors.New("short"))).To(Equal("short"))
		})

		It("cuts a long message at 256 bytes", func() {
			msg := sveltosotel.SanitizeErrorMessage(errors.New(strings.Repeat("a", 300)))
			Expect(msg).To(Equal(strings.Repeat("a", 256) + "...[truncated]"))
		})

		It("never cuts inside a multibyte rune", func() {
			// 255 single bytes, then a two bytes rune that straddles the 256 limit.
			long := strings.Repeat("a", 255) + strings.Repeat("é", 20)
			msg := sveltosotel.SanitizeErrorMessage(errors.New(long))
			Expect(utf8.ValidString(msg)).To(BeTrue())
			Expect(msg).To(Equal(strings.Repeat("a", 255) + "...[truncated]"))
		})
	})

	DescribeTable("sanitizeURLPath",
		func(path, expected string) {
			Expect(sveltosotel.SanitizeURLPath(path)).To(Equal(expected))
		},
		Entry("redacts the Secret name",
			"/api/v1/namespaces/ns/secrets/my-secret", "/api/v1/namespaces/ns/secrets/:redacted"),
		Entry("redacts the Secret name and keeps the subresource",
			"/api/v1/namespaces/ns/secrets/my-secret/status", "/api/v1/namespaces/ns/secrets/:redacted/status"),
		Entry("keeps a list of Secrets",
			"/api/v1/namespaces/ns/secrets", "/api/v1/namespaces/ns/secrets"),
		Entry("keeps a list of Secrets with trailing slash",
			"/api/v1/namespaces/ns/secrets/", "/api/v1/namespaces/ns/secrets/"),
		Entry("keeps other resources",
			"/api/v1/namespaces/ns/configmaps/my-cm", "/api/v1/namespaces/ns/configmaps/my-cm"),
	)

	DescribeTable("isDiscoveryRequest",
		func(method, path string, expected bool) {
			Expect(sveltosotel.IsDiscoveryRequest(method, path)).To(Equal(expected))
		},
		Entry("/api", http.MethodGet, "/api", true),
		Entry("/apis", http.MethodGet, "/apis", true),
		Entry("/version", http.MethodGet, "/version", true),
		Entry("core group version", http.MethodGet, "/api/v1", true),
		Entry("named group version", http.MethodGet, "/apis/apps/v1", true),
		Entry("core resource list", http.MethodGet, "/api/v1/namespaces", false),
		Entry("named group resource list", http.MethodGet, "/apis/apps/v1/deployments", false),
		Entry("core group version with a method other than GET", http.MethodPost, "/api/v1", false),
		Entry("namespaced resource", http.MethodGet, "/api/v1/namespaces/ns/configmaps", false),
	)

	Context("EndSpan", func() {
		var (
			recorder *tracetest.SpanRecorder
			restore  func()
		)

		BeforeEach(func() {
			recorder = tracetest.NewSpanRecorder()
			restore = sveltosotel.EnableForTest(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
		})

		AfterEach(func() {
			restore()
		})

		endWith := func(err error) sdktrace.ReadOnlySpan {
			_, span := sveltosotel.StartSpan(context.Background(), "test.op")
			sveltosotel.EndSpan(span, err)
			ended := recorder.Ended()
			Expect(ended).To(HaveLen(1))
			return ended[0]
		}

		It("leaves the status unset on success", func() {
			Expect(endWith(nil).Status().Code).To(Equal(codes.Unset))
		})

		It("sets the error status on a failure", func() {
			span := endWith(errors.New("boom"))
			Expect(span.Status().Code).To(Equal(codes.Error))
			Expect(span.Status().Description).To(Equal("boom"))
		})

		It("does not set the error status on a waiting error, and tags the span", func() {
			span := endWith(sveltosotel.NewWaitingError("request is queued"))
			Expect(span.Status().Code).To(Equal(codes.Unset))
			Expect(hasAttribute(span, "sveltos.waiting", attribute.BoolValue(true))).To(BeTrue())
		})

		It("recognizes a wrapped waiting error", func() {
			err := fmt.Errorf("outer: %w", sveltosotel.NewWaitingError("request is queued"))
			Expect(sveltosotel.IsWaiting(err)).To(BeTrue())
			Expect(endWith(err).Status().Code).To(Equal(codes.Unset))
		})

		It("keeps the message of a waiting error", func() {
			Expect(sveltosotel.NewWaitingError("cleanup of %s still in progress", "Helm").Error()).
				To(Equal("cleanup of Helm still in progress"))
			Expect(sveltosotel.IsWaiting(errors.New("request is queued"))).To(BeFalse())
		})
	})

	Context("WrapTransport", func() {
		var (
			recorder *tracetest.SpanRecorder
			restore  func()
		)

		BeforeEach(func() {
			recorder = tracetest.NewSpanRecorder()
			restore = sveltosotel.EnableForTest(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
		})

		AfterEach(func() {
			restore()
		})

		roundTrip := func(base http.RoundTripper, path string) sdktrace.ReadOnlySpan {
			req, err := http.NewRequest(http.MethodGet, "https://cluster.example.com"+path, http.NoBody)
			Expect(err).To(BeNil())
			_, _ = sveltosotel.WrapTransport("managed", base).RoundTrip(req)
			ended := recorder.Ended()
			Expect(ended).To(HaveLen(1))
			return ended[0]
		}

		DescribeTable("span status per HTTP status code",
			func(statusCode int, expected codes.Code) {
				span := roundTrip(&statusRoundTripper{statusCode: statusCode}, "/api/v1/namespaces/ns/configmaps/cm")
				Expect(span.Status().Code).To(Equal(expected))
				Expect(hasAttribute(span, "http.status_code", attribute.IntValue(statusCode))).To(BeTrue())
			},
			Entry("200", http.StatusOK, codes.Unset),
			Entry("404 is normal", http.StatusNotFound, codes.Unset),
			Entry("409 is normal", http.StatusConflict, codes.Unset),
			Entry("429 is throttling", http.StatusTooManyRequests, codes.Error),
			Entry("500", http.StatusInternalServerError, codes.Error),
			Entry("503", http.StatusServiceUnavailable, codes.Error),
		)

		It("sets the error status on a transport error", func() {
			span := roundTrip(&statusRoundTripper{err: errors.New("connection refused")}, "/api/v1/namespaces")
			Expect(span.Status().Code).To(Equal(codes.Error))
		})

		It("names discovery and resource requests differently, and records the cluster role", func() {
			span := roundTrip(&statusRoundTripper{statusCode: http.StatusOK}, "/apis/apps/v1")
			Expect(span.Name()).To(Equal("k8s.discovery"))
			Expect(hasAttribute(span, "k8s.cluster_role", attribute.StringValue("managed"))).To(BeTrue())
		})

		It("redacts the Secret name in url.path", func() {
			span := roundTrip(&statusRoundTripper{statusCode: http.StatusOK}, "/api/v1/namespaces/ns/secrets/my-secret")
			Expect(hasAttribute(span, "url.path",
				attribute.StringValue("/api/v1/namespaces/ns/secrets/:redacted"))).To(BeTrue())
		})

		It("does not wrap twice", func() {
			wrapped := sveltosotel.WrapTransport("managed", &statusRoundTripper{statusCode: http.StatusOK})
			Expect(sveltosotel.WrapTransport("managed", wrapped)).To(BeIdenticalTo(wrapped))
		})
	})
})
