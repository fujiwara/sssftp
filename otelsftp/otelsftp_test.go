package otelsftp_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/fujiwara/sssftp"
	"github.com/fujiwara/sssftp/otelsftp"
	"github.com/pkg/sftp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"golang.org/x/crypto/ssh"
)

// telemetry is an Observer with what it has recorded.
type telemetry struct {
	observer *otelsftp.Observer
	spans    *tracetest.SpanRecorder
	reader   *sdkmetric.ManualReader
}

func newTelemetry(t *testing.T) *telemetry {
	t.Helper()
	tel := &telemetry{spans: tracetest.NewSpanRecorder(), reader: sdkmetric.NewManualReader()}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(tel.spans))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(tel.reader))
	t.Cleanup(func() {
		tp.Shutdown(context.Background())
		mp.Shutdown(context.Background())
	})
	obs, err := otelsftp.NewObserver(otelsftp.WithTracerProvider(tp), otelsftp.WithMeterProvider(mp))
	if err != nil {
		t.Fatal(err)
	}
	tel.observer = obs
	return tel
}

// sum returns the value of the sum metric name for the data point whose
// attributes include want, or 0 if there is none.
func (tel *telemetry) sum(t *testing.T, name string, want ...attribute.KeyValue) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := tel.reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			data, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("metric %s is %T, want a sum of int64", name, m.Data)
			}
			var total int64
			for _, dp := range data.DataPoints {
				if hasAttributes(dp.Attributes, want) {
					total += dp.Value
				}
			}
			return total
		}
	}
	return 0
}

// sumFloat is sum for a counter of float64.
func (tel *telemetry) sumFloat(t *testing.T, name string, want ...attribute.KeyValue) float64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := tel.reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	var total float64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			data, ok := m.Data.(metricdata.Sum[float64])
			if !ok {
				t.Fatalf("metric %s is %T, want a sum of float64", name, m.Data)
			}
			for _, dp := range data.DataPoints {
				if hasAttributes(dp.Attributes, want) {
					total += dp.Value
				}
			}
		}
	}
	return total
}

// count returns the number of measurements of the histogram name whose
// attributes include want.
func (tel *telemetry) count(t *testing.T, name string, want ...attribute.KeyValue) uint64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := tel.reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	var total uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			data, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("metric %s is %T, want a histogram of float64", name, m.Data)
			}
			for _, dp := range data.DataPoints {
				if hasAttributes(dp.Attributes, want) {
					total += dp.Count
				}
			}
		}
	}
	return total
}

func hasAttributes(set attribute.Set, want []attribute.KeyValue) bool {
	for _, kv := range want {
		if v, ok := set.Value(kv.Key); !ok || v != kv.Value {
			return false
		}
	}
	return true
}

func op(name string) attribute.KeyValue      { return attribute.String("sssftp.operation", name) }
func outcome(name string) attribute.KeyValue { return attribute.String("sssftp.outcome", name) }

func TestOutcome(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, otelsftp.OutcomeOK},
		{io.EOF, otelsftp.OutcomeOK},
		{fmt.Errorf("%w: %w", sftp.ErrSSHFxFailure, io.EOF), otelsftp.OutcomeError},
		{fmt.Errorf("%w: %w", sftp.ErrSSHFxFailure, io.ErrUnexpectedEOF), otelsftp.OutcomeError},
		{sftp.ErrSSHFxNoSuchFile, otelsftp.OutcomeNotFound},
		{fmt.Errorf("wrapped: %w", sftp.ErrSSHFxNoSuchFile), otelsftp.OutcomeNotFound},
		{sftp.ErrSSHFxPermissionDenied, otelsftp.OutcomePermissionDenied},
		{fmt.Errorf("append is not supported: %w", sftp.ErrSSHFxOpUnsupported), otelsftp.OutcomeUnsupported},
		{errors.Join(sftp.ErrSSHFxConnectionLost, errors.New("eof")), otelsftp.OutcomeConnectionLost},
		{sftp.ErrSSHFxFailure, otelsftp.OutcomeError},
		{fmt.Errorf("too many: %w", errors.Join(sftp.ErrSSHFxFailure, sssftp.ErrLimitExceeded)), otelsftp.OutcomeLimitExceeded},
		{errors.New("anything else"), otelsftp.OutcomeError},
	} {
		if got := otelsftp.Outcome(tc.err); got != tc.want {
			t.Errorf("Outcome(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestObserverConnectionsAndLogins(t *testing.T) {
	tel := newTelemetry(t)
	ctx := t.Context()

	closeFirst := tel.observer.ConnectionOpened(ctx)
	closeSecond := tel.observer.ConnectionOpened(ctx)
	if got := tel.sum(t, "sssftp.connections"); got != 2 {
		t.Errorf("sssftp.connections = %d with two open, want 2", got)
	}
	closeFirst()
	closeSecond()
	if got := tel.sum(t, "sssftp.connections"); got != 0 {
		t.Errorf("sssftp.connections = %d with none open, want 0", got)
	}

	tel.observer.Login(ctx, "password", false)
	tel.observer.Login(ctx, "password", false)
	tel.observer.Login(ctx, "password", true)
	tel.observer.Login(ctx, "publickey", true)
	method := func(m string) attribute.KeyValue { return attribute.String("sssftp.auth.method", m) }
	for _, tc := range []struct {
		method, outcome string
		want            int64
	}{
		{"password", "failure", 2}, {"password", "success", 1}, {"publickey", "success", 1}, {"publickey", "failure", 0},
	} {
		if got := tel.sum(t, "sssftp.logins", method(tc.method), outcome(tc.outcome)); got != tc.want {
			t.Errorf("sssftp.logins{%s,%s} = %d, want %d", tc.method, tc.outcome, got, tc.want)
		}
	}
}

func TestObserverOperations(t *testing.T) {
	tel := newTelemetry(t)
	ctx := t.Context()

	// A write in progress, then ended with its bytes.
	_, endWrite := tel.observer.OperationStarted(ctx, &sssftp.Operation{Name: sssftp.OpWrite, User: "alice", Path: "/bucket/file"})
	if got := tel.sum(t, "sssftp.operations.active", op("write")); got != 1 {
		t.Errorf("sssftp.operations.active{write} = %d during a write, want 1", got)
	}
	endWrite(sssftp.OperationResult{Bytes: 1234, Throttled: 1500 * time.Millisecond})
	if got := tel.sum(t, "sssftp.operations.active", op("write")); got != 0 {
		t.Errorf("sssftp.operations.active{write} = %d after the write, want 0", got)
	}
	if got := tel.sum(t, "sssftp.operations", op("write"), outcome("ok")); got != 1 {
		t.Errorf("sssftp.operations{write,ok} = %d, want 1", got)
	}
	if got := tel.sum(t, "sssftp.transfer.bytes", attribute.String("sssftp.direction", "write")); got != 1234 {
		t.Errorf("sssftp.transfer.bytes{write} = %d, want 1234", got)
	}
	if got := tel.sumFloat(t, "sssftp.operation.throttled", op("write")); got != 1.5 {
		t.Errorf("sssftp.operation.throttled{write} = %v, want 1.5", got)
	}
	if got := tel.sumFloat(t, "sssftp.operation.throttled", op("read")); got != 0 {
		t.Errorf("sssftp.operation.throttled{read} = %v, want 0", got)
	}
	if got := tel.count(t, "sssftp.operation.duration", op("write"), outcome("ok")); got != 1 {
		t.Errorf("sssftp.operation.duration{write,ok} has %d measurements, want 1", got)
	}

	// A stat of a path that does not exist, and a rename that fails.
	_, endStat := tel.observer.OperationStarted(ctx, &sssftp.Operation{Name: sssftp.OpStat, User: "alice", Path: "/bucket/missing"})
	endStat(sssftp.OperationResult{Err: sftp.ErrSSHFxNoSuchFile, Throttled: 250 * time.Millisecond})
	if got := tel.sumFloat(t, "sssftp.operation.throttled", op("stat")); got != 0.25 {
		t.Errorf("sssftp.operation.throttled{stat} = %v, want 0.25", got)
	}
	_, endRename := tel.observer.OperationStarted(ctx, &sssftp.Operation{Name: sssftp.OpRename, User: "alice", Path: "/bucket/a", Target: "/bucket/b"})
	endRename(sssftp.OperationResult{Err: fmt.Errorf("InternalError: %w", sftp.ErrSSHFxFailure)})
	if got := tel.sum(t, "sssftp.operations", op("stat"), outcome("not_found")); got != 1 {
		t.Errorf("sssftp.operations{stat,not_found} = %d, want 1", got)
	}
	if got := tel.sum(t, "sssftp.operations", op("rename"), outcome("error")); got != 1 {
		t.Errorf("sssftp.operations{rename,error} = %d, want 1", got)
	}
	// Nothing but reads and writes counts bytes.
	if got := tel.sum(t, "sssftp.transfer.bytes"); got != 1234 {
		t.Errorf("sssftp.transfer.bytes = %d in total, want 1234", got)
	}

	// An operation that ends with a bare EOF has succeeded.
	_, endRead := tel.observer.OperationStarted(ctx, &sssftp.Operation{Name: sssftp.OpRead, User: "alice", Path: "/bucket/file"})
	endRead(sssftp.OperationResult{Err: io.EOF, Bytes: 10, Streams: 3})
	if got := tel.sum(t, "sssftp.operations", op("read"), outcome("ok")); got != 1 {
		t.Errorf("sssftp.operations{read,ok} = %d, want 1", got)
	}
	if got := tel.sum(t, "sssftp.read.streams"); got != 3 {
		t.Errorf("sssftp.read.streams = %d, want 3", got)
	}

	spans := tel.spans.Ended()
	if len(spans) != 4 {
		t.Fatalf("%d spans ended, want 4", len(spans))
	}
	write, stat, rename, read := spans[0], spans[1], spans[2], spans[3]
	if read.Status().Code == codes.Error || len(read.Events()) != 0 {
		t.Error("the span of an operation that ended with a bare EOF is an error")
	}
	if !hasAttributes(attribute.NewSet(read.Attributes()...), []attribute.KeyValue{attribute.Int("sssftp.streams", 3)}) {
		t.Error("the read span lacks its streams")
	}
	if write.Name() != "sftp.write" || stat.Name() != "sftp.stat" || rename.Name() != "sftp.rename" {
		t.Errorf("span names: %s, %s, %s", write.Name(), stat.Name(), rename.Name())
	}
	attrs := attribute.NewSet(write.Attributes()...)
	for _, want := range []attribute.KeyValue{
		attribute.String("sssftp.user", "alice"),
		attribute.String("sssftp.path", "/bucket/file"),
		attribute.Int64("sssftp.bytes", 1234),
		outcome("ok"),
	} {
		if !hasAttributes(attrs, []attribute.KeyValue{want}) {
			t.Errorf("the write span lacks %s=%s", want.Key, want.Value.String())
		}
	}
	if !hasAttributes(attribute.NewSet(rename.Attributes()...), []attribute.KeyValue{attribute.String("sssftp.target", "/bucket/b")}) {
		t.Error("the rename span lacks its target")
	}
	// A path that does not exist is an answer, not an error of the server.
	if stat.Status().Code == codes.Error {
		t.Error("the span of a stat of a missing path is an error")
	}
	if rename.Status().Code != codes.Error {
		t.Error("the span of a failed rename is not an error")
	}
}

// TestServer runs a Server with the Observer against an S3-compatible
// server, as the integration tests of the sssftp package do. It is skipped
// unless SSSFTP_TEST_S3_ENDPOINT is set.
func TestServer(t *testing.T) {
	endpoint := os.Getenv("SSSFTP_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("SSSFTP_TEST_S3_ENDPOINT is not set")
	}
	accessKey, secretKey := os.Getenv("SSSFTP_TEST_S3_ACCESS_KEY"), os.Getenv("SSSFTP_TEST_S3_SECRET_KEY")
	ctx := t.Context()
	tel := newTelemetry(t)

	client := s3.New(s3.Options{
		Region:                     "us-east-1",
		BaseEndpoint:               &endpoint,
		UsePathStyle:               true,
		Credentials:                credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	bucket := fmt.Sprintf("sssftp-otel-test-%d", time.Now().UnixNano())
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatalf("failed to create the test bucket: %v", err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		client.DeleteObject(bg, &s3.DeleteObjectInput{Bucket: &bucket, Key: new("file.bin")})
		client.DeleteBucket(bg, &s3.DeleteBucketInput{Bucket: &bucket})
	})

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	srv := &sssftp.Server{
		HostKeys:              []ssh.Signer{hostKey},
		PasswordAuthenticator: &sssftp.AccessKeyAuthenticator{Endpoint: endpoint, Region: "us-east-1", UsePathStyle: true},
		Observer:              tel.observer,
		ConfigureS3:           tel.observer.ConfigureS3,
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(serveCtx, l) }()
	stopped := false
	stopServer := func() {
		if stopped {
			return
		}
		stopped = true
		stop()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	}
	t.Cleanup(stopServer)

	dial := func(password string) (*ssh.Client, error) {
		return ssh.Dial("tcp", l.Addr().String(), &ssh.ClientConfig{
			User:            accessKey,
			Auth:            []ssh.AuthMethod{ssh.Password(password)},
			HostKeyCallback: ssh.FixedHostKey(hostKey.PublicKey()),
			Timeout:         10 * time.Second,
		})
	}
	if conn, err := dial(secretKey + "x"); err == nil {
		conn.Close()
		t.Fatal("login with a wrong secret key succeeded")
	}
	conn, err := dial(secretKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := sftp.NewClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	if got := tel.sum(t, "sssftp.connections"); got != 1 {
		t.Errorf("sssftp.connections = %d with one client, want 1", got)
	}

	data := make([]byte, 100_000)
	rand.Read(data)
	path := "/" + bucket + "/file.bin"
	f, err := c.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadFrom(bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f, err = c.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if _, err := f.WriteTo(&got); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatal("data read differs from the data written")
	}
	if _, err := c.Stat("/" + bucket + "/missing"); err == nil {
		t.Fatal("stat of a missing file succeeded")
	}
	if _, err := c.ReadDir("/" + bucket); err != nil {
		t.Fatal(err)
	}
	c.Close()
	conn.Close()
	// Everything has ended once the server has stopped.
	stopServer()

	direction := func(d string) attribute.KeyValue { return attribute.String("sssftp.direction", d) }
	method := attribute.String("sssftp.auth.method", "password")
	for _, tc := range []struct {
		what string
		got  int64
		want int64
	}{
		{"sssftp.connections", tel.sum(t, "sssftp.connections"), 0},
		{"sssftp.logins{password,success}", tel.sum(t, "sssftp.logins", method, outcome("success")), 1},
		{"sssftp.logins{password,failure}", tel.sum(t, "sssftp.logins", method, outcome("failure")), 1},
		{"sssftp.operations{write,ok}", tel.sum(t, "sssftp.operations", op("write"), outcome("ok")), 1},
		{"sssftp.operations{read,ok}", tel.sum(t, "sssftp.operations", op("read"), outcome("ok")), 1},
		{"sssftp.operations{list,ok}", tel.sum(t, "sssftp.operations", op("list"), outcome("ok")), 1},
		{"sssftp.operations{stat,not_found}", tel.sum(t, "sssftp.operations", op("stat"), outcome("not_found")), 1},
		{"sssftp.operations.active", tel.sum(t, "sssftp.operations.active"), 0},
		{"sssftp.transfer.bytes{write}", tel.sum(t, "sssftp.transfer.bytes", direction("write")), int64(len(data))},
		{"sssftp.transfer.bytes{read}", tel.sum(t, "sssftp.transfer.bytes", direction("read")), int64(len(data))},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.what, tc.got, tc.want)
		}
	}

	// The S3 calls of an operation are children of its span.
	spans := tel.spans.Ended()
	children := func(parentName string) []string {
		var parent sdktrace.ReadOnlySpan
		for _, s := range spans {
			if s.Name() == parentName {
				parent = s
			}
		}
		if parent == nil {
			t.Fatalf("no span %s", parentName)
		}
		var names []string
		for _, s := range spans {
			if s.Parent().SpanID() == parent.SpanContext().SpanID() && s.SpanContext().TraceID() == parent.SpanContext().TraceID() {
				names = append(names, s.Name())
			}
		}
		return names
	}
	if got := children("sftp.write"); !slices.Contains(got, "S3.PutObject") {
		t.Errorf("children of the write span: %v, want S3.PutObject among them", got)
	}
	if got := children("sftp.read"); !slices.Contains(got, "S3.GetObject") {
		t.Errorf("children of the read span: %v, want S3.GetObject among them", got)
	}
	if got := children("sftp.list"); !slices.Contains(got, "S3.ListObjectsV2") {
		t.Errorf("children of the list span: %v, want S3.ListObjectsV2 among them", got)
	}
}
