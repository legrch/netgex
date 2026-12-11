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
		pass    bool
	}{
		{"direct status", unaryMethod, direct, codes.Aborted, "deliberate status", 0, true},
		{"direct status on neutral method", neutralMethod, direct, codes.Aborted, "deliberate status", 0, true},
		{"wrapped status", unaryMethod, fmt.Errorf("private: %w", direct), codes.Internal, "internal error", 0, false},
		{"context join", unaryMethod, errors.Join(context.DeadlineExceeded, classified), codes.Unavailable, "unavailable", 0, false},
		{"wrapped join", unaryMethod, fmt.Errorf("private: %w", errors.Join(base, classified)), codes.Unavailable, "unavailable", 0, false},
		{"classified", unaryMethod, fmt.Errorf("private: %w", classified), codes.NotFound, "record not found", 1, false},
		{"classified before join", unaryMethod, outside.Cause(errors.Join(base, classified)), codes.AlreadyExists, "record conflict", 1, false},
		{"classified before classified", unaryMethod, outside.Cause(classified), codes.AlreadyExists, "record conflict", 1, false},
		{"neutral method", neutralMethod, fmt.Errorf("private: %w", classified), codes.Unavailable, "unavailable", 0, false},
		{"unknown", unaryMethod, base, codes.Internal, "internal error", 0, false},
		{"nil", unaryMethod, nil, codes.OK, "", 0, true},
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
			}, []string{neutralMethod})
			mapped := mapper.mapError(ctx, tc.method, tc.err)
			st := status.Convert(mapped)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, tc.message, st.Message())
			assert.Len(t, st.Details(), tc.details)
			if tc.pass {
				assert.Equal(t, tc.err, mapped)
				assert.Zero(t, logged)
			} else {
				assert.Equal(t, 1, logged)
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
	mapper := New(nil, nil)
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
	}, nil)
	mapped := mapper.mapError(t.Context(), unaryMethod, original)
	require.Equal(t, codes.InvalidArgument, status.Code(mapped))
	assert.Same(t, original, logged)
	assert.Equal(t, []string{"secret"}, droppedKeys)
}
