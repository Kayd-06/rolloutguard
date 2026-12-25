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

package telemetry

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{name: "disabled default", cfg: Config{SampleRatio: 1}},
		{name: "host port", cfg: Config{Endpoint: "otel-collector:4318", SampleRatio: 1}},
		{name: "http url", cfg: Config{Endpoint: "http://otel-collector:4318", SampleRatio: 0.5}},
		{name: "https url with path", cfg: Config{Endpoint: "https://otel.example.com/otlp/v1/traces", SampleRatio: 0}},
		{name: "ratio above one", cfg: Config{Endpoint: "collector:4318", SampleRatio: 1.5}, wantErr: true},
		{name: "negative ratio", cfg: Config{SampleRatio: -0.1}, wantErr: true},
		{name: "nan ratio", cfg: Config{SampleRatio: math.NaN()}, wantErr: true},
		{name: "unsupported scheme", cfg: Config{Endpoint: "grpc://collector:4317", SampleRatio: 1}, wantErr: true},
		{name: "missing host", cfg: Config{Endpoint: "http://", SampleRatio: 1}, wantErr: true},
		{name: "path without scheme", cfg: Config{Endpoint: "collector:4318/v1/traces", SampleRatio: 1}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestParseEndpoint(t *testing.T) {
	tests := []struct {
		in        string
		want      string
		plainHTTP bool
	}{
		{in: "collector:4318", want: "collector:4318"},
		{in: "http://collector:4318", want: "collector:4318", plainHTTP: true},
		{in: "http://collector:4318/", want: "collector:4318", plainHTTP: true},
		{in: "https://collector:4318", want: "collector:4318"},
		{in: "https://collector/otlp/v1/traces", want: "https://collector/otlp/v1/traces"},
	}
	for _, tc := range tests {
		got, plain, err := parseEndpoint(tc.in)
		if err != nil {
			t.Fatalf("parseEndpoint(%q): %v", tc.in, err)
		}
		if got != tc.want || plain != tc.plainHTTP {
			t.Errorf("parseEndpoint(%q) = (%q, %v), want (%q, %v)", tc.in, got, plain, tc.want, tc.plainHTTP)
		}
	}
}

func TestSetupDisabledLeavesNoopTracer(t *testing.T) {
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(noop.NewTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	shutdown, err := Setup(context.Background(), Config{SampleRatio: 1})
	if err != nil {
		t.Fatalf("Setup disabled: %v", err)
	}
	if _, ok := otel.GetTracerProvider().(noop.TracerProvider); !ok {
		t.Fatalf("disabled Setup replaced the no-op TracerProvider with %T", otel.GetTracerProvider())
	}
	_, span := otel.Tracer("test").Start(context.Background(), "noop")
	if span.IsRecording() {
		t.Fatal("span is recording while tracing is disabled")
	}
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("noop shutdown: %v", err)
	}
}

func TestSetupDisabledRejectsInvalidSampleRatio(t *testing.T) {
	if _, err := Setup(context.Background(), Config{SampleRatio: 2}); err == nil {
		t.Fatal("expected error for sample ratio 2")
	}
}

type collector struct {
	mu    sync.Mutex
	paths []string
	bytes int
}

func (c *collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	c.paths = append(c.paths, r.URL.Path)
	c.bytes += len(body)
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
}

func TestSetupEnabledExportsOverOTLPHTTPAndShutsDown(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	sink := &collector{}
	srv := httptest.NewServer(sink)
	defer srv.Close()

	shutdown, err := Setup(context.Background(), Config{
		Endpoint:       srv.URL, // http:// scheme implies insecure
		SampleRatio:    1,
		ServiceName:    "rolloutguard",
		ServiceVersion: "test",
	})
	if err != nil {
		t.Fatalf("Setup enabled: %v", err)
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf("enabled Setup installed %T, want *sdktrace.TracerProvider", otel.GetTracerProvider())
	}

	_, span := otel.Tracer("test").Start(context.Background(), "exported")
	if !span.IsRecording() {
		t.Fatal("span is not recording while tracing is enabled")
	}
	span.End()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown (flush): %v", err)
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.paths) == 0 || sink.bytes == 0 {
		t.Fatalf("collector received no OTLP export (paths=%v bytes=%d)", sink.paths, sink.bytes)
	}
	for _, p := range sink.paths {
		if p != "/v1/traces" {
			t.Errorf("export path = %q, want /v1/traces", p)
		}
	}

	// Propagator installed by Setup must round-trip W3C trace context and baggage.
	carrier := propagation.MapCarrier{}
	member, _ := baggage.NewMember("tenant", "acme")
	bag, _ := baggage.New(member)
	otel.GetTextMapPropagator().Inject(baggage.ContextWithBaggage(context.Background(), bag), carrier)
	if carrier.Get("baggage") == "" {
		t.Errorf("propagator did not inject baggage: %v", carrier)
	}
}

func TestInMemorySpanRecordingAndParentSampling(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := newTracerProvider(Config{SampleRatio: 1, ServiceName: "rolloutguard", ServiceVersion: "v1"}, sdktrace.WithSyncer(exporter))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	ctx, parent := tp.Tracer("test").Start(context.Background(), "parent")
	_, child := tp.Tracer("test").Start(ctx, "child")
	child.End()
	parent.End()

	spans := exporter.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("recorded %d spans, want 2", len(spans))
	}
	byName := map[string]tracetest.SpanStub{}
	for _, s := range spans {
		byName[s.Name] = s
	}
	p, c := byName["parent"], byName["child"]
	if c.Parent.SpanID() != p.SpanContext.SpanID() || c.SpanContext.TraceID() != p.SpanContext.TraceID() {
		t.Fatalf("child span is not linked to parent")
	}
	foundName, foundVersion := false, false
	for _, kv := range p.Resource.Attributes() {
		if string(kv.Key) == "service.name" && kv.Value.AsString() == "rolloutguard" {
			foundName = true
		}
		if string(kv.Key) == "service.version" && kv.Value.AsString() == "v1" {
			foundVersion = true
		}
	}
	if !foundName || !foundVersion {
		t.Errorf("resource attributes missing service.name/service.version: %v", p.Resource.Attributes())
	}

	// SampleRatio 0 drops root spans, but ParentBased keeps children of a sampled remote parent.
	exporter.Reset()
	none := newTracerProvider(Config{SampleRatio: 0}, sdktrace.WithSyncer(exporter))
	defer func() { _ = none.Shutdown(context.Background()) }()
	_, dropped := none.Tracer("test").Start(context.Background(), "dropped")
	dropped.End()
	if got := len(exporter.GetSpans()); got != 0 {
		t.Fatalf("sample ratio 0 recorded %d root spans, want 0", got)
	}

	remote := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3},
		SpanID:     trace.SpanID{4, 5, 6},
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	_, kept := none.Tracer("test").Start(trace.ContextWithRemoteSpanContext(context.Background(), remote), "kept")
	kept.End()
	if got := len(exporter.GetSpans()); got != 1 {
		t.Fatalf("ParentBased recorded %d spans for sampled remote parent, want 1", got)
	}
}
