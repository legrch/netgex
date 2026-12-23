package server_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

const (
	deadlockChild = "NETGEX_DEADLOCK_CHILD"
	deadlockMode  = "NETGEX_DEADLOCK_MODE"
)

// The global logging backend makes the logger of the server the default logger of
// the process. slog redirects the log package into the default logger when its
// handler is not slog's own, so a handler that writes through the log package, as
// the one of an application that never configured one does, would be called by the
// log package that it is called from, on the same goroutine, and wait for a lock
// that it holds. The server must publish a logger that does not do that: it starts
// and stops, and the process logs through both packages afterwards. Each case runs
// in a process of its own, with a deadline.
func TestServer_GlobalLoggingBackendDoesNotDeadlockTheLogPackage(t *testing.T) {
	for _, mode := range []string{"no_logger", "default_logger"} {
		t.Run(mode, func(t *testing.T) {
			if os.Getenv(deadlockChild) == "" {
				cmd := exec.Command(os.Args[0], "-test.run=^TestServer_GlobalLoggingBackendDoesNotDeadlockTheLogPackage$/^"+mode+"$",
					"-test.count=1", "-test.v", "-test.timeout=60s")
				cmd.Env = append(os.Environ(), deadlockChild+"=1", deadlockMode+"="+mode)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				passed := "--- PASS: TestServer_GlobalLoggingBackendDoesNotDeadlockTheLogPackage/" + mode
				assert.Contains(t, string(out), passed, "the child did not run the test")
				return
			}

			// Nothing here is restored: the process is this test's own
			log.SetOutput(&logBuffer{})
			opts := []server.Option{
				globalLogging(),
				server.WithGRPCAddress(testkit.FreeAddress(t)),
				server.WithHTTPAddress(testkit.FreeAddress(t)),
				server.WithMetricsAddress(testkit.FreeAddress(t)),
				server.WithPprofAddress(testkit.FreeAddress(t)),
				server.WithCloseTimeout(2 * time.Second),
				server.WithTelemetry(),
			}
			if mode == "default_logger" {
				opts = append(opts, server.WithLogger(slog.Default()))
			}
			srv := server.NewServer(opts...)

			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				err := srv.Run(ctx)
				log.Print("through the log package")
				slog.Info("through slog")
				done <- err
			}()

			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(15 * time.Second):
				t.Fatal("the server, or the log package after it, is deadlocked")
			}
		})
	}
}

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
			r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(true), server.WithServices(calls{tt.handle}))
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
	r := start(t, server.WithLogger(logs.logger()), server.WithServices(calls{func() error { return nil }}))
	require.NoError(t, callUnary(t, dial(t, r.grpcAddress)))
	require.NoError(t, r.stop(t))
	assert.Empty(t, rpcLines(logs))
}

// The line of a failed call has the original error when asked for, also when the
// mapper hides it from the client. The code and the level stay what they were.
func TestServer_RequestLogErrors(t *testing.T) {
	const private = "private_marker"
	mapped := []server.Option{server.WithRequestLogErrors(true), server.WithErrorMapper(server.ErrorMapperConfig{})}
	quiet := append(slices.Clip(mapped), server.WithRequestLogRefusals(false))
	quietUnmapped := []server.Option{server.WithRequestLogErrors(true), server.WithRequestLogRefusals(false)}
	classified := errx.New(errx.NotFound, "missing", errx.Text("missing"))
	for _, tt := range []struct {
		name  string
		opts  []server.Option
		err   error
		level string
		want  bool
	}{
		{"mapped", mapped, errors.New(private), "ERROR", true},
		{"classified", mapped, errx.New(errx.NotFound, "missing", errx.Text(private)), "INFO", true},
		{"no mapper", []server.Option{server.WithRequestLogErrors(true)}, status.Error(codes.NotFound, private), "INFO", true},
		{"refusal", mapped, status.Error(codes.NotFound, private), "INFO", true},
		{"refusal left out", quiet, status.Error(codes.NotFound, private), "INFO", false},
		{"refusal left out without a mapper", quietUnmapped, status.Error(codes.NotFound, private), "INFO", false},
		{"outage", quiet, status.Error(codes.Unavailable, private), "ERROR", true},
		{"wrapped status", quiet, fmt.Errorf("op: %w", status.Error(codes.NotFound, private)), "ERROR", true},
		{"wrapped status without a mapper", quietUnmapped, fmt.Errorf(private+": %w", status.Error(codes.NotFound, "missing")), "INFO", true},
		{"no status", quiet, noStatusError{text: private, wrapped: classified}, "INFO", true},
		{"no status without a mapper", quietUnmapped, noStatusError{text: private, wrapped: context.Canceled}, "INFO", true},
		{"classified, refusals left out", quiet, errx.New(errx.NotFound, "missing", errx.Text(private)), "INFO", true},
		{"off", []server.Option{server.WithErrorMapper(server.ErrorMapperConfig{})}, errors.New(private), "ERROR", false},
		{"success", mapped, nil, "INFO", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := &logBuffer{}
			r := start(t, append(slices.Clip(tt.opts), server.WithLogger(logs.logger()), server.WithRequestLogging(true),
				server.WithServices(calls{func() error { return tt.err }}))...)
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
		opts func(hook func(error)) []server.Option
	}{
		"mapped": {errors.New(private), codes.Unavailable, func(hook func(error)) []server.Option {
			return []server.Option{server.WithErrorMapper(server.ErrorMapperConfig{
				Log: func(_ context.Context, _ string, err error, _ []string) { hook(err) },
			})}
		}},
		"status":    {status.Error(codes.NotFound, private), codes.DeadlineExceeded, func(func(error)) []server.Option { return nil }},
		"no mapper": {errors.New(private), codes.DeadlineExceeded, func(func(error)) []server.Option { return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			logs, hooked := &logBuffer{}, make(chan error, 1)
			r := start(t, append(tt.opts(func(err error) { hooked <- err }), server.WithLogger(logs.logger()),
				server.WithRequestLogging(true), server.WithRequestLogErrors(true),
				server.WithDeadlines(server.DeadlinePolicy{Unary: 20 * time.Millisecond}),
				server.WithServices(deadlineService{handle: func(ctx context.Context) error {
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
				assert.Equal(t, context.DeadlineExceeded, testkit.Receive(t, hooked), "applications compare it with ==")
			}
		})
	}
}

// Of the errors returned after the budget, only one that has a status is a refusal.
// Whether it has one is asked once.
func TestServer_RequestLogRefusalsAfterTheBudget(t *testing.T) {
	const private = "private_marker"
	reads := new(atomic.Int32)
	for _, tt := range []struct {
		name string
		keep bool
		err  error
		want bool
	}{
		{"refusal", false, status.Error(codes.NotFound, private), false},
		{"kept refusal", true, status.Error(codes.NotFound, private), false},
		{"no status", false, noStatusError{text: private, reads: reads}, true},
		{"no status, statuses kept", true, noStatusError{text: private, reads: reads}, true},
		{"plain", true, errors.New(private), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reads.Store(0)
			logs := &logBuffer{}
			r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(true),
				server.WithRequestLogErrors(true), server.WithRequestLogRefusals(false),
				server.WithDeadlines(server.DeadlinePolicy{Unary: 20 * time.Millisecond, KeepStatus: tt.keep}),
				server.WithServices(deadlineService{handle: func(ctx context.Context) error {
					<-ctx.Done()
					return tt.err
				}}))
			require.Error(t, invokeDeadlineUnary(t, dial(t, r.grpcAddress), deadlineTestCallContext(t)))
			require.NoError(t, r.stop(t))

			lines := rpcLines(logs)
			require.Len(t, lines, 1)
			assert.Contains(t, lines[0], "level=INFO")
			assert.Equal(t, tt.want, strings.Contains(lines[0], private), lines[0])
			assert.LessOrEqual(t, reads.Load(), int32(1), "the status was read again")
		})
	}
}

// An error whose text panics costs its own line and nothing else.
func TestServer_RequestLogErrorsSurvivesTheError(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(true), server.WithRequestLogErrors(true),
		server.WithErrorMapper(server.ErrorMapperConfig{}), server.WithServices(calls{func() error { return panickyError{} }}))
	assert.Equal(t, codes.Internal, status.Code(callUnary(t, dial(t, r.grpcAddress))))
	require.NoError(t, r.stop(t))
}

type panickyError struct{}

func (panickyError) Error() string { panic("text") }
