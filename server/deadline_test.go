package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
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

type deadlineTestStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *deadlineTestStream) Context() context.Context { return s.ctx }

func TestDeadlinePolicyStream(t *testing.T) {
	const defaultBudget = 2 * time.Minute
	const noDeadlineMethod = "/netgex.test.Calls/LongStream"
	p := DeadlinePolicy{
		Stream:  defaultBudget,
		Methods: map[string]time.Duration{streamMethod: time.Minute, noDeadlineMethod: 0},
	}
	for _, tt := range []struct {
		method string
		budget time.Duration
	}{
		{method: "/netgex.test.Calls/DefaultStream", budget: defaultBudget},
		{method: streamMethod, budget: time.Minute},
		{method: noDeadlineMethod},
	} {
		t.Run(tt.method, func(t *testing.T) {
			stream := &deadlineTestStream{ctx: context.Background()}
			start := time.Now()
			var captured context.Context
			err := p.stream(nil, stream, &grpc.StreamServerInfo{FullMethod: tt.method}, func(_ any, ss grpc.ServerStream) error {
				captured = ss.Context()
				require.NoError(t, captured.Err())
				deadline, ok := captured.Deadline()
				if tt.budget == 0 {
					assert.False(t, ok)
					assert.Same(t, stream, ss)
				} else {
					require.True(t, ok)
					assert.WithinRange(t, deadline, start.Add(tt.budget), time.Now().Add(tt.budget))
				}
				return nil
			})
			require.NoError(t, err)
			require.NotNil(t, captured)
			if tt.budget > 0 {
				assert.ErrorIs(t, captured.Err(), context.Canceled)
			}
		})
	}
}

func TestWithDeadlinesRejectsNegativeDurations(t *testing.T) {
	for _, tt := range []struct {
		source string
		policy DeadlinePolicy
	}{
		{source: "unary default", policy: DeadlinePolicy{Unary: -time.Second}},
		{source: "stream default", policy: DeadlinePolicy{Stream: -time.Second}},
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
	methods[streamMethod] = time.Minute

	assert.Equal(t, map[string]time.Duration{unaryMethod: time.Minute}, s.deadlinePolicy.Methods)
}
