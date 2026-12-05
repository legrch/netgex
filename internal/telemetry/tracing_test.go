package telemetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/config"
)

// collector records what an OTLP trace exporter sends to it.
type collector struct {
	mu       sync.Mutex
	received bytes.Buffer
}

func (c *collector) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.Copy(&c.received, r.Body)
}

func (c *collector) saw(method string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Contains(c.received.String(), method)
}

func startTracing(t *testing.T, unified bool) (*Service, *collector) {
	t.Helper()
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)
	address := strings.TrimPrefix(endpoint.URL, "http://")

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = false
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.Tracing.Backend = "otlp"
	cfg.Telemetry.Tracing.Endpoint = address
	cfg.Telemetry.OTEL.Enabled = unified
	cfg.Telemetry.OTEL.MetricsEnabled = false
	cfg.Telemetry.OTEL.Endpoint = address

	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	s.Expect(map[string]grpc.ServiceInfo{"test.First": {Methods: []grpc.MethodInfo{
		{Name: "Early"}, {Name: "EarlyStream"}, {Name: "Late"}, {Name: "LateStream"},
	}}})
	require.NoError(t, s.PreRun(context.Background()))
	return s, c
}

func call(t *testing.T, s *Service, method string) {
	t.Helper()
	handler := func(context.Context, any) (any, error) { return nil, nil }
	_, err := s.TracingUnaryInterceptor()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: method}, handler)
	require.NoError(t, err)

	stream := func(any, grpc.ServerStream) error { return nil }
	err = s.TracingStreamInterceptor()(nil, &wrappedServerStream{ctx: context.Background()},
		&grpc.StreamServerInfo{FullMethod: method + "Stream"}, stream)
	require.NoError(t, err)
}

// Two servers of one process each keep exporting the spans of their own calls,
// although the second one replaces the global provider and then shuts it down.
func TestService_CallSpansStayWithTheirServer(t *testing.T) {
	for name, unified := range map[string]bool{"tracing": false, "OpenTelemetry": true} {
		t.Run(name, func(t *testing.T) {
			previous := otel.GetTracerProvider()
			t.Cleanup(func() { otel.SetTracerProvider(previous) })

			first, firstCollector := startTracing(t, unified)
			second, secondCollector := startTracing(t, unified)
			// Both are published, so that the second one really takes the global
			// provider from the first and gives it back when it stops
			first.Publish(context.Background(), nil)
			second.Publish(context.Background(), nil)
			require.Same(t, second.traces, delegateOf(t), "the second server did not take the global provider")

			call(t, first, "/test.First/Early")
			require.NoError(t, second.Shutdown(context.Background()))
			isNoop, _ := isNoop()
			assert.True(t, isNoop, "the stopped second server's provider is still recording")
			call(t, first, "/test.First/Late")
			require.NoError(t, first.Shutdown(context.Background()))

			for _, method := range []string{"Early", "EarlyStream", "Late", "LateStream"} {
				assert.True(t, firstCollector.saw("/test.First/"+method), "%s did not reach its own collector", method)
			}
			assert.False(t, secondCollector.saw("/test.First/"), "calls reached the other server's collector")
		})
	}
}

// The span of a call carries the code the caller gets: a context error is
// Canceled, as on the wire, not Unknown.
func TestService_SpansRecordTheCodeOfTheWire(t *testing.T) {
	s, c := startTracing(t, false)
	fail := func(context.Context, any) (any, error) { return nil, fmt.Errorf("lookup: %w", context.Canceled) }
	failStream := func(any, grpc.ServerStream) error { return fmt.Errorf("lookup: %w", context.DeadlineExceeded) }

	_, err := s.TracingUnaryInterceptor()(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: "/test.First/Early"}, fail)
	require.Error(t, err)
	err = s.TracingStreamInterceptor()(nil, &wrappedServerStream{ctx: context.Background()},
		&grpc.StreamServerInfo{FullMethod: "/test.First/EarlyStream"}, failStream)
	require.Error(t, err)
	require.NoError(t, s.Shutdown(context.Background())) // flushes the spans

	assert.True(t, c.saw("Canceled"), "the span of the unary call does not carry the code Canceled")
	assert.True(t, c.saw("DeadlineExceeded"), "the span of the stream does not carry the code DeadlineExceeded")
}

// With OpenTelemetry traces turned off, a server has no exporter, so it must not
// record its calls with whatever provider another server made global.
func TestService_NoCallSpansWithoutAnExporter(t *testing.T) {
	cfg := config.NewConfig()
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.OTEL.Enabled = true
	cfg.Telemetry.OTEL.TracesEnabled = false
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())

	assert.Empty(t, s.GetUnaryInterceptors())
	assert.Empty(t, s.GetStreamInterceptors())
}

// A client chooses the method of a call, so a method the server does not serve
// must not name a span or fill its rpc.method attribute.
func TestService_SpansOfUnservedMethodsAreNotNamedAfterThem(t *testing.T) {
	s, c := startTracing(t, false)

	call(t, s, "/invented.Service/Secret")
	require.NoError(t, s.Shutdown(context.Background()))

	assert.False(t, c.saw("/invented.Service/Secret"), "an unserved method named a span")
	assert.True(t, c.saw("unknown"))
}

// A preparation that fails after the tracing provider has started must not leave
// the provider running: the server does not call Shutdown on a process whose
// preparation failed.
func TestService_FailedPreRunStopsWhatItStarted(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = false
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.Tracing.Backend = "otlp"
	cfg.Telemetry.Tracing.Endpoint = "127.0.0.1:1"
	cfg.Telemetry.Profiling.Enabled = true
	cfg.Telemetry.Profiling.Backend = "no-such-backend"
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())

	err := s.PreRun(context.Background())

	require.ErrorContains(t, err, "unsupported profiling backend")
	require.NotNil(t, s.tracer, "tracing had not started, so this tests nothing")
	_, span := s.traces.Tracer("test").Start(context.Background(), "after the failure")
	assert.False(t, span.IsRecording(), "the tracing provider is still running")
}

// The application can keep the provider and its own spans while the server stops
// recording a span for every call.
func TestService_CallSpansCanBeSwitchedOff(t *testing.T) {
	cfg := config.NewConfig()
	cfg.Telemetry.Tracing.Enabled = true
	cfg.CallSpansDisabled = true
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())

	assert.Empty(t, s.GetUnaryInterceptors())
	assert.Empty(t, s.GetStreamInterceptors())

	cfg.CallSpansDisabled = false
	assert.Len(t, s.GetUnaryInterceptors(), 1)
}

// A failed preparation touches nothing process-wide: it neither replaces a
// provider that is already there nor leaves its own behind.
func TestService_FailedPreRunLeavesTheGlobalProvidersAlone(t *testing.T) {
	for name, tune := range failingSetups {
		t.Run(name, func(t *testing.T) {
			tracer, meter, propagators := tracenoop.NewTracerProvider(), metricnoop.NewMeterProvider(), propagation.Baggage{}
			otel.SetTracerProvider(tracer)
			otel.SetMeterProvider(meter)
			otel.SetTextMapPropagator(propagators)

			s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), failingConfig(tune), prometheus.NewRegistry())
			require.ErrorContains(t, s.PreRun(context.Background()), "unsupported profiling backend")

			assert.Equal(t, tracer, otel.GetTracerProvider(), "the tracer provider was replaced")
			assert.Equal(t, meter, otel.GetMeterProvider(), "the meter provider was replaced")
			assert.Equal(t, propagators, otel.GetTextMapPropagator(), "the propagators were replaced")
		})
	}
}

// A prepared service has not touched the process-wide providers: they are made
// the process-wide ones by Publish, which the server calls once every one of its
// processes has been prepared.
func TestService_PublishMakesTheProvidersGlobal(t *testing.T) {
	tracer := tracenoop.NewTracerProvider()
	otel.SetTracerProvider(tracer)
	otel.SetMeterProvider(metricnoop.NewMeterProvider())
	t.Cleanup(func() { otel.SetTracerProvider(tracer) })

	s, _ := startTracing(t, true)
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	assert.Equal(t, tracer, otel.GetTracerProvider(), "PreRun replaced the tracer provider")

	s.Publish(context.Background(), nil)
	assert.NotEqual(t, tracer, otel.GetTracerProvider(), "Publish did not replace it")
}

// onMessage is a log handler that runs a function when a message is logged.
type onMessage struct {
	slog.Handler
	message string
	run     func()
}

func (h onMessage) Handle(ctx context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler takes the record by value
	if record.Message == h.message {
		h.run()
	}
	return h.Handler.Handle(ctx, record)
}

// A server that fails to start after another has installed its providers does
// not undo them: the other server's providers are installed while this one is
// still starting, as when two servers start in one process.
func TestService_FailedPreRunDoesNotOverwriteAHealthyServer(t *testing.T) {
	healthy := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = healthy.Shutdown(context.Background()) })

	logger := slog.New(onMessage{
		Handler: slog.NewTextHandler(io.Discard, nil),
		message: "tracing initialized successfully",
		run:     func() { otel.SetTracerProvider(healthy) },
	})
	s := NewService(logger, failingConfig(failingSetups["legacy tracing"]), prometheus.NewRegistry())

	require.Error(t, s.PreRun(context.Background()))

	assert.Same(t, healthy, otel.GetTracerProvider())
}

var failingSetups = map[string]func(*config.Config){
	"legacy tracing": func(cfg *config.Config) {
		cfg.Telemetry.Tracing.Enabled = true
		cfg.Telemetry.Tracing.Backend = "otlp"
		cfg.Telemetry.Tracing.Endpoint = "127.0.0.1:1"
	},
	"legacy metrics": func(cfg *config.Config) {
		cfg.Telemetry.Metrics.Enabled = true
		cfg.Telemetry.Metrics.Backend = "otlp"
		cfg.Telemetry.Metrics.Endpoint = "127.0.0.1:1"
	},
	"unified": func(cfg *config.Config) {
		cfg.Telemetry.OTEL.Enabled = true
		cfg.Telemetry.OTEL.TracesEnabled = true
		cfg.Telemetry.OTEL.MetricsEnabled = true
		cfg.Telemetry.OTEL.Endpoint = "127.0.0.1:1"
	},
}

// failingConfig is a configuration whose last step, profiling, fails.
func failingConfig(tune func(*config.Config)) *config.Config {
	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = false
	cfg.Telemetry.Profiling.Enabled = true
	cfg.Telemetry.Profiling.Backend = "no-such-backend"
	tune(cfg)
	return cfg
}

const bindingChild = "NETGEX_TELEMETRY_BINDING_CHILD"

// The SDK binds the default providers to the first provider ever set, once. A
// tracer taken before a failed setup must stay free to follow the one that is
// set later, not be bound to the failed one. The binding happens once per
// process, so this runs in a process of its own.
func TestService_FailedPreRunDoesNotBindTheDefaultProviders(t *testing.T) {
	if os.Getenv(bindingChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestService_FailedPreRunDoesNotBindTheDefaultProviders$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), bindingChild+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "--- PASS: TestService_FailedPreRunDoesNotBindTheDefaultProviders ", "the child did not run the test")
		return
	}

	early := otel.Tracer("early") // from the default provider, before anything is set

	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)),
		failingConfig(failingSetups["legacy tracing"]), prometheus.NewRegistry())
	require.Error(t, s.PreRun(context.Background()))

	recorder := tracetest.NewSpanRecorder()
	later := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(later)

	_, span := early.Start(context.Background(), "after the failure")
	span.End()
	assert.Len(t, recorder.Ended(), 1, "a tracer taken earlier is bound to the provider of the failed setup")
}

type failingStop struct{ err error }

func (f failingStop) Shutdown(context.Context) error { return f.err }

// Several failures to stop are all there to be found, one is returned as it is.
func TestService_ShutdownKeepsTheIdentityOfItsErrors(t *testing.T) {
	traceErr, meterErr := errors.New("trace flush failed"), errors.New("meter flush failed")
	newService := func() *Service {
		return NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), config.NewConfig(), prometheus.NewRegistry())
	}

	both := newService()
	both.tracer, both.meter = failingStop{traceErr}, failingStop{meterErr}
	err := both.Shutdown(context.Background())
	require.ErrorIs(t, err, traceErr)
	require.ErrorIs(t, err, meterErr)

	one := newService()
	one.tracer = failingStop{traceErr}
	err = one.Shutdown(context.Background())
	require.ErrorIs(t, err, traceErr)
	_, joined := err.(interface{ Unwrap() []error })
	assert.False(t, joined, "a single error was wrapped in a join")

	require.NoError(t, newService().Shutdown(context.Background()))
}

// With the global logging backend the service's logger becomes slog's default
// in Publish, with the providers, and not before: a start that fails after
// PreRun leaves the default logger of the program as it was.
func TestService_GlobalLoggerIsPublishedNotPrepared(t *testing.T) {
	previous, writer, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(writer) // SetDefault redirects the log package, and so undoing it does not
		log.SetFlags(flags)
	})

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = true
	cfg.Telemetry.Logging.Backend = backendGlobal
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	require.NoError(t, s.PreRun(context.Background()))
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	assert.Same(t, previous, slog.Default(), "PreRun replaced the default logger")

	s.Publish(context.Background(), nil)
	assert.NotSame(t, previous, slog.Default(), "Publish did not replace it")
}

// batchWorkers counts the goroutines of the SDK's batch span processors.
func batchWorkers() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	count := 0
	for _, stack := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(stack, "trace.NewBatchSpanProcessor") {
			count++
		}
	}
	return count
}

// The SDK's providers give up before they stop their workers when the context
// they are given has ended: the worker then runs for good. A shutdown with an
// expired context stops it all the same.
func TestService_ShutdownWithAnExpiredContextStopsTheWorkers(t *testing.T) {
	before := batchWorkers()
	s, _ := startTracing(t, false)
	require.Greater(t, batchWorkers(), before, "the test does not see the worker of the provider")

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.Shutdown(expired)

	require.Eventually(t, func() bool { return batchWorkers() == before }, 5*time.Second, 20*time.Millisecond,
		"the worker of the provider is still running")
}

// A failed start rolls back what it had started, and does not leak a worker each
// time, even when the close timeout is so short that its context has ended.
func TestService_FailedPreRunStopsItsWorkersWhateverTheCloseTimeout(t *testing.T) {
	before := batchWorkers()
	for range 3 {
		cfg := failingConfig(failingSetups["legacy tracing"])
		cfg.CloseTimeout = time.Nanosecond
		s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
		require.Error(t, s.PreRun(context.Background()))
	}

	require.Eventually(t, func() bool { return batchWorkers() == before }, 5*time.Second, 20*time.Millisecond,
		"failed starts leaked the worker of their providers")
}
