package main

import (
	"context"
	"errors"

	"github.com/fujiwara/sssftp"
	"github.com/fujiwara/sssftp/otelsftp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// setupTelemetry makes srv report metrics and traces with OpenTelemetry
// over OTLP/HTTP. Where they go and everything else about the export is
// read from the standard environment variables (OTEL_EXPORTER_OTLP_ENDPOINT
// and the like). The function it returns sends what is still buffered and
// stops the export.
func setupTelemetry(ctx context.Context, srv *sssftp.Server) (shutdown func(context.Context) error, err error) {
	// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES take precedence over
	// the name given here.
	res, err := resource.New(ctx,
		resource.WithAttributes(
			attribute.String("service.name", "sssftp"),
			attribute.String("service.version", sssftp.Version),
		),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, err
	}
	traces, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	metrics, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, errors.Join(err, traces.Shutdown(ctx))
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(traces), sdktrace.WithResource(res))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metrics)), sdkmetric.WithResource(res))
	shutdown = func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}
	obs, err := otelsftp.NewObserver(otelsftp.WithTracerProvider(tp), otelsftp.WithMeterProvider(mp))
	if err != nil {
		return nil, errors.Join(err, shutdown(ctx))
	}
	srv.Observer = obs
	srv.ConfigureS3 = obs.ConfigureS3
	return shutdown, nil
}
