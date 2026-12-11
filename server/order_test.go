package server

import (
	"context"
	"io"
	"net/http"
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
)

func TestServer_DeadlineBeforeApplicationInterceptors(t *testing.T) {
	const budget = time.Minute
	for _, tc := range []struct {
		name   string
		option []Option
	}{
		{name: "with policy", option: []Option{WithDeadlines(DeadlinePolicy{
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
			r := start(t, append([]Option{
				WithServices(calls{func() error { return nil }}),
				WithGRPCUnaryInterceptors(unary), WithGRPCStreamInterceptors(stream),
				WithGRPCServerOptions(grpc.ChainUnaryInterceptor(unary), grpc.ChainStreamInterceptor(stream)),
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
				deadline := receive(t, deadlines)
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
				deadline := receive(t, deadlines)
				assert.True(t, deadline.IsZero(), "streaming calls get no deadline from the unary policy")
			}
			require.NoError(t, r.stop(t))
		})
	}
}

// A profile in progress holds up the pprof server's shutdown. The application's
// listeners must close without waiting for it.
func TestServer_ProfileDoesNotDelayTheApplication(t *testing.T) {
	pprofAddress := freeAddress(t)
	r := start(t, WithPprofAddress(pprofAddress), WithCloseTimeout(3*time.Second))
	require.Eventually(t, func() bool { return listening(pprofAddress) }, 2*time.Second, 20*time.Millisecond)

	go func() {
		resp, err := http.Get("http://" + pprofAddress + "/debug/pprof/profile?seconds=30") //nolint:noctx // the server ends it
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	// The profile is under way once its handler is on a goroutine of the pprof server
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + pprofAddress + "/debug/pprof/goroutine?debug=2") //nolint:noctx // the server ends it
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		dump, _ := io.ReadAll(resp.Body)
		return strings.Contains(string(dump), "pprof.Profile(")
	}, 5*time.Second, 20*time.Millisecond, "the profile did not start")
	r.cancel()

	for _, address := range []string{r.httpURL[len("http://"):], r.grpcAddress} {
		assert.Eventually(t, func() bool { return !listening(address) }, time.Second, 20*time.Millisecond,
			"listener %s is still open", address)
	}
	assert.True(t, listening(pprofAddress) || listening(r.metricsURL[len("http://"):]),
		"diagnostics stay available during the drain")
	require.Error(t, receive(t, r.done), "the unfinished profile is still reported")
}

func TestServer_ErrorMapperWrapsApplicationInterceptors(t *testing.T) {
	rejected := errx.Define(errx.Forbidden, "example.api", "rejected", "access rejected")
	unary := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		return nil, rejected
	}
	stream := func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error {
		return rejected
	}
	for name, opts := range map[string][]Option{
		"netgex interceptor options": {WithGRPCUnaryInterceptors(unary), WithGRPCStreamInterceptors(stream)},
		"gRPC chain options":         {WithGRPCServerOptions(grpc.ChainUnaryInterceptor(unary), grpc.ChainStreamInterceptor(stream))},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, append(opts, WithServices(calls{func() error { return nil }}), WithErrorMapper(ErrorMapperConfig{}))...)
			t.Cleanup(func() { assert.NoError(t, r.stop(t)) })
			conn := dial(t, r.grpcAddress)
			assert.Equal(t, codes.PermissionDenied, status.Code(callUnary(t, conn)))
			assert.Equal(t, codes.PermissionDenied, status.Code(callStream(t, conn)))
		})
	}
}
