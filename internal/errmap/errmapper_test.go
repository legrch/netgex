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
