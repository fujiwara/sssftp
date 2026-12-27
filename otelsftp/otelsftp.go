// Package otelsftp reports what an sssftp.Server does as OpenTelemetry
// metrics and traces.
//
//	obs, err := otelsftp.NewObserver()
//	// ...
//	srv := &sssftp.Server{
//		Observer:    obs,
//		ConfigureS3: obs.ConfigureS3,
//		// ...
//	}
//
// The metrics are documented in docs/design/observability.md of the
// repository. Each SFTP operation is a span, and with ConfigureS3 set the
// S3 calls made for it are its children.
package otelsftp

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/tracing/smithyoteltracing"
	"github.com/fujiwara/sssftp"
	"github.com/pkg/sftp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// scope is the name of the instrumentation scope.
const scope = "github.com/fujiwara/sssftp/otelsftp"

// Attribute keys.
const (
	keyMethod    = attribute.Key("sssftp.auth.method")
	keyOutcome   = attribute.Key("sssftp.outcome")
	keyOperation = attribute.Key("sssftp.operation")
	keyDirection = attribute.Key("sssftp.direction")
	keyUser      = attribute.Key("sssftp.user")
	keyTenant    = attribute.Key("sssftp.tenant")
	keyPath      = attribute.Key("sssftp.path")
	keyTarget    = attribute.Key("sssftp.target")
	keyBytes     = attribute.Key("sssftp.bytes")
	keyStreams   = attribute.Key("sssftp.streams")
	keyThrottled = attribute.Key("sssftp.throttled")
)

type config struct {
	tracerProvider trace.TracerProvider
	meterProvider  metric.MeterProvider
}

// Option configures an Observer.
type Option func(*config)

// WithTracerProvider sets the provider of the tracer. The default is the
// global one.
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(c *config) { c.tracerProvider = tp }
}

// WithMeterProvider sets the provider of the meter. The default is the
// global one.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(c *config) { c.meterProvider = mp }
}

// Observer is an sssftp.Observer that records metrics and spans.
type Observer struct {
	tracerProvider trace.TracerProvider
	tracer         trace.Tracer

	connections      metric.Int64UpDownCounter
	logins           metric.Int64Counter
	operations       metric.Int64Counter
	activeOperations metric.Int64UpDownCounter
	duration         metric.Float64Histogram
	bytes            metric.Int64Counter
	readStreams      metric.Int64Counter
	throttled        metric.Float64Counter
}

var _ sssftp.Observer = (*Observer)(nil)

// NewObserver returns an Observer.
func NewObserver(opts ...Option) (*Observer, error) {
	cfg := config{
		tracerProvider: otel.GetTracerProvider(),
		meterProvider:  otel.GetMeterProvider(),
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	o := &Observer{
		tracerProvider: cfg.tracerProvider,
		tracer:         cfg.tracerProvider.Tracer(scope, trace.WithInstrumentationVersion(sssftp.Version)),
	}
	meter := cfg.meterProvider.Meter(scope, metric.WithInstrumentationVersion(sssftp.Version))
	var err error
	if o.connections, err = meter.Int64UpDownCounter("sssftp.connections",
		metric.WithDescription("Connections that are open, those that have not logged in yet included."),
		metric.WithUnit("{connection}")); err != nil {
		return nil, err
	}
	if o.logins, err = meter.Int64Counter("sssftp.logins",
		metric.WithDescription("Outcomes of authentication: a failure for each wrong password and once for a connection that ends without a login after it offered a public key, a success once per login."),
		metric.WithUnit("{login}")); err != nil {
		return nil, err
	}
	if o.operations, err = meter.Int64Counter("sssftp.operations",
		metric.WithDescription("SFTP operations that have ended."),
		metric.WithUnit("{operation}")); err != nil {
		return nil, err
	}
	if o.activeOperations, err = meter.Int64UpDownCounter("sssftp.operations.active",
		metric.WithDescription("SFTP operations in progress. A read, a write or a listing is in progress from the open to the close of its file or directory."),
		metric.WithUnit("{operation}")); err != nil {
		return nil, err
	}
	if o.duration, err = meter.Float64Histogram("sssftp.operation.duration",
		metric.WithDescription("Duration of SFTP operations. For a read, a write or a listing, from the open to the close of its file or directory."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300, 900, 3600)); err != nil {
		return nil, err
	}
	if o.bytes, err = meter.Int64Counter("sssftp.transfer.bytes",
		metric.WithDescription("Bytes read from or written to files, counted when the file is closed."),
		metric.WithUnit("By")); err != nil {
		return nil, err
	}
	if o.readStreams, err = meter.Int64Counter("sssftp.read.streams",
		metric.WithDescription("Streams that reads of files took from the storage service (GetObject calls), counted when the file is closed. A file read from start to end takes one."),
		metric.WithUnit("{stream}")); err != nil {
		return nil, err
	}
	if o.throttled, err = meter.Float64Counter("sssftp.transfer.throttled",
		metric.WithDescription("Time that limits on the rate of transfers held reads and writes of files up, counted when the file is closed."),
		metric.WithUnit("s")); err != nil {
		return nil, err
	}
	return o, nil
}

// ConfigureS3 makes the S3 calls of a Server spans, children of the SFTP
// operation they are made for. Set it as Server.ConfigureS3.
func (o *Observer) ConfigureS3(opts *s3.Options) {
	opts.TracerProvider = smithyoteltracing.Adapt(o.tracerProvider)
}

// ConnectionOpened implements sssftp.Observer.
func (o *Observer) ConnectionOpened(ctx context.Context) func() {
	o.connections.Add(ctx, 1)
	return func() {
		// the context of the connection is done by now
		o.connections.Add(context.WithoutCancel(ctx), -1)
	}
}

// Login implements sssftp.Observer.
func (o *Observer) Login(ctx context.Context, method string, success bool) {
	outcome := "failure"
	if success {
		outcome = "success"
	}
	o.logins.Add(context.WithoutCancel(ctx), 1, metric.WithAttributes(keyMethod.String(method), keyOutcome.String(outcome)))
}

// OperationStarted implements sssftp.Observer.
func (o *Observer) OperationStarted(ctx context.Context, op *sssftp.Operation) (context.Context, func(sssftp.OperationResult)) {
	start := time.Now()
	attrs := []attribute.KeyValue{keyOperation.String(op.Name), keyUser.String(op.User), keyPath.String(op.Path)}
	if op.Tenant != "" {
		attrs = append(attrs, keyTenant.String(op.Tenant))
	}
	if op.Target != "" {
		attrs = append(attrs, keyTarget.String(op.Target))
	}
	ctx, span := o.tracer.Start(ctx, "sftp."+op.Name,
		trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
	active := metric.WithAttributes(keyOperation.String(op.Name))
	o.activeOperations.Add(ctx, 1, active)

	return ctx, func(res sssftp.OperationResult) {
		// The operation's context may be done: a connection that was cut
		// off ends its operations afterwards.
		ctx := context.WithoutCancel(ctx)
		outcome := Outcome(res.Err)
		o.activeOperations.Add(ctx, -1, active)
		set := metric.WithAttributes(keyOperation.String(op.Name), keyOutcome.String(outcome))
		o.operations.Add(ctx, 1, set)
		o.duration.Record(ctx, time.Since(start).Seconds(), set)
		switch op.Name {
		case sssftp.OpRead:
			o.bytes.Add(ctx, res.Bytes, metric.WithAttributes(keyDirection.String("read")))
			o.readStreams.Add(ctx, int64(res.Streams))
			o.throttled.Add(ctx, res.Throttled.Seconds(), metric.WithAttributes(keyDirection.String("read")))
			span.SetAttributes(keyBytes.Int64(res.Bytes), keyStreams.Int(res.Streams))
		case sssftp.OpWrite:
			o.bytes.Add(ctx, res.Bytes, metric.WithAttributes(keyDirection.String("write")))
			o.throttled.Add(ctx, res.Throttled.Seconds(), metric.WithAttributes(keyDirection.String("write")))
			span.SetAttributes(keyBytes.Int64(res.Bytes))
		}
		if res.Throttled > 0 {
			span.SetAttributes(keyThrottled.Float64(res.Throttled.Seconds()))
		}
		span.SetAttributes(keyOutcome.String(outcome))
		// A path that does not exist is an answer, not a fault of the
		// server: clients ask before they create. The span is an error
		// only for what the server could not do.
		if outcome != OutcomeOK && outcome != OutcomeNotFound {
			span.RecordError(res.Err)
			span.SetStatus(codes.Error, outcome)
		}
		span.End()
	}
}

// Outcomes of an operation, the values of the sssftp.outcome attribute.
const (
	OutcomeOK               = "ok"
	OutcomeNotFound         = "not_found"
	OutcomePermissionDenied = "permission_denied"
	OutcomeUnsupported      = "unsupported"
	OutcomeConnectionLost   = "connection_lost"
	OutcomeLimitExceeded    = "limit_exceeded"
	OutcomeError            = "error"
)

// Outcome names how an operation ended, from the error the client was
// answered with.
func Outcome(err error) string {
	switch {
	// Only a bare EOF is the end of a file. Wrapped in a failure it is a
	// transfer that ended early, such as a body cut short.
	case err == nil, err == io.EOF:
		return OutcomeOK
	// before the status it is refused with, which is a plain failure
	case errors.Is(err, sssftp.ErrLimitExceeded):
		return OutcomeLimitExceeded
	case errors.Is(err, sftp.ErrSSHFxNoSuchFile), errors.Is(err, os.ErrNotExist):
		return OutcomeNotFound
	case errors.Is(err, sftp.ErrSSHFxPermissionDenied), errors.Is(err, os.ErrPermission):
		return OutcomePermissionDenied
	case errors.Is(err, sftp.ErrSSHFxOpUnsupported):
		return OutcomeUnsupported
	case errors.Is(err, sftp.ErrSSHFxConnectionLost), errors.Is(err, context.Canceled):
		return OutcomeConnectionLost
	}
	return OutcomeError
}
