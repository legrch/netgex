package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/internal/testkit"
)

const otherUnaryMethod = "/netgex.test.Calls/OtherUnary"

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

// Whatever the handler returns once the budget has fired, the call has failed, and its
// context says that it was the budget.
func TestDeadlinePolicyBudgetIsTheCause(t *testing.T) {
	for name, late := range map[string]error{
		"success":         nil,
		"cancellation":    fmt.Errorf("handler canceled: %w", context.Canceled),
		"canceled status": status.Error(codes.Canceled, "handler saw cancellation"),
		"other status":    status.Error(codes.NotFound, "missing after budget"),
	} {
		t.Run(name, func(t *testing.T) {
			policy := DeadlinePolicy{Unary: time.Millisecond}
			var cause error
			_, err := policy.unary(t.Context(), nil, &grpc.UnaryServerInfo{FullMethod: unaryMethod}, func(ctx context.Context, _ any) (any, error) {
				<-ctx.Done()
				cause = context.Cause(ctx)
				return nil, late
			})
			require.ErrorIs(t, cause, errBudget)
			assert.Equal(t, context.DeadlineExceeded, err)
		})
	}
}

// KeepAnswer changes what a late success answers and nothing else.
func TestDeadlinePolicyKeepAnswer(t *testing.T) {
	const answer = "the only copy"
	empty := new(emptypb.Empty)
	refusal := status.Error(codes.Unavailable, "try again")
	call := func(policy DeadlinePolicy, resp any, late error) (got any, cause, err error) {
		got, err = policy.unary(t.Context(), nil, &grpc.UnaryServerInfo{FullMethod: unaryMethod}, func(ctx context.Context, _ any) (any, error) {
			<-ctx.Done()
			cause = context.Cause(ctx)
			return resp, late
		})
		return got, cause, err
	}
	for _, tt := range []struct {
		name         string
		keepAnswer   bool
		keepStatus   bool
		resp         any
		late         error
		wantResponse any
		wantCode     codes.Code
	}{
		{name: "late success", keepAnswer: true, resp: answer, wantResponse: answer, wantCode: codes.OK},
		{name: "late success, statuses kept", keepAnswer: true, keepStatus: true, resp: answer, wantResponse: answer, wantCode: codes.OK},
		{name: "late success, off", resp: answer, wantCode: codes.DeadlineExceeded},
		{name: "late success, only statuses kept", keepStatus: true, resp: answer, wantCode: codes.DeadlineExceeded},
		{name: "success without a response", keepAnswer: true, wantCode: codes.DeadlineExceeded},
		{name: "nil pointer for a response", keepAnswer: true, resp: (*emptypb.Empty)(nil), wantCode: codes.DeadlineExceeded},
		{name: "empty response", keepAnswer: true, resp: empty, wantResponse: empty, wantCode: codes.OK},
		{name: "late status", keepAnswer: true, resp: answer, late: refusal, wantCode: codes.DeadlineExceeded},
		{name: "late status, statuses kept", keepAnswer: true, keepStatus: true, resp: answer, late: refusal, wantCode: codes.Unavailable},
		{
			name: "context error", keepAnswer: true, keepStatus: true,
			resp: answer, late: context.DeadlineExceeded, wantCode: codes.DeadlineExceeded,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := DeadlinePolicy{Unary: time.Millisecond, KeepAnswer: tt.keepAnswer, KeepStatus: tt.keepStatus}
			got, cause, err := call(policy, tt.resp, tt.late)
			require.ErrorIs(t, cause, errBudget, "the context of the handler still ends with the budget")
			assert.Equal(t, tt.wantResponse, got)
			assert.Equal(t, tt.wantCode, lateCode(err))
		})
	}
}

// lateCode is the code of a result of the policy, which returns the bare error of a context.
func lateCode(err error) codes.Code {
	if errors.Is(err, context.DeadlineExceeded) {
		return codes.DeadlineExceeded
	}
	return status.Code(err)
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
			s := NewServer(WithLogger(testkit.QuietLogger()), WithDeadlines(tt.policy))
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
