package observability

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type recordingExporter struct {
	spans []sdktrace.ReadOnlySpan
}

func (e *recordingExporter) ExportSpans(
	_ context.Context,
	spans []sdktrace.ReadOnlySpan,
) error {
	e.spans = append(e.spans, spans...)
	return nil
}

func (e *recordingExporter) Shutdown(context.Context) error {
	return nil
}

func TestInitializeTracing(t *testing.T) {
	previousProvider := otel.GetTracerProvider()
	previousPropagator := otel.GetTextMapPropagator()

	tracingMu.Lock()
	tracingInitialized = false
	tracingMu.Unlock()

	t.Cleanup(func() {
		tracingMu.Lock()
		tracingInitialized = false
		tracingMu.Unlock()

		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})

	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_SERVICE_NAME", "")

	exporter := &recordingExporter{}

	shutdown, err := initializeTracing(
		context.Background(),
		func(context.Context) (sdktrace.SpanExporter, error) {
			return exporter, nil
		},
	)
	if err != nil {
		t.Fatalf("initialize tracing: %v", err)
	}

	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf(
			"global tracer provider is %T, want *trace.TracerProvider",
			otel.GetTracerProvider(),
		)
	}

	tracer := otel.Tracer("torus-proxy-test")

	_, span := tracer.Start(context.Background(), "test-span")
	span.End()

	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		time.Second,
	)
	defer cancel()

	if err := shutdown(shutdownCtx); err != nil {
		t.Fatalf("shutdown tracing: %v", err)
	}

	if got := len(exporter.spans); got != 1 {
		t.Fatalf("exported spans = %d, want 1", got)
	}

	serviceNameFound := false

	for _, attr := range exporter.spans[0].Resource().Attributes() {
		if attr.Key != attribute.Key("service.name") {
			continue
		}

		serviceNameFound = attr.Value.AsString() == serviceName
		break
	}

	if !serviceNameFound {
		t.Fatalf(
			"exported span does not contain service.name=%q",
			serviceName,
		)
	}

	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("second shutdown: %v", err)
	}

	if _, err := initializeTracing(
		context.Background(),
		func(context.Context) (sdktrace.SpanExporter, error) {
			t.Fatal("exporter factory called during reinitialization")
			return nil, nil
		},
	); err == nil {
		t.Fatal("expected reinitialization to fail")
	}

	fields := strings.Join(
		otel.GetTextMapPropagator().Fields(),
		",",
	)

	for _, field := range []string{
		"traceparent",
		"tracestate",
		"baggage",
	} {
		if !strings.Contains(fields, field) {
			t.Errorf(
				"global propagator fields %q do not contain %q",
				fields,
				field,
			)
		}
	}
}

func TestInitializeTracingServiceNameFromEnv(t *testing.T) {
	previousProvider := otel.GetTracerProvider()
	previousPropagator := otel.GetTextMapPropagator()

	tracingMu.Lock()
	tracingInitialized = false
	tracingMu.Unlock()

	t.Cleanup(func() {
		tracingMu.Lock()
		tracingInitialized = false
		tracingMu.Unlock()

		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})

	t.Setenv(
		"OTEL_RESOURCE_ATTRIBUTES",
		"deployment.environment.name=staging,service.name=from-resource-attributes",
	)
	t.Setenv("OTEL_SERVICE_NAME", "test-torus")

	exporter := &recordingExporter{}

	shutdown, err := initializeTracing(
		context.Background(),
		func(context.Context) (sdktrace.SpanExporter, error) {
			return exporter, nil
		},
	)
	if err != nil {
		t.Fatalf("initialize tracing: %v", err)
	}

	tracer := otel.Tracer("torus-proxy-test")
	_, span := tracer.Start(context.Background(), "test-span")
	span.End()

	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		time.Second,
	)
	defer cancel()

	if err := shutdown(shutdownCtx); err != nil {
		t.Fatalf("shutdown tracing: %v", err)
	}

	if len(exporter.spans) != 1 {
		t.Fatalf("exported spans = %d, want 1", len(exporter.spans))
	}

	serviceNameFound := false
	environmentFound := false

	for _, attr := range exporter.spans[0].Resource().Attributes() {
		switch attr.Key {
		case "service.name":
			serviceNameFound = attr.Value.AsString() == "test-torus"

		case "deployment.environment.name":
			environmentFound = attr.Value.AsString() == "staging"
		}
	}

	if !serviceNameFound {
		t.Fatal("service.name did not respect OTEL_SERVICE_NAME precedence")
	}

	if !environmentFound {
		t.Fatal("deployment.environment.name was not loaded from OTEL_RESOURCE_ATTRIBUTES")
	}
}

func TestInitializeTracingNoExporter(t *testing.T) {
	previousProvider := otel.GetTracerProvider()
	previousPropagator := otel.GetTextMapPropagator()

	tracingMu.Lock()
	tracingInitialized = false
	tracingMu.Unlock()

	t.Cleanup(func() {
		tracingMu.Lock()
		tracingInitialized = false
		tracingMu.Unlock()

		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
	})

	t.Setenv("OTEL_TRACES_EXPORTER", "")
	shutdown, err := InitializeTracing(context.Background())
	if err != nil {
		t.Fatalf("initialize tracing without exporter: %v", err)
	}

	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown tracing without exporter: %v", err)
	}

	tracingMu.Lock()
	tracingInitialized = false
	tracingMu.Unlock()

	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	shutdown, err = InitializeTracing(context.Background())
	if err != nil {
		t.Fatalf("initialize tracing with exporter=none: %v", err)
	}

	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown tracing with exporter=none: %v", err)
	}
}

func TestNewSpanExporterSelection(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		unset    bool
		wantNoop bool
		wantErr  bool
	}{
		{
			name:     "unset exporter",
			unset:    true,
			wantNoop: true,
		},
		{
			name:     "empty exporter",
			value:    "",
			wantNoop: true,
		},
		{
			name:     "explicit none",
			value:    "none",
			wantNoop: true,
		},
		{
			name:  "console exporter",
			value: "console",
		},
		{
			name:    "invalid exporter",
			value:   "invalid",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.unset {
				t.Setenv("OTEL_TRACES_EXPORTER", "")
				if err := os.Unsetenv("OTEL_TRACES_EXPORTER"); err != nil {
					t.Fatalf("unset exporter environment variable: %v", err)
				}
			} else {
				t.Setenv("OTEL_TRACES_EXPORTER", tt.value)
			}

			exporter, err := newSpanExporter(context.Background())

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected exporter initialization to fail")
				}
				return
			}

			if err != nil {
				t.Fatalf("new span exporter: %v", err)
			}

			if exporter == nil {
				t.Fatal("exporter is nil")
			}

			if got := isNoopSpanExporter(exporter); got != tt.wantNoop {
				t.Fatalf(
					"isNoopSpanExporter() = %v, want %v",
					got,
					tt.wantNoop,
				)
			}

			if err := exporter.Shutdown(context.Background()); err != nil {
				t.Fatalf("shutdown exporter: %v", err)
			}
		})
	}
}

func TestNewSpanExporterOTLPProtocols(t *testing.T) {
	tests := []struct {
		name     string
		protocol string
		wantErr  bool
	}{
		{
			name:     "http protobuf",
			protocol: "http/protobuf",
		},
		{
			name:     "grpc",
			protocol: "grpc",
		},
		{
			name:     "invalid protocol",
			protocol: "invalid",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", tt.protocol)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "")

			exporter, err := newSpanExporter(context.Background())

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected exporter initialization to fail")
				}
				return
			}

			if err != nil {
				t.Fatalf("new span exporter: %v", err)
			}

			if exporter == nil {
				t.Fatal("exporter is nil")
			}

			if err := exporter.Shutdown(context.Background()); err != nil {
				t.Fatalf("shutdown exporter: %v", err)
			}
		})
	}
}

func TestInitializeTracingSamplingFromEnv(t *testing.T) {
	tests := []struct {
		name       string
		sampler    string
		samplerArg string
		unset      bool
		wantSpans  int
	}{
		{
			name:      "default sampler",
			unset:     true,
			wantSpans: 1,
		},
		{
			name:      "always on",
			sampler:   "always_on",
			wantSpans: 1,
		},
		{
			name:      "always off",
			sampler:   "always_off",
			wantSpans: 0,
		},
		{
			name:       "trace ID ratio zero",
			sampler:    "traceidratio",
			samplerArg: "0",
			wantSpans:  0,
		},
		{
			name:       "trace ID ratio one",
			sampler:    "traceidratio",
			samplerArg: "1",
			wantSpans:  1,
		},
		{
			name:       "parent based trace ID ratio zero",
			sampler:    "parentbased_traceidratio",
			samplerArg: "0",
			wantSpans:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			previousProvider := otel.GetTracerProvider()
			previousPropagator := otel.GetTextMapPropagator()

			tracingMu.Lock()
			tracingInitialized = false
			tracingMu.Unlock()

			t.Cleanup(func() {
				tracingMu.Lock()
				tracingInitialized = false
				tracingMu.Unlock()

				otel.SetTracerProvider(previousProvider)
				otel.SetTextMapPropagator(previousPropagator)
			})

			if tt.unset {
				t.Setenv("OTEL_TRACES_SAMPLER", "")
				if err := os.Unsetenv("OTEL_TRACES_SAMPLER"); err != nil {
					t.Fatalf("unset sampler: %v", err)
				}
			} else {
				t.Setenv("OTEL_TRACES_SAMPLER", tt.sampler)
			}

			t.Setenv("OTEL_TRACES_SAMPLER_ARG", tt.samplerArg)
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
			t.Setenv("OTEL_SERVICE_NAME", "")

			exporter := &recordingExporter{}

			shutdown, err := initializeTracing(
				context.Background(),
				func(context.Context) (sdktrace.SpanExporter, error) {
					return exporter, nil
				},
			)
			if err != nil {
				t.Fatalf("initialize tracing: %v", err)
			}

			tracer := otel.Tracer("sampling-test")
			_, span := tracer.Start(context.Background(), "test-span")
			span.End()

			shutdownCtx, cancel := context.WithTimeout(
				context.Background(),
				time.Second,
			)
			defer cancel()

			if err := shutdown(shutdownCtx); err != nil {
				t.Fatalf("shutdown tracing: %v", err)
			}

			if got := len(exporter.spans); got != tt.wantSpans {
				t.Fatalf(
					"exported spans = %d, want %d",
					got,
					tt.wantSpans,
				)
			}
		})
	}
}
