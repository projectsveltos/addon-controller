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
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

var (
	SanitizeErrorMessage = sanitizeErrorMessage
	SanitizeURLPath      = sanitizeURLPath
	IsDiscoveryRequest   = isDiscoveryRequest
)

// EnableForTest turns tracing on with tracer provider tp and returns a function restoring the
// disabled state.
func EnableForTest(tp trace.TracerProvider) (restore func()) {
	globalTracer.Store(&tracerHolder{t: tp.Tracer(tracerName)})
	tracingEnabled.Store(true)
	return func() {
		tracingEnabled.Store(false)
		globalTracer.Store(&tracerHolder{t: noop.NewTracerProvider().Tracer(tracerName)})
	}
}

// StateCount returns the number of deployer trace states currently tracked.
func (d *InstrumentedDeployer) StateCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.states)
}
