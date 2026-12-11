package observability

import (
	"context"
	"errors"
	"sync"

	"go.opentelemetry.io/contrib/exporters/autoexport"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

const serviceName = "torus-proxy"

var (
	tracingMu          sync.Mutex
	tracingInitialized bool
)

type spanExporterFactory func(context.Context) (sdktrace.SpanExporter, error)

type noopSpanExporter struct{}

func (noopSpanExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error {
	return nil
}

func (noopSpanExporter) Shutdown(context.Context) error {
	return nil
}

// InitializeTracing creates and installs Torus's process-wide OpenTelemetry
// tracer provider.
//
// Tracing initialization is intentionally process-scoped. Runtime generations
// control whether instrumentation is emitted, but they do not own the tracer
// provider or exporter lifecycle.
func InitializeTracing(ctx context.Context) (func(context.Context) error, error) {
	return initializeTracing(ctx, newSpanExporter)
}

func newSpanExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	return autoexport.NewSpanExporter(
		ctx,
		autoexport.WithFallbackSpanExporter(
			func(context.Context) (sdktrace.SpanExporter, error) {
				return noopSpanExporter{}, nil
			},
		),
	)
}

func initializeTracing(
	ctx context.Context,
	exporterFactory spanExporterFactory,
) (func(context.Context) error, error) {
	tracingMu.Lock()
	defer tracingMu.Unlock()

	if tracingInitialized {
		return nil, errors.New("tracing has already been initialized")
	}

	exporter, err := exporterFactory(ctx)
	if err != nil {
		return nil, err
	}

	if exporter == nil {
		return nil, errors.New("tracing exporter is nil")
	}

	res, err := resource.New(
		ctx,
		resource.WithAttributes(
			attribute.String("service.name", serviceName),
		),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil &&
		!errors.Is(err, resource.ErrPartialResource) &&
		!errors.Is(err, resource.ErrSchemaURLConflict) {
		_ = exporter.Shutdown(ctx)
		return nil, err
	}

	providerOptions := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
	}

	if !isNoopSpanExporter(exporter) {
		providerOptions = append(
			providerOptions,
			sdktrace.WithBatcher(exporter),
		)
	}

	provider := sdktrace.NewTracerProvider(providerOptions...)

	otel.SetTracerProvider(provider)
	otel.SetTextMapPropagator(
		propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{},
			propagation.Baggage{},
		),
	)

	tracingInitialized = true

	var shutdownOnce sync.Once
	var shutdownErr error

	shutdown := func(shutdownCtx context.Context) error {
		shutdownOnce.Do(func() {
			shutdownErr = provider.Shutdown(shutdownCtx)
		})

		return shutdownErr
	}

	return shutdown, nil
}

// isNoopSpanExporter reports whether tracing should produce no exported spans.
func isNoopSpanExporter(exporter sdktrace.SpanExporter) bool {
	if autoexport.IsNoneSpanExporter(exporter) {
		return true
	}

	_, ok := exporter.(noopSpanExporter)
	return ok
}
