package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// lifecycle is a process that notes what the server did with it.
type lifecycle struct{ prepared, started, stopped atomic.Bool }

func (l *lifecycle) PreRun(context.Context) error { l.prepared.Store(true); return nil }
func (l *lifecycle) Shutdown(context.Context) error {
	l.stopped.Store(true)
	return nil
}

func (l *lifecycle) Run(ctx context.Context) error {
	l.started.Store(true)
	<-ctx.Done()
	return nil
}

// A caller that gave up while the processes were being prepared gets them rolled
// back, and no process is started.
func TestServer_ContextCanceledBeforeTheStartStartsNoProcess(t *testing.T) {
	worker := new(lifecycle)
	srv := newRunServer(t, worker)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.NoError(t, srv.Run(ctx))

	assert.True(t, worker.prepared.Load(), "the process was not prepared, which this test needs")
	assert.False(t, worker.started.Load(), "a process was started for a server that was given up")
	assert.True(t, worker.stopped.Load(), "the prepared process was not rolled back")
}

// instrumentedWorker takes a tracer and an instrument from the OpenTelemetry globals
// when it starts, as a worker of the application does, and uses them at once.
type instrumentedWorker struct{ started chan struct{} }

func (instrumentedWorker) PreRun(context.Context) error   { return nil }
func (instrumentedWorker) Shutdown(context.Context) error { return nil }
func (w instrumentedWorker) Run(ctx context.Context) error {
	tracer := otel.Tracer("worker")
	counter, err := otel.Meter("worker").Int64Counter("netgex_worker_probe_total")
	if err != nil {
		return err
	}
	// Recorded before the test is told, and the server is stopped after that: what
	// reaches the collector does not depend on how the stop is scheduled against
	// the worker
	_, span := tracer.Start(context.Background(), "worker-span")
	span.End()
	counter.Add(context.Background(), 1)
	close(w.started)
	<-ctx.Done()
	return nil
}

// The providers are the process-wide ones before a process runs: what a worker takes
// from the globals as it starts belongs to this server, and reaches its collector.
func TestServer_WorkersStartWithThisServersProviders(t *testing.T) {
	restoreGlobals(t)
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	worker := instrumentedWorker{make(chan struct{})}
	r := start(t, WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true), WithProcesses(worker))
	receive(t, worker.started)
	require.NoError(t, r.stop(t)) // flushes the spans and the metrics

	assert.True(t, c.saw("worker-span"), "the tracer the worker took at its start does not reach this server")
	assert.True(t, c.saw("netgex_worker_probe_total"), "the instrument the worker took at its start does not reach this server")
}

// DOCUMENTATION of what is accepted, not a wish: an interceptor passed as the single
// grpc.UnaryInterceptor server option stands outside the whole chain, and can change
// the status on the wire after request logging and telemetry have reported the one
// netgex answered. An interceptor that remaps statuses belongs in
// WithGRPCUnaryInterceptors or grpc.ChainUnaryInterceptor.
func TestServer_DocumentedSingularInterceptorRemapsTheWireAfterTheReport(t *testing.T) {
	remap := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		if err != nil {
			return resp, status.Error(codes.PermissionDenied, "remapped")
		}
		return resp, nil
	}
	logs := &logBuffer{}
	r := start(t, WithLogger(logs.logger()), WithRequestLogging(true), WithMetricsBackend("prometheus", ""),
		WithGRPCServerOptions(grpc.UnaryInterceptor(remap)),
		WithServices(calls{func() error { return status.Error(codes.NotFound, "original") }}))

	err := callUnary(t, dial(t, r.grpcAddress))

	assert.Equal(t, codes.PermissionDenied, status.Code(err), "the wire carries what the singular interceptor returned")
	_, metrics := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, metrics, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="NotFound"} 1`,
		"the metric reports what netgex answered")
	assert.Equal(t, 1, countLines(logs.String(), `msg=rpc`, "method="+unaryMethod, "code=NotFound"))
	require.NoError(t, r.stop(t))
}

// An interceptor that runs the rest of the chain on a goroutine of its own and gives
// up at a deadline lets the layers below it finish after the call was answered: the
// span still ends, and the call is still counted. Run under the race detector.
func TestServer_LayersFinishingAfterTheCallWasAnsweredStillReport(t *testing.T) {
	giveUp := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		type result struct {
			resp any
			err  error
		}
		done := make(chan result, 1)
		go func() {
			resp, err := next(ctx, req)
			done <- result{resp, err}
		}()
		select {
		case res := <-done:
			return res.resp, res.err
		case <-time.After(50 * time.Millisecond):
			return nil, context.DeadlineExceeded
		}
	}
	restoreGlobals(t)
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	r := start(t, WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		WithMetricsBackend("prometheus", ""),
		WithGRPCServerOptions(grpc.ChainUnaryInterceptor(giveUp)),
		WithServices(calls{func() error { time.Sleep(300 * time.Millisecond); return nil }}))

	assert.Equal(t, codes.DeadlineExceeded, status.Code(callUnary(t, dial(t, r.grpcAddress))))

	require.Eventually(t, func() bool {
		_, metrics := get(t, r.metricsURL+"/metrics")
		return strings.Contains(metrics, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="success"} 1`)
	}, 5*time.Second, 20*time.Millisecond, "the call that finished late was not counted")
	require.NoError(t, r.stop(t)) // flushes the spans
	assert.True(t, c.saw(unaryMethod), "the span of the call that finished late was never ended")
}

// A panic in an interceptor passed as a server option, after the layers inside it have
// returned, is a call that ended as Internal: those layers are told so, once, and the
// panic is counted once.
func TestServer_PanicAfterTheLayersReturnedIsReportedAsInternal(t *testing.T) {
	panicking := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		_, _ = next(ctx, req)
		panic("after the call")
	}
	restoreGlobals(t)
	logs, p := &logBuffer{}, &panics{}
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)

	r := start(t, WithLogger(logs.logger()), WithRequestLogging(true), WithPanicHandler(p.handle),
		WithTelemetry(), WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		WithMetricsBackend("prometheus", ""),
		WithGRPCServerOptions(grpc.ChainUnaryInterceptor(panicking)),
		WithServices(calls{func() error { return nil }}))

	assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))

	_, metrics := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, metrics, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="Internal"} 1`)
	assert.NotContains(t, metrics, `status="success"`, "the layers were told the call succeeded")
	assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+unaryMethod+`"} 1`)
	assert.Len(t, p.got(), 1)
	assert.Equal(t, 1, countLines(logs.String(), `msg=rpc`, "method="+unaryMethod, "code=Internal"))
	require.NoError(t, r.stop(t)) // flushes the spans
	assert.True(t, c.saw("internal error"), "the span does not carry the error status")
}
