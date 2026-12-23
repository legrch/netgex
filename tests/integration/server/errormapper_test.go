package server_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/server"
)

type gatewayErrorCalls struct{ calls }

func (gatewayErrorCalls) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	conn, err := grpc.NewClient(endpoint, opts...)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { _ = conn.Close() })

	return mux.HandlePath(http.MethodGet, "/records/error", func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		err := conn.Invoke(r.Context(), unaryMethod, new(emptypb.Empty), new(emptypb.Empty))
		if err != nil {
			_, outbound := runtime.MarshalerForRequest(mux, r)
			runtime.HTTPError(r.Context(), mux, outbound, w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func TestErrorMapper_GRPCAndGateway(t *testing.T) {
	const private = "private_marker_41"
	def := errx.Define(errx.Exhausted, "example.api", "limit_reached", "try again",
		errx.Fields("scope"), errx.Retry(2*time.Second))
	handler := calls{func() error {
		return fmt.Errorf("%s: %w", private, def.Cause(errors.New(private)).
			With("scope", "records").With(private, private))
	}}
	r := start(t, server.WithServices(gatewayErrorCalls{handler}), server.WithErrorMapper(server.ErrorMapperConfig{}))
	t.Cleanup(func() { assert.NoError(t, r.stop(t)) })

	conn := dial(t, r.grpcAddress)
	for _, err := range []error{callUnary(t, conn), callStream(t, conn)} {
		st := status.Convert(err)
		assert.NotContains(t, st.Proto().String(), private)
		assertRetryStatus(t, st)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, r.httpURL+"/records/error", http.NoBody)
	require.NoError(t, err)
	resp, err := noKeepAlive.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(body), private)
	var wire statuspb.Status
	require.NoError(t, protojson.Unmarshal(body, &wire))
	assertRetryStatus(t, status.FromProto(&wire))
}

func assertRetryStatus(t *testing.T, st *status.Status) {
	t.Helper()
	assert.Equal(t, codes.ResourceExhausted, st.Code())
	assert.Equal(t, "try again", st.Message())
	details := st.Details()
	require.Len(t, details, 2)
	info, ok := details[0].(*errdetails.ErrorInfo)
	require.True(t, ok)
	assert.Equal(t, "example.api", info.GetDomain())
	assert.Equal(t, "limit_reached", info.GetReason())
	assert.Equal(t, map[string]string{"scope": "records"}, info.GetMetadata())
	retry, ok := details[1].(*errdetails.RetryInfo)
	require.True(t, ok)
	assert.Equal(t, 2*time.Second, retry.GetRetryDelay().AsDuration())
}

func TestErrorMapper_OptIn(t *testing.T) {
	def := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	r := start(t, server.WithServices(calls{func() error { return def }}))
	t.Cleanup(func() { assert.NoError(t, r.stop(t)) })
	st := status.Convert(callUnary(t, dial(t, r.grpcAddress)))
	assert.Equal(t, codes.Unknown, st.Code())
	assert.Equal(t, def.Message(), st.Message())
	assert.Empty(t, st.Details())

	// Without the mapper gRPC sends Error(), so the text set with errx.Text
	// reaches the client; only the mapper sends the public message instead.
	const text = "private_text_marker_53"
	withText := errx.Define(errx.NotFound, "example.api", "missing", "record not found", errx.Text(text))
	for _, mapped := range []bool{false, true} {
		opts := []server.Option{server.WithServices(calls{func() error { return withText }})}
		if mapped {
			opts = append(opts, server.WithErrorMapper(server.ErrorMapperConfig{}))
		}
		running := start(t, opts...)
		got := status.Convert(callUnary(t, dial(t, running.grpcAddress)))
		require.NoError(t, running.stop(t))
		if mapped {
			assert.Equal(t, codes.NotFound, got.Code())
			assert.Equal(t, "record not found", got.Message())
			assert.NotContains(t, got.Proto().String(), text)
		} else {
			assert.Equal(t, codes.Unknown, got.Code())
			assert.Equal(t, text, got.Message())
		}
	}
}

func TestErrorMapper_DeadlinePrecedence(t *testing.T) {
	t.Run("server budget expires while caller remains live", func(t *testing.T) {
		budget := 30 * time.Millisecond
		logs := &logBuffer{}
		r := start(t,
			server.WithLogger(logs.logger()),
			server.WithRequestLogging(true),
			server.WithServices(calls{func() error { return nil }}),
			server.WithGRPCUnaryInterceptors(unaryServerBudget(budget)),
			server.WithGRPCStreamInterceptors(streamServerBudget(budget)),
			server.WithErrorMapper(server.ErrorMapperConfig{}),
		)
		conn := dial(t, r.grpcAddress)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		require.Equal(t, codes.Unavailable, status.Code(callUnaryContext(t, conn, ctx)))
		cancel()
		ctx, cancel = context.WithTimeout(context.Background(), time.Second)
		require.Equal(t, codes.Unavailable, status.Code(callStreamContext(t, conn, ctx)))
		cancel()
		require.NoError(t, r.stop(t))
		assert.Equal(t, 2, countLines(logs.String(), "msg=rpc", "code=Unavailable"))
	})

	t.Run("caller deadline ends first", func(t *testing.T) {
		budget := time.Second
		logs := &logBuffer{}
		r := start(t,
			server.WithLogger(logs.logger()),
			server.WithRequestLogging(true),
			server.WithServices(calls{func() error { return nil }}),
			server.WithGRPCUnaryInterceptors(unaryServerBudget(budget)),
			server.WithGRPCStreamInterceptors(streamServerBudget(budget)),
			server.WithErrorMapper(server.ErrorMapperConfig{}),
		)
		conn := dial(t, r.grpcAddress)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		require.Equal(t, codes.DeadlineExceeded, status.Code(callUnaryContext(t, conn, ctx)))
		cancel()
		ctx, cancel = context.WithTimeout(context.Background(), 30*time.Millisecond)
		require.Equal(t, codes.DeadlineExceeded, status.Code(callStreamContext(t, conn, ctx)))
		cancel()
		require.NoError(t, r.stop(t))
		// The server sees either its copy of the caller's deadline end or the caller's cancel arrive first.
		logged := countLines(logs.String(), "msg=rpc", "code=DeadlineExceeded") +
			countLines(logs.String(), "msg=rpc", "code=Canceled")
		assert.Equal(t, 2, logged)
	})
}

func callUnaryContext(t *testing.T, conn *grpc.ClientConn, ctx context.Context) error {
	t.Helper()
	return conn.Invoke(ctx, unaryMethod, new(emptypb.Empty), new(emptypb.Empty))
}

func callStreamContext(t *testing.T, conn *grpc.ClientConn, ctx context.Context) error {
	t.Helper()
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
	if err != nil {
		return err
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	return stream.RecvMsg(new(emptypb.Empty))
}

func unaryServerBudget(budget time.Duration) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		budgetCtx, cancel := context.WithTimeout(ctx, budget)
		defer cancel()
		resp, err := next(budgetCtx, req)
		if err != nil {
			return resp, err
		}
		<-budgetCtx.Done()
		return nil, budgetCtx.Err()
	}
}

func streamServerBudget(budget time.Duration) grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		budgetCtx, cancel := context.WithTimeout(stream.Context(), budget)
		defer cancel()
		err := next(srv, &budgetStream{ServerStream: stream, ctx: budgetCtx})
		if err != nil {
			return err
		}
		<-budgetCtx.Done()
		return budgetCtx.Err()
	}
}

type budgetStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *budgetStream) Context() context.Context { return s.ctx }

func TestErrorMapper_PanickingLogCallbackDoesNotChangeMappedStatus(t *testing.T) {
	logs := &logBuffer{}
	def := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	r := start(t,
		server.WithLogger(logs.logger()),
		server.WithServices(calls{func() error { return def }}),
		server.WithErrorMapper(server.ErrorMapperConfig{
			Log: func(context.Context, string, error, []string) { panic("private callback detail") },
		}),
	)
	conn := dial(t, r.grpcAddress)
	assert.Equal(t, codes.NotFound, status.Code(callUnary(t, conn)))
	assert.Equal(t, codes.NotFound, status.Code(callStream(t, conn)))
	require.NoError(t, r.stop(t))

	assert.Equal(t, 2, countLines(logs.String(), "msg=\"error mapper log callback panicked\""))
	assert.NotContains(t, logs.String(), "private callback detail")
}

func TestErrorMapper_InspectJoined(t *testing.T) {
	ordinary := errors.Join(errors.New("a"), errors.New("b"))
	timeout := errors.Join(errors.New("a"), context.DeadlineExceeded)
	unavailable := status.New(codes.Unavailable, "unavailable")
	for _, tt := range []struct {
		name string
		cfg  server.ErrorMapperConfig
		err  error
		want *status.Status
	}{
		{"default", server.ErrorMapperConfig{}, ordinary, unavailable},
		{"default, context error", server.ErrorMapperConfig{}, timeout, unavailable},
		{"inspected", server.ErrorMapperConfig{InspectJoined: true}, ordinary, status.New(codes.Internal, "internal error")},
		{
			"inspected, context error", server.ErrorMapperConfig{InspectJoined: true}, timeout,
			status.New(codes.Unavailable, "service temporarily unavailable"),
		},
		{
			"inspected, neutral method", server.ErrorMapperConfig{InspectJoined: true, NeutralMethods: []string{unaryMethod, streamMethod}},
			ordinary, unavailable,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := start(t, server.WithServices(calls{func() error { return tt.err }}), server.WithErrorMapper(tt.cfg))
			conn := dial(t, r.grpcAddress)
			for _, err := range []error{callUnary(t, conn), callStream(t, conn)} {
				got := status.Convert(err)
				assert.Equal(t, tt.want.Code(), got.Code())
				assert.Equal(t, tt.want.Message(), got.Message())
			}
			require.NoError(t, r.stop(t))
		})
	}
}
