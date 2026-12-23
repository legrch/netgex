package server

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/emptypb"
)

const otherUnaryMethod = "/netgex.test.Calls/OtherUnary"

const deadlineUnaryMethod = "/netgex.test.Deadlines/Unary"

type deadlineService struct {
	handle func(context.Context) error
}

func (s deadlineService) RegisterGRPC(server *grpc.Server) {
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Deadlines",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Unary",
			Handler: func(_ any, ctx context.Context, dec func(any) error, chain grpc.UnaryServerInterceptor) (any, error) {
				in := new(emptypb.Empty)
				if err := dec(in); err != nil {
					return nil, err
				}
				handler := func(ctx context.Context, _ any) (any, error) {
					return new(emptypb.Empty), s.handle(ctx)
				}
				if chain == nil {
					return handler(ctx, in)
				}
				return chain(ctx, in, &grpc.UnaryServerInfo{FullMethod: deadlineUnaryMethod}, handler)
			},
		}},
	}, s)
}

func (deadlineService) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

func invokeDeadlineUnary(t *testing.T, conn *grpc.ClientConn, ctx context.Context) error {
	t.Helper()
	return conn.Invoke(ctx, deadlineUnaryMethod, new(emptypb.Empty), new(emptypb.Empty))
}

func deadlineTestCallContext(t *testing.T) context.Context {
	t.Helper()
	// The watchdog cancels rather than times out, so its expiry reads as Canceled and
	// can never pass for the server's own DeadlineExceeded.
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(5*time.Second, cancel)
	t.Cleanup(func() { timer.Stop(); cancel() })
	return ctx
}

func TestDeadlinePolicyUnary(t *testing.T) {
	const defaultBudget = 2 * time.Minute
	p := NewServer(WithDeadlines(DeadlinePolicy{
		Unary:   defaultBudget,
		Methods: map[string]time.Duration{unaryMethod: time.Minute, otherUnaryMethod: 0},
	})).deadlinePolicy

	for _, tt := range []struct {
		name   string
		method string
		budget time.Duration
	}{
		{name: "default", method: "/netgex.test.Calls/Default", budget: defaultBudget},
		{name: "override", method: unaryMethod, budget: time.Minute},
		{name: "explicit none", method: otherUnaryMethod},
	} {
		t.Run(tt.name, func(t *testing.T) {
			parent := context.Background()
			start := time.Now()
			var captured context.Context
			_, err := p.unary(parent, nil, &grpc.UnaryServerInfo{FullMethod: tt.method}, func(ctx context.Context, _ any) (any, error) {
				captured = ctx
				require.NoError(t, ctx.Err())
				deadline, ok := ctx.Deadline()
				if tt.budget == 0 {
					assert.False(t, ok)
				} else {
					require.True(t, ok)
					assert.WithinRange(t, deadline, start.Add(tt.budget), time.Now().Add(tt.budget))
				}
				return nil, nil
			})
			require.NoError(t, err)
			require.NotNil(t, captured)
			if tt.budget == 0 {
				assert.Equal(t, parent, captured)
			} else {
				assert.ErrorIs(t, captured.Err(), context.Canceled)
			}
		})
	}
}

func TestDeadlinePolicyKeepsEarlierCallerDeadline(t *testing.T) {
	p := DeadlinePolicy{Unary: 2 * time.Minute}
	const callerBudget = time.Minute
	parent, cancel := context.WithTimeout(context.Background(), callerBudget)
	defer cancel()
	callerDeadline, _ := parent.Deadline()

	_, err := p.unary(parent, nil, &grpc.UnaryServerInfo{FullMethod: unaryMethod}, func(ctx context.Context, _ any) (any, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.True(t, callerDeadline.Equal(deadline))
		return nil, nil
	})
	require.NoError(t, err)
	assert.NoError(t, parent.Err())
}

func TestWithDeadlinesRejectsNegativeDurations(t *testing.T) {
	for _, tt := range []struct {
		source string
		policy DeadlinePolicy
	}{
		{source: "unary default", policy: DeadlinePolicy{Unary: -time.Second}},
		{source: unaryMethod, policy: DeadlinePolicy{Methods: map[string]time.Duration{unaryMethod: -time.Second}}},
	} {
		t.Run(tt.source, func(t *testing.T) {
			s := NewServer(WithLogger(quietLogger()), WithDeadlines(tt.policy))
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorContains(t, s.Run(ctx), tt.source)
		})
	}
}

func TestWithDeadlinesCopiesOverrides(t *testing.T) {
	methods := map[string]time.Duration{unaryMethod: time.Minute}
	option := WithDeadlines(DeadlinePolicy{Methods: methods})
	methods[unaryMethod] = 0
	s := NewServer(option)
	methods[otherUnaryMethod] = time.Minute

	assert.Equal(t, map[string]time.Duration{unaryMethod: time.Minute}, s.deadlinePolicy.Methods)
}

func TestDeadlinePolicyLateHandlerResults(t *testing.T) {
	t.Run("late success is deadline exceeded on the wire", func(t *testing.T) {
		cause := make(chan error, 1)
		r := start(t,
			WithDeadlines(DeadlinePolicy{Unary: 40 * time.Millisecond}),
			WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return nil
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.ErrorIs(t, receive(t, cause), errBudget)
		require.NoError(t, r.stop(t))
	})

	t.Run("late cancellation is deadline exceeded", func(t *testing.T) {
		cause := make(chan error, 1)
		r := start(t,
			WithDeadlines(DeadlinePolicy{Unary: 40 * time.Millisecond}),
			WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return fmt.Errorf("handler canceled: %w", context.Canceled)
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.ErrorIs(t, receive(t, cause), errBudget)
		require.NoError(t, r.stop(t))
	})

	t.Run("late canceled status is deadline exceeded", func(t *testing.T) {
		cause := make(chan error, 1)
		r := start(t,
			WithDeadlines(DeadlinePolicy{Unary: 40 * time.Millisecond}),
			WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return status.Error(codes.Canceled, "handler saw cancellation")
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.ErrorIs(t, receive(t, cause), errBudget)
		require.NoError(t, r.stop(t))
	})

	t.Run("late application status is deadline exceeded", func(t *testing.T) {
		cause := make(chan error, 1)
		r := start(t,
			WithDeadlines(DeadlinePolicy{Unary: 40 * time.Millisecond}),
			WithServices(deadlineService{handle: func(ctx context.Context) error {
				<-ctx.Done()
				cause <- context.Cause(ctx)
				return status.Error(codes.NotFound, "missing after budget")
			}}),
		)
		err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.ErrorIs(t, receive(t, cause), errBudget)
		require.NoError(t, r.stop(t))
	})

	t.Run("returning the context cause is deadline exceeded", func(t *testing.T) {
		r := start(t,
			WithDeadlines(DeadlinePolicy{Unary: 40 * time.Millisecond}),
			WithServices(deadlineService{handle: func(ctx context.Context) error {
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
			WithDeadlines(DeadlinePolicy{Unary: time.Minute}),
			WithServices(deadlineService{handle: func(context.Context) error {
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
			WithDeadlines(DeadlinePolicy{Unary: time.Second}),
			WithGRPCServerOptions(grpc.UnaryInterceptor(observe)),
			WithServices(deadlineService{handle: func(ctx context.Context) error {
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
			opts := []Option{
				WithDeadlines(DeadlinePolicy{Unary: 40 * time.Millisecond, KeepStatus: true}),
				WithServices(deadlineService{handle: func(ctx context.Context) error {
					<-ctx.Done()
					return tt.err
				}}),
			}
			if tt.mapped {
				opts = append(opts, WithErrorMapper(ErrorMapperConfig{}))
			}
			r := start(t, opts...)
			got := status.Convert(invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t)))
			require.NoError(t, r.stop(t))
			assert.Equal(t, tt.want.Code(), got.Code())
			assert.Len(t, got.Details(), len(tt.want.Details()))
		})
	}
}

// noStatusError has the method of a status error and no status.
type noStatusError struct{}

func (noStatusError) Error() string              { return "no status" }
func (noStatusError) GRPCStatus() *status.Status { return nil }

// The status of a kept error is read once, whether or not a mapper is outside, and
// the request log still gets the error of the application.
func TestDeadlinePolicyKeepStatusReadsOnce(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		t.Run(fmt.Sprintf("mapper %t", mapped), func(t *testing.T) {
			late := &onceStatusError{status: status.New(codes.Unavailable, "try again")}
			logs := &logBuffer{}
			opts := []Option{
				WithLogger(logs.logger()), WithRequestLogging(true), WithRequestLogErrors(true),
				WithDeadlines(DeadlinePolicy{Unary: 40 * time.Millisecond, KeepStatus: true}),
				WithServices(deadlineService{handle: func(ctx context.Context) error {
					<-ctx.Done()
					return late
				}}),
			}
			if mapped {
				opts = append(opts, WithErrorMapper(ErrorMapperConfig{}))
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
