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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	tracerName             = "github.com/projectsveltos/addon-controller"
	maxErrorMessageLen     = 256
	otlpExporterTimeout    = 5 * time.Second
	otelBatchTimeout       = 500 * time.Millisecond
	otelExportTimeout      = 5 * time.Second
	otelMaxExportBatchSize = 2048
	otelMaxQueueSize       = 32768
)

type tracerHolder struct {
	t trace.Tracer
}

var (
	tracingEnabled atomic.Bool
	globalTracer   atomic.Pointer[tracerHolder]
	noopSpan       = trace.SpanFromContext(context.Background())
)

func init() {
	globalTracer.Store(&tracerHolder{t: noop.NewTracerProvider().Tracer(tracerName)})
}

// Config configures OpenTelemetry tracing for addon-controller.
type Config struct {
	ServiceName    string
	ServiceVersion string
	OTLPEndpoint   string
	OTLPInsecure   bool
	SampleRatio    float64
}

// Enabled reports whether OpenTelemetry tracing is active.
// Hot paths can guard attribute allocation behind this fast atomic check.
func Enabled() bool {
	return tracingEnabled.Load()
}

// Tracer returns the active OpenTelemetry tracer (noop when disabled).
func Tracer() trace.Tracer {
	return globalTracer.Load().t
}

// StartSpan starts a span if tracing is enabled; otherwise returns ctx and a noop span
// with minimal overhead.
func StartSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !tracingEnabled.Load() {
		return ctx, noopSpan
	}
	if len(attrs) > 0 {
		return Tracer().Start(ctx, name, trace.WithAttributes(attrs...))
	}
	return Tracer().Start(ctx, name)
}

// sanitizeErrorMessage caps error messages exported to OpenTelemetry spans on a valid
// UTF-8 rune boundary so large rendered templates or sensitive payloads are never exported verbatim.
func sanitizeErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > maxErrorMessageLen {
		cut := maxErrorMessageLen
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "...[truncated]"
	}
	return msg
}

// sanitizeURLPath redacts Secret names from Kubernetes API URL paths before recording
// them as OpenTelemetry span attributes.
func sanitizeURLPath(p string) string {
	const seg = "/secrets/"
	idx := strings.Index(p, seg)
	if idx < 0 {
		return p
	}
	rest := p[idx+len(seg):]
	if rest == "" {
		return p
	}
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		return p[:idx+len(seg)] + ":redacted" + rest[slash:]
	}
	return p[:idx+len(seg)] + ":redacted"
}

// WaitingError is returned when a request was accepted (or is still running) and the caller
// must come back later. It is part of normal operation, not a failure, so EndSpan does not
// mark the span as an error. The message is kept as is, so logs and callers see no difference.
type WaitingError struct {
	msg string
}

// NewWaitingError returns a WaitingError with a formatted message.
func NewWaitingError(format string, args ...any) error {
	return &WaitingError{msg: fmt.Sprintf(format, args...)}
}

func (e *WaitingError) Error() string {
	return e.msg
}

// IsWaiting reports whether err is, or wraps, a WaitingError.
func IsWaiting(err error) bool {
	var w *WaitingError
	return errors.As(err, &w)
}

// EndSpan records any error on span (sanitized/truncated) and ends it.
// A WaitingError is not a failure: the span status stays unset and the span is tagged
// sveltos.waiting instead.
func EndSpan(span trace.Span, err error) {
	if !tracingEnabled.Load() || span == nil {
		return
	}
	if IsWaiting(err) {
		span.SetAttributes(attribute.Bool("sveltos.waiting", true))
	} else if err != nil {
		msg := sanitizeErrorMessage(err)
		span.SetStatus(codes.Error, msg)
		span.SetAttributes(attribute.String("error.message", msg))
	}
	span.End()
}

// Init initializes the global OpenTelemetry TracerProvider.
// If OTLPEndpoint is empty, tracing remains disabled (negligible overhead).
//
// When enabled, this sets the global TracerProvider and TextMapPropagator. Any other
// OpenTelemetry-instrumented library in the binary (for example otelhttp used by Helm or
// registry clients) then emits spans too, and may add traceparent headers to its outbound requests.
func Init(ctx context.Context, cfg Config) (func(context.Context) error, error) {
	if cfg.OTLPEndpoint == "" {
		tracingEnabled.Store(false)
		globalTracer.Store(&tracerHolder{t: noop.NewTracerProvider().Tracer(tracerName)})
		return func(context.Context) error { return nil }, nil
	}

	if cfg.ServiceName == "" {
		cfg.ServiceName = "sveltos-addon-controller"
	}
	if cfg.SampleRatio <= 0 || cfg.SampleRatio > 1 {
		cfg.SampleRatio = 1.0
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(cfg.ServiceName),
			semconv.ServiceVersion(cfg.ServiceVersion),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("create otel resource: %w", err)
	}

	grpcOpts := []otlptracegrpc.Option{
		otlptracegrpc.WithTimeout(otlpExporterTimeout),
		otlptracegrpc.WithCompressor("gzip"),
	}
	lowerEndpoint := strings.ToLower(cfg.OTLPEndpoint)
	if strings.HasPrefix(lowerEndpoint, "http://") || strings.HasPrefix(lowerEndpoint, "https://") {
		grpcOpts = append(grpcOpts, otlptracegrpc.WithEndpointURL(cfg.OTLPEndpoint))
		if strings.HasPrefix(lowerEndpoint, "http://") || cfg.OTLPInsecure {
			grpcOpts = append(grpcOpts, otlptracegrpc.WithInsecure())
		}
	} else {
		grpcOpts = append(grpcOpts, otlptracegrpc.WithEndpoint(cfg.OTLPEndpoint))
		if cfg.OTLPInsecure {
			grpcOpts = append(grpcOpts, otlptracegrpc.WithInsecure())
		}
	}
	exp, expErr := otlptracegrpc.New(ctx, grpcOpts...)
	if expErr != nil {
		return nil, fmt.Errorf("create otlp trace exporter: %w", expErr)
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.SampleRatio))),
		sdktrace.WithBatcher(exp,
			sdktrace.WithBatchTimeout(otelBatchTimeout),
			sdktrace.WithExportTimeout(otelExportTimeout),
			sdktrace.WithMaxExportBatchSize(otelMaxExportBatchSize),
			sdktrace.WithMaxQueueSize(otelMaxQueueSize),
		),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	globalTracer.Store(&tracerHolder{t: tp.Tracer(tracerName)})
	tracingEnabled.Store(true)

	shutdown := func(shutdownCtx context.Context) error {
		tracingEnabled.Store(false)
		globalTracer.Store(&tracerHolder{t: noop.NewTracerProvider().Tracer(tracerName)})
		return tp.Shutdown(shutdownCtx)
	}
	return shutdown, nil
}

// WrapTransport wraps an http.RoundTripper to emit lightweight OpenTelemetry spans
// for Kubernetes API calls (tagging discovery requests and the HTTP status code).
// A span is marked as an error only for transport errors, 5xx and 429. 4xx such as 404 and
// 409 are normal for the addon-controller and are only visible in http.status_code.
// A span ends when the response headers arrive, so reading a large body is not in its duration.
// Avoids double-wrapping if rt is already a k8sTracingTransport.
func WrapTransport(clusterRole string, rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	if _, already := rt.(*k8sTracingTransport); already {
		return rt
	}
	return &k8sTracingTransport{
		clusterRole: clusterRole,
		base:        rt,
	}
}

type k8sTracingTransport struct {
	clusterRole string
	base        http.RoundTripper
}

// WrappedRoundTripper exposes the underlying transport for client-go helpers.
func (t *k8sTracingTransport) WrappedRoundTripper() http.RoundTripper {
	return t.base
}

// CloseIdleConnections forwards idle connection cleanup through nested wrappers
// so http.Client.CloseIdleConnections() works on LRU eviction and invalidation.
func (t *k8sTracingTransport) CloseIdleConnections() {
	type closeIdler interface {
		CloseIdleConnections()
	}
	type wrapper interface {
		WrappedRoundTripper() http.RoundTripper
	}
	cur := t.base
	for cur != nil {
		if ci, ok := cur.(closeIdler); ok {
			ci.CloseIdleConnections()
			return
		}
		if w, ok := cur.(wrapper); ok {
			cur = w.WrappedRoundTripper()
		} else {
			return
		}
	}
}

// isDiscoveryRequest returns true for the API discovery endpoints: /api, /apis, /version,
// /api/<version> and /apis/<group>/<version>.
func isDiscoveryRequest(method, path string) bool {
	if path == "/api" || path == "/apis" || path == "/version" {
		return true
	}
	if method != http.MethodGet {
		return false
	}
	slashes := strings.Count(path, "/")
	return (slashes == 2 && strings.HasPrefix(path, "/api/")) ||
		(slashes == 3 && strings.HasPrefix(path, "/apis/"))
}

func (t *k8sTracingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !tracingEnabled.Load() {
		return t.base.RoundTrip(req)
	}
	path := req.URL.Path
	// Skip long-lived watch streams so we don't hold open spans indefinitely.
	if req.URL.Query().Get("watch") == "true" {
		return t.base.RoundTrip(req)
	}

	isDiscovery := isDiscoveryRequest(req.Method, path)

	spanName := "k8s.api"
	if isDiscovery {
		spanName = "k8s.discovery"
	}

	ctx, span := Tracer().Start(req.Context(), spanName,
		trace.WithAttributes(
			attribute.String("k8s.cluster_role", t.clusterRole),
			attribute.String("http.method", req.Method),
			attribute.String("url.path", sanitizeURLPath(path)),
			attribute.Bool("k8s.is_discovery", isDiscovery),
		),
	)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		msg := sanitizeErrorMessage(err)
		span.SetStatus(codes.Error, msg)
		span.SetAttributes(attribute.String("error.message", msg))
		span.End()
		return resp, err
	}
	span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))
	if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests {
		span.SetStatus(codes.Error, resp.Status)
	}
	span.End()
	return resp, nil
}
