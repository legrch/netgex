package server_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

func TestDeadlinePolicyLateHandlerResults(t *testing.T) {
	t.Run("late success is deadline exceeded on the wire", func(t *testing.T) {
		cause := make(chan error, 1)
		r := start(t,
			server.WithDeadlines(server.DeadlinePolicy{Unary: 40 * time.Millisecond}),
			server.WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return nil
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.NotErrorIs(t, testkit.Receive(t, cause), context.Canceled, "it was the caller who ended the call")
		require.NoError(t, r.stop(t))
	})

	t.Run("late cancellation is deadline exceeded", func(t *testing.T) {
		cause := make(chan error, 1)
		r := start(t,
			server.WithDeadlines(server.DeadlinePolicy{Unary: 40 * time.Millisecond}),
			server.WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return fmt.Errorf("handler canceled: %w", context.Canceled)
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.NotErrorIs(t, testkit.Receive(t, cause), context.Canceled, "it was the caller who ended the call")
		require.NoError(t, r.stop(t))
	})

	t.Run("late canceled status is deadline exceeded", func(t *testing.T) {
		cause := make(chan error, 1)
		r := start(t,
			server.WithDeadlines(server.DeadlinePolicy{Unary: 40 * time.Millisecond}),
			server.WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return status.Error(codes.Canceled, "handler saw cancellation")
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.NotErrorIs(t, testkit.Receive(t, cause), context.Canceled, "it was the caller who ended the call")
		require.NoError(t, r.stop(t))
	})

	t.Run("late application status is deadline exceeded", func(t *testing.T) {
		cause := make(chan error, 1)
		r := start(t,
			server.WithDeadlines(server.DeadlinePolicy{Unary: 40 * time.Millisecond}),
			server.WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return status.Error(codes.NotFound, "missing after budget")
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.NotErrorIs(t, testkit.Receive(t, cause), context.Canceled, "it was the caller who ended the call")
		require.NoError(t, r.stop(t))
	})

	t.Run("returning the context cause is deadline exceeded", func(t *testing.T) {
		r := start(t,
			server.WithDeadlines(server.DeadlinePolicy{Unary: 40 * time.Millisecond}),
			server.WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				return context.Cause(ctx)
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.NoError(t, r.stop(t))
	})

	t.Run("in-budget application status survives", func(t *testing.T) {
		r := start(t,
			server.WithDeadlines(server.DeadlinePolicy{Unary: time.Minute}),
			server.WithServices(deadlineService{handle: func(context.Context) error {
				return status.Error(codes.NotFound, "missing")
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.NotFound, status.Code(err))
		require.NoError(t, r.stop(t))
	})

	t.Run("caller cancellation stays canceled", func(t *testing.T) {
		started := make(chan struct{})
		serverErr := make(chan error, 1)
		observe := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			resp, err := handler(ctx, req)
			serverErr <- err
			return resp, err
		}
		r := start(t,
			server.WithDeadlines(server.DeadlinePolicy{Unary: time.Second}),
			server.WithGRPCServerOptions(grpc.UnaryInterceptor(observe)),
			server.WithServices(deadlineService{handle: func(ctx context.Context) error {
				close(started)
				<-ctx.Done()
				return context.Canceled
			}}),
		)
		conn := dial(t, r.grpcAddress)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() { result <- invokeDeadlineUnary(t, conn, ctx) }()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not start")
		}
		cancel()
		select {
		case err := <-result:
			assert.Equal(t, codes.Canceled, status.Code(err))
		case <-time.After(5 * time.Second):
			t.Fatal("call did not finish after caller cancellation")
		}
		select {
		case err := <-serverErr:
			assert.Equal(t, codes.Canceled, status.Code(err))
		case <-time.After(5 * time.Second):
			t.Fatal("server did not return the caller cancellation")
		}
		require.NoError(t, r.stop(t))
	})
}

// With KeepStatus a deliberate gRPC status outlives the budget, details included,
// through the error mapper too. Anything else is still DeadlineExceeded.
func TestDeadlinePolicyKeepStatus(t *testing.T) {
	refusal, err := status.New(codes.Unavailable, "try again").WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(time.Second)})
	require.NoError(t, err)
	for _, tt := range []struct {
		name   string
		err    error
		mapped bool
		want   *status.Status
	}{
		{"status", refusal.Err(), false, refusal},
		{"status, mapped", refusal.Err(), true, refusal},
		{"wrapped status", fmt.Errorf("w: %w", refusal.Err()), false, status.New(codes.DeadlineExceeded, "")},
		{"no status", noStatusError{}, false, status.New(codes.DeadlineExceeded, "")},
		{"context error", context.DeadlineExceeded, false, status.New(codes.DeadlineExceeded, "")},
		{"success", nil, false, status.New(codes.DeadlineExceeded, "")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := []server.Option{
				server.WithDeadlines(server.DeadlinePolicy{Unary: 40 * time.Millisecond, KeepStatus: true}),
				server.WithServices(deadlineService{handle: func(ctx context.Context) error {
					<-ctx.Done()
					return tt.err
				}}),
			}
			if tt.mapped {
				opts = append(opts, server.WithErrorMapper(server.ErrorMapperConfig{}))
			}
			r := start(t, opts...)
			got := status.Convert(invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t)))
			require.NoError(t, r.stop(t))
			assert.Equal(t, tt.want.Code(), got.Code())
			assert.Len(t, got.Details(), len(tt.want.Details()))
		})
	}
}

// With KeepAnswer the response of a call that succeeded after the budget is on the wire,
// and a caller whose own deadline is shorter still gives up at it.
func TestDeadlinePolicyKeepAnswer(t *testing.T) {
	policy := server.DeadlinePolicy{Unary: 40 * time.Millisecond, KeepAnswer: true}
	late := func(ctx context.Context) error { <-ctx.Done(); return nil }

	t.Run("late success", func(t *testing.T) {
		r := start(t, server.WithDeadlines(policy), server.WithErrorMapper(server.ErrorMapperConfig{}),
			server.WithServices(deadlineService{handle: late}))
		require.NoError(t, invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t)))
		require.NoError(t, r.stop(t))
	})

	t.Run("shorter deadline of the caller", func(t *testing.T) {
		policy.Unary = time.Minute
		r := start(t, server.WithDeadlines(policy), server.WithServices(deadlineService{handle: late}))
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), ctx)
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.NoError(t, r.stop(t))
	})
}

// noStatusError has the method of a status error and no status. It counts in reads,
// when it has one, how often it was asked.
type noStatusError struct {
	text    string
	wrapped error
	reads   *atomic.Int32
}

func (e noStatusError) Error() string { return "no status" + e.text }
func (e noStatusError) Unwrap() error { return e.wrapped }
func (e noStatusError) GRPCStatus() *status.Status {
	if e.reads != nil {
		e.reads.Add(1)
	}
	return nil
}

// The status of a kept error is read once, whether or not a mapper is outside, and
// the request log still gets the error of the application.
func TestDeadlinePolicyKeepStatusReadsOnce(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		t.Run(fmt.Sprintf("mapper %t", mapped), func(t *testing.T) {
			late := &onceStatusError{status: status.New(codes.Unavailable, "try again")}
			logs := &logBuffer{}
			opts := []server.Option{
				server.WithLogger(logs.logger()), server.WithRequestLogging(true), server.WithRequestLogErrors(true),
				server.WithDeadlines(server.DeadlinePolicy{Unary: 40 * time.Millisecond, KeepStatus: true}),
				server.WithServices(deadlineService{handle: func(ctx context.Context) error {
					<-ctx.Done()
					return late
				}}),
			}
			if mapped {
				opts = append(opts, server.WithErrorMapper(server.ErrorMapperConfig{}))
			}
			r := start(t, opts...)
			got := status.Convert(invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t)))
			require.NoError(t, r.stop(t))
			assert.Equal(t, late.status.Proto().String(), got.Proto().String())
			assert.EqualValues(t, 1, late.reads.Load())
			assert.Equal(t, 1, countLines(logs.String(), "msg=rpc", "code=Unavailable", "application text"))
		})
	}
}

// onceStatusError panics when its status is read again.
type onceStatusError struct {
	status *status.Status
	reads  atomic.Int32
}

func (*onceStatusError) Error() string { return "application text" }

func (e *onceStatusError) GRPCStatus() *status.Status {
	if e.reads.Add(1) > 1 {
		panic("status read again")
	}
	return e.status
}
