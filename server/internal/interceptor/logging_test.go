package interceptor

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// logUnary runs one call through UnaryLogging and returns its line.
func logUnary(t *testing.T, logErrors LogErrors, handler grpc.UnaryHandler) (line string, err error) {
	t.Helper()
	var out bytes.Buffer
	logging := UnaryLogging(slog.New(slog.NewTextHandler(&out, nil)), logErrors)
	_, err = logging(t.Context(), "request", &grpc.UnaryServerInfo{FullMethod: served}, handler)
	return out.String(), err
}

func TestUnaryLogging(t *testing.T) {
	private := errors.New("private")
	all, some := LogErrors{Enabled: true}, LogErrors{Enabled: true, NoRefusals: true}
	for name, tt := range map[string]struct {
		err       error
		logErrors LogErrors
		want      []string
		without   string
	}{
		"success":              {nil, all, []string{"level=INFO", "code=OK", "method=" + served}, "error="},
		"a refusal":            {status.Error(codes.NotFound, "no account"), LogErrors{}, []string{"level=INFO", "code=NotFound"}, "no account"},
		"a failure":            {private, LogErrors{}, []string{"level=ERROR", "code=Unknown"}, "private"},
		"a failure, in detail": {private, all, []string{"level=ERROR", "error=private"}, "request"},
		"a refusal, in detail": {status.Error(codes.NotFound, "no account"), all, []string{"level=INFO", "no account"}, "request"},
		"a refusal left out":   {status.Error(codes.NotFound, "no account"), some, []string{"level=INFO", "code=NotFound"}, "error="},
		"an outage":            {status.Error(codes.Unavailable, "no database"), some, []string{"level=ERROR", "no database"}, "request"},
		"a plain error":        {private, some, []string{"level=ERROR", "error=private"}, "request"},
	} {
		t.Run(name, func(t *testing.T) {
			line, err := logUnary(t, tt.logErrors, func(context.Context, any) (any, error) { return nil, tt.err })

			assert.Equal(t, tt.err, err, "the error of the call was changed")
			for _, want := range tt.want {
				assert.Contains(t, line, want)
			}
			assert.NotContains(t, line, tt.without)
		})
	}
}

// The line has the error a deadline replaced, and the caller does not.
func TestUnaryLogging_KeepsALateError(t *testing.T) {
	handler := func(ctx context.Context, _ any) (any, error) {
		KeepLate(ctx, errors.New("private"), true)
		return nil, context.DeadlineExceeded
	}

	line, err := logUnary(t, LogErrors{Enabled: true}, handler)
	assert.Equal(t, context.DeadlineExceeded, err)
	assert.Contains(t, line, `error="server budget exceeded: private"`)

	line, _ = logUnary(t, LogErrors{}, handler)
	assert.NotContains(t, line, "private")
}

// A refusal that came after the budget is left out like any other, and the end of the budget stays.
func TestUnaryLogging_LeavesOutALateRefusal(t *testing.T) {
	line, err := logUnary(t, LogErrors{Enabled: true, NoRefusals: true}, func(ctx context.Context, _ any) (any, error) {
		KeepLate(ctx, status.Error(codes.NotFound, "no account"), true)
		return nil, context.DeadlineExceeded
	})
	assert.Equal(t, context.DeadlineExceeded, err)
	assert.Contains(t, line, `error="context deadline exceeded"`)
	assert.NotContains(t, line, "no account")
}

func TestStreamLogging(t *testing.T) {
	var out bytes.Buffer
	logging := StreamLogging(slog.New(slog.NewTextHandler(&out, nil)), LogErrors{})
	info := &grpc.StreamServerInfo{FullMethod: served}

	require.NoError(t, logging(nil, stubStream{}, info, func(any, grpc.ServerStream) error { return nil }))
	assert.Contains(t, out.String(), "code=OK")

	out.Reset()
	assert.Panics(t, func() {
		_ = logging(nil, stubStream{}, info, func(any, grpc.ServerStream) error { panic("boom") })
	})
	assert.Contains(t, out.String(), "code=Internal", "a call that panicked has no line")
}
