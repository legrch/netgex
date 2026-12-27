package errmap

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/errx"
)

const (
	unaryMethod   = "/example.Service/Read"
	neutralMethod = "/example.Service/Settle"
)

func TestErrorMapper_Decisions(t *testing.T) {
	base := errors.New("private dependency error")
	classified := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	outside := errx.Define(errx.Conflict, "example.api", "conflict", "record conflict")
	direct := status.Error(codes.Aborted, "deliberate status")

	cases := []struct {
		name    string
		method  string
		err     error
		code    codes.Code
		message string
		details int
		logged  int
	}{
		{"direct status", unaryMethod, direct, codes.Aborted, "deliberate status", 0, 0},
		{"direct status on neutral method", neutralMethod, direct, codes.Aborted, "deliberate status", 0, 0},
		{"wrapped status", unaryMethod, fmt.Errorf("private: %w", direct), codes.Internal, "internal error", 0, 1},
		{"context join", unaryMethod, errors.Join(context.DeadlineExceeded, classified), codes.Unavailable, "unavailable", 0, 1},
		{"wrapped join", unaryMethod, fmt.Errorf("private: %w", errors.Join(base, classified)), codes.Unavailable, "unavailable", 0, 1},
		{"classified", unaryMethod, fmt.Errorf("private: %w", classified), codes.NotFound, "record not found", 1, 1},
		{"classified before join", unaryMethod, outside.Cause(errors.Join(base, classified)), codes.AlreadyExists, "record conflict", 1, 1},
		{"classified before classified", unaryMethod, outside.Cause(classified), codes.AlreadyExists, "record conflict", 1, 1},
		{"neutral method", neutralMethod, fmt.Errorf("private: %w", classified), codes.Unavailable, "unavailable", 0, 1},
		{"unknown", unaryMethod, base, codes.Internal, "internal error", 0, 1},
		{"nil", unaryMethod, nil, codes.OK, "", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			logged := 0
			mapper := New(func(gotCtx context.Context, method string, err error, dropped []string) {
				logged++
				assert.Equal(t, ctx, gotCtx)
				assert.Equal(t, tc.method, method)
				assert.Equal(t, tc.err, err)
				assert.Empty(t, dropped)
			}, nil, []string{neutralMethod}, false)
			mapped := mapper.mapError(ctx, tc.method, tc.err)
			st := status.Convert(mapped)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, tc.message, st.Message())
			assert.Len(t, st.Details(), tc.details)
			assert.Equal(t, tc.logged, logged)
			if tc.err != nil && tc.code == codes.Aborted {
				require.ErrorIs(t, mapped, tc.err, "the status wrapper preserves the original error")
			}
		})
	}
}

func TestErrorMapper_Context(t *testing.T) {
	live := t.Context()
	canceled, cancel := context.WithCancel(live)
	cancel()
	expired, stop := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer stop()

	innerDeadline := fmt.Errorf("database: %w", context.DeadlineExceeded)
	cases := []struct {
		ctx     context.Context
		err     error
		code    codes.Code
		message string
	}{
		{live, innerDeadline, codes.Unavailable, "service temporarily unavailable"},
		{live, context.Canceled, codes.Unavailable, "service temporarily unavailable"},
		{canceled, innerDeadline, codes.Canceled, "request canceled"},
		{expired, context.Canceled, codes.DeadlineExceeded, "deadline exceeded"},
		{expired, errors.New("private transport error"), codes.DeadlineExceeded, "deadline exceeded"},
	}
	mapper := New(nil, nil, nil, false)
	for _, tc := range cases {
		st := status.Convert(mapper.mapError(tc.ctx, unaryMethod, tc.err))
		assert.Equal(t, tc.code, st.Code())
		assert.Equal(t, tc.message, st.Message())
		assert.Empty(t, st.Details())
	}
}

func TestErrorMapper_LogsDroppedKeys(t *testing.T) {
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input")
	original := fmt.Errorf("private wrapper: %w", def.Cause(errors.New("private cause")).With("secret", "private"))
	var logged error
	var droppedKeys []string
	mapper := New(func(_ context.Context, _ string, err error, dropped []string) {
		logged = err
		droppedKeys = dropped
	}, nil, nil, false)
	mapped := mapper.mapError(t.Context(), unaryMethod, original)
	require.Equal(t, codes.InvalidArgument, status.Code(mapped))
	assert.Same(t, original, logged)
	assert.Equal(t, []string{"secret"}, droppedKeys)
}

type statusWithCause struct {
	status *status.Status
	cause  error
	reads  int
}

func (*statusWithCause) Error() string                { return "private status error" }
func (e *statusWithCause) Unwrap() error              { return e.cause }
func (e *statusWithCause) GRPCStatus() *status.Status { e.reads++; return e.status }

func TestErrorMapper_PreservesTheOutermostStatusWithACause(t *testing.T) {
	private := errors.New("private cause")
	logged := 0
	mapper := New(func(context.Context, string, error, []string) { logged++ }, nil, []string{neutralMethod}, false)

	for _, method := range []string{unaryMethod, neutralMethod} {
		original := &statusWithCause{status: status.New(codes.Aborted, "deliberate public status"), cause: private}
		mapped := mapper.mapError(t.Context(), method, original)
		assert.Equal(t, codes.Aborted, status.Code(mapped))
		assert.Equal(t, "deliberate public status", status.Convert(mapped).Message())
		assert.NotContains(t, mapped.Error(), "private")
		require.ErrorIs(t, mapped, original)
		require.ErrorIs(t, mapped, private)
		assert.Equal(t, 1, original.reads, "the original GRPCStatus must be read once")
		assert.Zero(t, logged, "an outermost deliberate status bypasses Log")
	}
}

type forwardingMulti struct{ children []error }

func (forwardingMulti) Error() string     { return "joined error" }
func (e forwardingMulti) Unwrap() []error { return e.children }
func (e forwardingMulti) As(target any) bool {
	for _, child := range e.children {
		if errors.As(child, target) {
			return true
		}
	}
	return false
}

func TestErrorMapper_DoesNotClassifyThroughAMultiCauseAs(t *testing.T) {
	classified := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	joined := forwardingMulti{children: []error{classified}}
	mapped := New(nil, nil, nil, false).mapError(t.Context(), unaryMethod, joined)
	assert.Equal(t, codes.Unavailable, status.Code(mapped))
}

// The mapper calls Status for every method that is not neutral, so both give
// the same bytes and the same dropped keys.
func TestStatusIsWhatTheMapperSends(t *testing.T) {
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input", errx.Fields("field"), errx.Retry(time.Second))
	cases := statusCases()
	cases = append(cases, statusCase{name: "metadata", ctx: liveContext,
		err: def.With("field", "public").With("secret", "private")})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx(t)
			var logged []string
			mapper := New(func(_ context.Context, _ string, _ error, dropped []string) { logged = dropped }, nil, []string{neutralMethod}, false)
			want, dropped, _ := Status(ctx, tc.err, false)
			got := status.Convert(mapper.mapError(ctx, unaryMethod, tc.err))
			assert.Equal(t, wireBytes(t, want), wireBytes(t, got))
			assert.Equal(t, dropped, logged)
		})
	}
}

// With inspectJoined several causes are answered like one that is not classified,
// and nothing else changes.
func TestInspectJoined(t *testing.T) {
	private := errors.New("private dependency error")
	classified := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	timeout := fmt.Errorf("database: %w", context.DeadlineExceeded)
	for _, tc := range []statusCase{
		{"no context error", liveContext, errors.Join(private, private), codes.Internal, "internal error", 0, false},
		{
			"an inner timeout", liveContext, fmt.Errorf("w: %w", errors.Join(private, timeout)),
			codes.Unavailable, "service temporarily unavailable", 0, false,
		},
		{"two %w", liveContext, fmt.Errorf("%w: %w", private, context.Canceled), codes.Unavailable, "service temporarily unavailable", 0, false},
		{"caller expired", expiredContext, errors.Join(private, timeout), codes.DeadlineExceeded, "deadline exceeded", 0, false},
		{"caller canceled", canceledContext, errors.Join(private, timeout), codes.Canceled, "request canceled", 0, false},
		{"a classified branch is not used", liveContext, errors.Join(private, classified), codes.Internal, "internal error", 0, false},
		{"classified above the join", liveContext, classified.Cause(errors.Join(private, timeout)), codes.NotFound, "record not found", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapped := New(nil, nil, nil, true).mapError(tc.ctx(t), unaryMethod, tc.err)
			st := status.Convert(mapped)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, tc.message, st.Message())
			assert.Len(t, st.Details(), tc.details)
			assert.Equal(t, tc.err, Original(mapped))
		})
	}
	for _, tc := range statusCases() {
		var multi interface{ Unwrap() []error }
		if errors.As(tc.err, &multi) {
			continue
		}
		plain, _, _ := Status(tc.ctx(t), tc.err, false)
		inspected, _, _ := Status(tc.ctx(t), tc.err, true)
		assert.True(t, proto.Equal(plain.Proto(), inspected.Proto()), tc.name)
	}
	joined := errors.Join(private, timeout)
	assert.Equal(t, joined, Original(joined))
}
