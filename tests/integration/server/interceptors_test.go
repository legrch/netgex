package server_test

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

// Interceptors added by separate calls all run, in call order.
func TestServer_AdditionalInterceptorsRunInOrder(t *testing.T) {
	order := make(chan string, 2)
	record := func(name string) grpc.UnaryServerInterceptor {
		return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			order <- name
			return next(ctx, req)
		}
	}
	r := start(t,
		server.WithServices(calls{func() error { return status.Error(codes.NotFound, "done") }}),
		server.WithAdditionalGRPCUnaryInterceptors(record("first")),
		server.WithAdditionalGRPCUnaryInterceptors(record("second")),
	)

	assert.Equal(t, codes.NotFound, status.Code(callUnary(t, dial(t, r.grpcAddress))))
	assert.Equal(t, "first", testkit.Receive(t, order))
	assert.Equal(t, "second", testkit.Receive(t, order))
	require.NoError(t, r.stop(t))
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
	r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(true), server.WithMetricsBackend("prometheus", ""),
		server.WithGRPCServerOptions(grpc.UnaryInterceptor(remap)),
		server.WithServices(calls{func() error { return status.Error(codes.NotFound, "original") }}))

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

	r := start(t, server.WithTelemetry(), server.WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		server.WithMetricsBackend("prometheus", ""),
		server.WithGRPCServerOptions(grpc.ChainUnaryInterceptor(giveUp)),
		server.WithServices(calls{func() error { time.Sleep(300 * time.Millisecond); return nil }}))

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

	r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(true), server.WithPanicHandler(p.handle),
		server.WithTelemetry(), server.WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true),
		server.WithMetricsBackend("prometheus", ""),
		server.WithGRPCServerOptions(grpc.ChainUnaryInterceptor(panicking)),
		server.WithServices(calls{func() error { return nil }}))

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

func TestServer_DeadlineBeforeApplicationInterceptors(t *testing.T) {
	const budget = time.Minute
	for _, tc := range []struct {
		name   string
		option []server.Option
	}{
		{name: "with policy", option: []server.Option{server.WithDeadlines(server.DeadlinePolicy{
			Unary:   budget,
			Methods: map[string]time.Duration{streamMethod: budget},
		})}},
		{name: "without policy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deadlines := make(chan time.Time, 4)
			unary := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				deadline, _ := ctx.Deadline()
				deadlines <- deadline
				return handler(ctx, req)
			}
			stream := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
				deadline, _ := ss.Context().Deadline()
				deadlines <- deadline
				return handler(srv, ss)
			}
			r := start(t, append([]server.Option{
				server.WithServices(calls{func() error { return nil }}),
				server.WithGRPCUnaryInterceptors(unary), server.WithGRPCStreamInterceptors(stream),
				server.WithGRPCServerOptions(grpc.ChainUnaryInterceptor(unary), grpc.ChainStreamInterceptor(stream)),
			}, tc.option...)...)
			conn := dial(t, r.grpcAddress)

			// Bound the test without advertising a client deadline to the server.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			const testTimeout = 5 * time.Second
			timer := time.AfterFunc(testTimeout, cancel)
			defer timer.Stop()
			started := time.Now()
			require.NoError(t, conn.Invoke(ctx, unaryMethod, new(emptypb.Empty), new(emptypb.Empty)))
			for range 2 {
				deadline := testkit.Receive(t, deadlines)
				if len(tc.option) > 0 {
					assert.WithinRange(t, deadline, started.Add(budget), time.Now().Add(budget))
				} else {
					assert.True(t, deadline.IsZero())
				}
			}

			ss, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
			require.NoError(t, err)
			require.NoError(t, ss.CloseSend())
			require.ErrorIs(t, ss.RecvMsg(new(emptypb.Empty)), io.EOF)
			for range 2 {
				deadline := testkit.Receive(t, deadlines)
				assert.True(t, deadline.IsZero(), "streaming calls get no deadline from the unary policy")
			}
			require.NoError(t, r.stop(t))
		})
	}
}

func TestServer_ErrorMapperWrapsApplicationInterceptors(t *testing.T) {
	rejected := errx.Define(errx.Forbidden, "example.api", "rejected", "access rejected")
	unary := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		return nil, rejected
	}
	stream := func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error {
		return rejected
	}
	for name, opts := range map[string][]server.Option{
		"netgex interceptor options": {server.WithGRPCUnaryInterceptors(unary), server.WithGRPCStreamInterceptors(stream)},
		"gRPC chain options":         {server.WithGRPCServerOptions(grpc.ChainUnaryInterceptor(unary), grpc.ChainStreamInterceptor(stream))},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, append(opts,
				server.WithServices(calls{func() error { return nil }}),
				server.WithErrorMapper(server.ErrorMapperConfig{}),
			)...)
			t.Cleanup(func() { assert.NoError(t, r.stop(t)) })
			conn := dial(t, r.grpcAddress)
			assert.Equal(t, codes.PermissionDenied, status.Code(callUnary(t, conn)))
			assert.Equal(t, codes.PermissionDenied, status.Code(callStream(t, conn)))
		})
	}
}
