/*
Copyright 2026 Kunal Dadlani.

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

// Package telemetry configures optional OpenTelemetry distributed tracing for the RolloutGuard manager.
//
// Traces are exported over OTLP/HTTP (the standard collector port is :4318, path /v1/traces).
// When no endpoint is configured, Setup leaves the global no-op TracerProvider in place, so
// instrumentation adds no measurable overhead.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const (
	// DefaultServiceName is used as service.name when Config.ServiceName is empty.
	DefaultServiceName = "rolloutguard"
	// EnvEndpoint is the standard OpenTelemetry environment variable consulted when no endpoint flag is set.
	EnvEndpoint = "OTEL_EXPORTER_OTLP_ENDPOINT"
)

// Config configures the OpenTelemetry tracer provider.
type Config struct {
	// Endpoint is the OTLP/HTTP collector endpoint, either "host:port" or a URL such as
	// "http://otel-collector:4318". Empty disables tracing.
	Endpoint string
	// Insecure sends spans over plain HTTP instead of TLS. A URL with an "http://" scheme implies insecure.
	Insecure bool
	// SampleRatio is the fraction of root traces sampled, in [0, 1].
	SampleRatio float64
	// ServiceName is reported as the service.name resource attribute (default "rolloutguard").
	ServiceName string
	// ServiceVersion is reported as the service.version resource attribute when non-empty.
	ServiceVersion string
}

// ShutdownFunc flushes and releases tracing resources.
type ShutdownFunc func(context.Context) error

func noopShutdown(context.Context) error { return nil }

// Enabled reports whether tracing is configured.
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.Endpoint) != ""
}

// Validate checks the configuration. A disabled configuration (empty Endpoint) is always valid.
func (c Config) Validate() error {
	if math.IsNaN(c.SampleRatio) || c.SampleRatio < 0 || c.SampleRatio > 1 {
		return fmt.Errorf("otel sample ratio must be between 0 and 1, got %v", c.SampleRatio)
	}
	if !c.Enabled() {
		return nil
	}
	_, _, err := parseEndpoint(c.Endpoint)
	return err
}

// parseEndpoint splits an endpoint into host:port and whether the scheme implies plain HTTP.
// A path other than "/" is preserved and used as-is by the exporter.
func parseEndpoint(endpoint string) (hostOrURL string, plainHTTP bool, err error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return "", false, errors.New("otel endpoint is empty")
	}
	if !strings.Contains(endpoint, "://") {
		if strings.ContainsAny(endpoint, "/ ") {
			return "", false, fmt.Errorf("invalid otel endpoint %q: expected host:port or http(s)://host:port", endpoint)
		}
		return endpoint, false, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", false, fmt.Errorf("invalid otel endpoint %q: %w", endpoint, err)
	}
	switch u.Scheme {
	case "http":
		plainHTTP = true
	case "https":
	default:
		return "", false, fmt.Errorf("invalid otel endpoint %q: scheme must be http or https", endpoint)
	}
	if u.Host == "" {
		return "", false, fmt.Errorf("invalid otel endpoint %q: missing host", endpoint)
	}
	if u.Path != "" && u.Path != "/" {
		return u.String(), plainHTTP, nil
	}
	return u.Host, plainHTTP, nil
}

// Setup installs a global OpenTelemetry TracerProvider exporting over OTLP/HTTP together with the
// W3C TraceContext and Baggage propagators. When cfg.Endpoint is empty it installs nothing and
// returns a no-op shutdown, keeping the default no-op tracer.
//
// The returned shutdown function flushes pending spans and should be called on manager exit.
func Setup(ctx context.Context, cfg Config) (ShutdownFunc, error) {
	if err := cfg.Validate(); err != nil {
		return noopShutdown, err
	}
	if !cfg.Enabled() {
		return noopShutdown, nil
	}

	target, plainHTTP, err := parseEndpoint(cfg.Endpoint)
	if err != nil {
		return noopShutdown, err
	}
	var opts []otlptracehttp.Option
	if strings.Contains(target, "://") {
		opts = append(opts, otlptracehttp.WithEndpointURL(target))
	} else {
		opts = append(opts, otlptracehttp.WithEndpoint(target))
	}
	if cfg.Insecure || plainHTTP {
		opts = append(opts, otlptracehttp.WithInsecure())
	}

	exporter, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return noopShutdown, fmt.Errorf("create OTLP/HTTP trace exporter: %w", err)
	}

	tp := newTracerProvider(cfg, sdktrace.WithBatcher(exporter))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(NewPropagator())
	return tp.Shutdown, nil
}

// NewPropagator returns the W3C TraceContext + Baggage composite propagator.
func NewPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
}

func newTracerProvider(cfg Config, opts ...sdktrace.TracerProviderOption) *sdktrace.TracerProvider {
	serviceName := cfg.ServiceName
	if serviceName == "" {
		serviceName = DefaultServiceName
	}
	attrs := []attribute.KeyValue{attribute.String("service.name", serviceName)}
	if cfg.ServiceVersion != "" {
		attrs = append(attrs, attribute.String("service.version", cfg.ServiceVersion))
	}
	opts = append(opts,
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.SampleRatio))),
		sdktrace.WithResource(resource.NewSchemaless(attrs...)),
	)
	return sdktrace.NewTracerProvider(opts...)
}
