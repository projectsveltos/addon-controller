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
	"testing"
	"time"

	sveltosotel "github.com/projectsveltos/addon-controller/pkg/otel"
)

func TestDisabledWhenEndpointEmpty(t *testing.T) {
	shutdown, err := sveltosotel.Init(context.Background(), sveltosotel.Config{})
	if err != nil {
		t.Fatalf("Init(empty) failed: %v", err)
	}
	if sveltosotel.Enabled() {
		t.Fatal("expected tracing to remain disabled when endpoint is empty")
	}
	_, span := sveltosotel.StartSpan(context.Background(), "noop.op")
	sveltosotel.EndSpan(span, nil)
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
}

func TestOTLPUnreachableEndpointAndURLHandling(t *testing.T) {
	for _, endpoint := range []string{"http://127.0.0.1:1", "127.0.0.1:1"} {
		t.Run(endpoint, func(t *testing.T) {
			shutdown, err := sveltosotel.Init(context.Background(), sveltosotel.Config{
				ServiceName:  "test-otlp-resilience",
				OTLPEndpoint: endpoint,
				OTLPInsecure: true,
				SampleRatio:  1.0,
			})
			if err != nil {
				t.Fatalf("Init(%q) failed: %v", endpoint, err)
			}
			_, span := sveltosotel.StartSpan(context.Background(), "test.op")
			sveltosotel.EndSpan(span, nil)

			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			// Shutdown may return an export error when collector is down, but MUST return
			// promptly without hanging or leaving tracingEnabled stuck true.
			_ = shutdown(shutdownCtx)
			if sveltosotel.Enabled() {
				t.Fatal("expected tracingEnabled=false after shutdown")
			}
		})
	}
}
