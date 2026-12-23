package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/errx"
)

func rpcLines(logs *logBuffer) []string {
	var lines []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "msg=rpc ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestServer_RequestLogging(t *testing.T) {
	tests := []struct {
		name   string
		handle func() error
		level  string
		code   string
	}{
		{"success", func() error { return nil }, "INFO", "OK"},
		{"refusal", func() error { return status.Error(codes.NotFound, "secret detail") }, "INFO", "NotFound"},
		{"failure", func() error { return status.Error(codes.Unavailable, "secret detail") }, "ERROR", "Unavailable"},
		{"context error", func() error { return context.Canceled }, "INFO", "Canceled"},
		{"panic", func() error { panic("boom") }, "ERROR", "Internal"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := &logBuffer{}
			r := start(t, WithLogger(logs.logger()), WithRequestLogging(true), WithServices(calls{tt.handle}))
			conn := dial(t, r.grpcAddress)

			_ = callUnary(t, conn)
			_ = callStream(t, conn)
			require.NoError(t, r.stop(t))

			lines := rpcLines(logs)
			require.Len(t, lines, 2)
			for i, method := range []string{unaryMethod, streamMethod} {
				for _, want := range []string{"level=" + tt.level, "method=" + method, "code=" + tt.code, "duration="} {
					assert.Contains(t, lines[i], want)
				}
				assert.NotContains(t, lines[i], "secret detail")
			}
		})
	}
}

func TestServer_RequestLoggingIsOptIn(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, WithLogger(logs.logger()), WithServices(calls{func() error { return nil }}))
	require.NoError(t, callUnary(t, dial(t, r.grpcAddress)))
	require.NoError(t, r.stop(t))
	assert.Empty(t, rpcLines(logs))
}

// The line of a failed call has the original error when asked for, also when the
// mapper hides it from the client. The code and the level stay what they were.
func TestServer_RequestLogErrors(t *testing.T) {
	const private = "private_marker"
	mapped := []Option{WithRequestLogErrors(true), WithErrorMapper(ErrorMapperConfig{})}
	for _, tt := range []struct {
		name  string
		opts  []Option
		err   error
		level string
		want  bool
	}{
		{"mapped", mapped, errors.New(private), "ERROR", true},
		{"classified", mapped, errx.New(errx.NotFound, "missing", errx.Text(private)), "INFO", true},
		{"no mapper", []Option{WithRequestLogErrors(true)}, status.Error(codes.NotFound, private), "INFO", true},
		{"off", []Option{WithErrorMapper(ErrorMapperConfig{})}, errors.New(private), "ERROR", false},
		{"success", mapped, nil, "INFO", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := &logBuffer{}
			r := start(t, append(slices.Clip(tt.opts), WithLogger(logs.logger()), WithRequestLogging(true),
				WithServices(calls{func() error { return tt.err }}))...)
			conn := dial(t, r.grpcAddress)
			for _, err := range []error{callUnary(t, conn), callStream(t, conn)} {
				if tt.name == "mapped" {
					assert.NotContains(t, status.Convert(err).Message(), private)
				}
			}
			require.NoError(t, r.stop(t))

			lines := rpcLines(logs)
			require.Len(t, lines, 2)
			for _, line := range lines {
				assert.Contains(t, line, "level="+tt.level)
				assert.Equal(t, tt.want, strings.Contains(line, " error="), line)
				assert.Equal(t, tt.want, strings.Contains(line, private), line)
			}
		})
	}
}

// A budget that ends a call decides the answer, and the logs keep the error the
// handler returned after it: it says what the call was waiting for.
func TestServer_RequestLogErrorsKeepsALateError(t *testing.T) {
	const private = "private_marker"
	for name, tt := range map[string]struct {
		err  error
		code codes.Code
		opts func(hook func(error)) []Option
	}{
		"mapped": {errors.New(private), codes.Unavailable, func(hook func(error)) []Option {
			return []Option{WithErrorMapper(ErrorMapperConfig{Log: func(_ context.Context, _ string, err error, _ []string) { hook(err) }})}
		}},
		"status":    {status.Error(codes.NotFound, private), codes.DeadlineExceeded, func(func(error)) []Option { return nil }},
		"no mapper": {errors.New(private), codes.DeadlineExceeded, func(func(error)) []Option { return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			logs, hooked := &logBuffer{}, make(chan error, 1)
			r := start(t, append(tt.opts(func(err error) { hooked <- err }), WithLogger(logs.logger()),
				WithRequestLogging(true), WithRequestLogErrors(true), WithDeadlines(DeadlinePolicy{Unary: 20 * time.Millisecond}),
				WithServices(deadlineService{handle: func(ctx context.Context) error {
					<-ctx.Done()
					return tt.err
				}}))...)
			err := invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t))
			assert.Equal(t, tt.code, status.Code(err))
			assert.NotContains(t, err.Error(), private)
			require.NoError(t, r.stop(t))

			lines := rpcLines(logs)
			require.Len(t, lines, 1)
			assert.Contains(t, lines[0], "server budget exceeded: ")
			assert.Contains(t, lines[0], private)
			if name == "mapped" {
				err := receive(t, hooked)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.ErrorIs(t, err, tt.err)
			}
		})
	}
}

// An error whose text panics costs its own line and nothing else.
func TestServer_RequestLogErrorsSurvivesTheError(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, WithLogger(logs.logger()), WithRequestLogging(true), WithRequestLogErrors(true),
		WithErrorMapper(ErrorMapperConfig{}), WithServices(calls{func() error { return panickyError{} }}))
	assert.Equal(t, codes.Internal, status.Code(callUnary(t, dial(t, r.grpcAddress))))
	require.NoError(t, r.stop(t))
}

type panickyError struct{}

func (panickyError) Error() string { panic("text") }
