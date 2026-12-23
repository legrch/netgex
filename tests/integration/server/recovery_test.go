package server_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

const (
	unaryMethod  = "/netgex.test.Calls/Unary"
	streamMethod = "/netgex.test.Calls/Stream"
)

// calls is a hand-written gRPC service with one unary and one streaming method,
// both doing what the test tells them to.
type calls struct{ handle func() error }

func (c calls) RegisterGRPC(s *grpc.Server) {
	s.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Calls",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Unary",
			Handler: func(_ any, ctx context.Context, dec func(any) error, chain grpc.UnaryServerInterceptor) (any, error) {
				in := new(emptypb.Empty)
				if err := dec(in); err != nil {
					return nil, err
				}
				handler := func(context.Context, any) (any, error) { return new(emptypb.Empty), c.handle() }
				if chain == nil {
					return handler(ctx, in)
				}
				return chain(ctx, in, &grpc.UnaryServerInfo{FullMethod: unaryMethod}, handler)
			},
		}},
		Streams: []grpc.StreamDesc{{
			StreamName:    "Stream",
			ServerStreams: true,
			Handler:       func(any, grpc.ServerStream) error { return c.handle() },
		}},
	}, c)
}

func (calls) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

func dial(t *testing.T, address string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func callUnary(t *testing.T, conn *grpc.ClientConn) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Invoke(ctx, unaryMethod, new(emptypb.Empty), new(emptypb.Empty))
}

func callStream(t *testing.T, conn *grpc.ClientConn) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, streamMethod)
	require.NoError(t, err)
	require.NoError(t, stream.CloseSend())
	return stream.RecvMsg(new(emptypb.Empty))
}

// logBuffer collects what a server logs from its several goroutines.
type logBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

func (b *logBuffer) logger() *slog.Logger { return slog.New(slog.NewTextHandler(b, nil)) }

func assertRecovered(t *testing.T, err error) {
	t.Helper()
	st, ok := status.FromError(err)
	require.True(t, ok, "not a status: %v", err)
	assert.Equal(t, codes.Internal, st.Code())
	assert.Equal(t, "internal error", st.Message(), "the panic value must not reach the caller")
}

func TestServer_RecoversFromPanics(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, server.WithLogger(logs.logger()), server.WithServices(calls{func() error { panic("secret detail") }}))
	conn := dial(t, r.grpcAddress)

	_, before := get(t, r.metricsURL+"/metrics")
	for _, method := range []string{unaryMethod, streamMethod} {
		assert.Contains(t, before, `netgex_grpc_panics_total{method="`+method+`"} 0`)
	}

	assertRecovered(t, callUnary(t, conn))
	assertRecovered(t, callStream(t, conn))
	assertRecovered(t, callUnary(t, conn))

	_, metrics := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+unaryMethod+`"} 2`)
	assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+streamMethod+`"} 1`)
	for _, want := range []string{`msg="panic in interceptor or handler"`, "method=" + unaryMethod, `panic="secret detail"`, "stack="} {
		assert.Contains(t, logs.String(), want)
	}
	require.NoError(t, r.stop(t))
}

// A panic in an interceptor is recovered too, however the interceptor was
// installed, and replacing the interceptor list does not remove the protection.
func TestServer_RecoversFromPanicsInInterceptors(t *testing.T) {
	boom := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) { panic("boom") }
	ok := calls{func() error { return nil }}

	for name, option := range map[string]server.Option{
		"interceptor list": server.WithGRPCUnaryInterceptors(boom),
		"server option":    server.WithGRPCServerOptions(grpc.ChainUnaryInterceptor(boom)),
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, server.WithServices(ok), server.WithGRPCUnaryInterceptors(), option)
			assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))
			require.NoError(t, r.stop(t))
		})
	}
}

// The same holds for stream interceptors, which the unary test above does not
// reach.
func TestServer_RecoversFromPanicsInStreamInterceptors(t *testing.T) {
	boom := func(any, grpc.ServerStream, *grpc.StreamServerInfo, grpc.StreamHandler) error { panic("boom") }
	ok := calls{func() error { return nil }}

	for name, option := range map[string]server.Option{
		"interceptor list": server.WithGRPCStreamInterceptors(boom),
		"server option":    server.WithGRPCServerOptions(grpc.ChainStreamInterceptor(boom)),
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, server.WithServices(ok), server.WithGRPCStreamInterceptors(), option)
			assertRecovered(t, callStream(t, dial(t, r.grpcAddress)))
			require.NoError(t, r.stop(t))
		})
	}
}

// outcome is what an interceptor around the handler saw of one call.
type outcome struct {
	panicked any
	err      error
}

// An interceptor of the application's own, placed between the two recoveries,
// sees the Internal error of a handler's panic and never the panic itself. That
// is what makes a recovery or reporting interceptor of the application blind to
// handler panics, and the reason WithPanicHandler exists.
func TestServer_InterceptorsAroundTheHandlerSeeAnError(t *testing.T) {
	seen := make(chan outcome, 2)
	unary := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (resp any, err error) {
		defer func() { seen <- outcome{panicked: recover(), err: err} }()
		return next(ctx, req)
	}
	stream := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) (err error) {
		defer func() { seen <- outcome{panicked: recover(), err: err} }()
		return next(srv, ss)
	}
	r := start(t, server.WithServices(calls{func() error { panic("boom") }}),
		server.WithGRPCUnaryInterceptors(unary), server.WithGRPCStreamInterceptors(stream))
	conn := dial(t, r.grpcAddress)

	for name, call := range map[string]func(*testing.T, *grpc.ClientConn) error{"unary": callUnary, "stream": callStream} {
		assertRecovered(t, call(t, conn))
		got := testkit.Receive(t, seen)
		assert.Nil(t, got.panicked, name+": the interceptor saw the panic")
		assertRecovered(t, got.err)
	}
	require.NoError(t, r.stop(t))
}

// panics collects what a WithPanicHandler function is called with.
type panics struct {
	mu    sync.Mutex
	calls []string
}

func (p *panics) handle(_ context.Context, method string, value any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, method+": "+value.(string))
}

func (p *panics) got() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

// The panic handler runs once for every panic, whether it came from a unary or
// a streaming call, before the caller gets its answer.
func TestServer_PanicHandlerIsCalledOncePerPanic(t *testing.T) {
	p := &panics{}
	r := start(t, server.WithPanicHandler(p.handle), server.WithServices(calls{func() error { panic("boom") }}))
	conn := dial(t, r.grpcAddress)

	assertRecovered(t, callUnary(t, conn))
	assert.Equal(t, []string{unaryMethod + ": boom"}, p.got())

	assertRecovered(t, callStream(t, conn))
	assert.Equal(t, []string{unaryMethod + ": boom", streamMethod + ": boom"}, p.got())
	require.NoError(t, r.stop(t))
}

// A panic in an interceptor reaches the handler once too, and a handler that
// itself panics costs the call nothing.
func TestServer_PanicHandlerCoversInterceptorsAndSurvivesItself(t *testing.T) {
	boom := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		panic("in interceptor")
	}
	called := make(chan string, 4)
	r := start(t, server.WithServices(calls{func() error { return nil }}), server.WithGRPCUnaryInterceptors(boom),
		server.WithPanicHandler(func(_ context.Context, method string, _ any) {
			called <- method
			panic("the panic handler failed")
		}))

	assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))
	assert.Equal(t, unaryMethod, testkit.Receive(t, called))
	require.NoError(t, r.stop(t))
	assert.Empty(t, called, "called more than once")
}

// The panic handler's own failure is not silent: the record names the method
// and the new panic, and does not repeat the original value.
func TestServer_PanicHandlerFailureIsLogged(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, server.WithLogger(logs.logger()), server.WithServices(calls{func() error { panic("original") }}),
		server.WithPanicHandler(func(context.Context, string, any) { panic("the handler failed") }))

	assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))
	require.NoError(t, r.stop(t))

	for _, want := range []string{`msg="the panic handler panicked"`, "method=" + unaryMethod, `panic="the handler failed"`} {
		assert.Contains(t, logs.String(), want)
	}
}

func TestServer_RecoveryCanBeDisabled(t *testing.T) {
	// The interceptor recovers by itself, so the process survives; it only gets
	// the chance when netgex has not recovered first.
	reached := make(chan any, 1)
	own := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			reached <- recover()
			err = status.Error(codes.Aborted, "mine")
		}()
		return next(ctx, req)
	}
	r := start(t, server.WithRecovery(false),
		server.WithServices(calls{func() error { panic("boom") }}), server.WithGRPCUnaryInterceptors(own))

	assert.Equal(t, codes.Aborted, status.Code(callUnary(t, dial(t, r.grpcAddress))))
	assert.Equal(t, "boom", testkit.Receive(t, reached))
	require.NoError(t, r.stop(t))
}

// panickingLog is a log handler that panics on the records netgex writes about a
// call.
type panickingLog struct{ slog.Handler }

//nolint:gocritic // the slog.Handler interface takes the record by value
func (h panickingLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "rpc" || record.Message == "panic in interceptor or handler" {
		panic("the log handler failed")
	}
	return h.Handler.Handle(ctx, record)
}

// A broken log handler must not take the process down with it.
func TestServer_SurvivesAPanickingLogHandler(t *testing.T) {
	logger := slog.New(panickingLog{slog.NewTextHandler(io.Discard, nil)})

	t.Run("recovery record", func(t *testing.T) {
		r := start(t, server.WithLogger(logger), server.WithServices(calls{func() error { panic("boom") }}))
		conn := dial(t, r.grpcAddress)
		assertRecovered(t, callUnary(t, conn))
		assertRecovered(t, callStream(t, conn))
		require.NoError(t, r.stop(t))
	})

	t.Run("request record", func(t *testing.T) {
		r := start(t, server.WithLogger(logger), server.WithRequestLogging(true), server.WithServices(calls{func() error { return nil }}))
		conn := dial(t, r.grpcAddress)
		require.NoError(t, callUnary(t, conn))
		require.ErrorIs(t, callStream(t, conn), io.EOF, "the stream ends cleanly")
		require.NoError(t, r.stop(t))
	})
}

// poisoned is an error of the application whose methods panic when the receiver
// is nil, which it is when a function returns a typed nil pointer as an error.
type poisoned struct{ code codes.Code }

func (p *poisoned) Error() string              { return p.code.String() }
func (p *poisoned) GRPCStatus() *status.Status { return status.New(p.code, "poisoned") }

func noPoison() error {
	var p *poisoned
	return p
}

// Reading the code of an error is code of the application: with request logging
// on, a handler that returns a typed nil error whose GRPCStatus panics does not
// end the process, and the call gets codes.Internal.
func TestServer_RequestLoggingSurvivesAnErrorThatPanicsWhenRead(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(true),
		server.WithServices(calls{noPoison}))
	conn := dial(t, r.grpcAddress)

	assertRecovered(t, callUnary(t, conn))
	assertRecovered(t, callStream(t, conn))

	assert.Equal(t, 1, countLines(logs.String(), `msg=rpc`, "method="+unaryMethod, "code=Internal"))
	require.NoError(t, r.stop(t))
}

// stacks collects the stack PanicStack gives a panic handler.
type stacks struct {
	mu    sync.Mutex
	stack []string
}

func (s *stacks) handle(ctx context.Context, _ string, _ any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stack = append(s.stack, string(server.PanicStack(ctx)))
}

// A panic in a method of the error of a call, read after the call returned, is
// raised again by the recovery to be handled like any other, so the stack of the
// goroutine is the one of the recovery. The panic handler is given the stack of the
// panic itself.
func TestServer_PanicHandlerGetsTheStackOfAPanicWhileTheErrorIsRead(t *testing.T) {
	s := &stacks{}
	r := start(t, server.WithPanicHandler(s.handle), server.WithServices(calls{noPoison}))
	assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))
	require.NoError(t, r.stop(t))

	s.mu.Lock()
	defer s.mu.Unlock()
	require.Len(t, s.stack, 1)
	assert.Contains(t, s.stack[0], "(*poisoned).GRPCStatus", "the stack is not the one of the panic")
}

// Outside a panic handler there is no stack.
func TestPanicStack_IsNilOutsideAPanicHandler(t *testing.T) {
	assert.Nil(t, server.PanicStack(context.Background()))
}

// With request logging and telemetry off, as they are by default, the error of a
// handler is read by gRPC alone, after the whole chain, and a typed nil error
// whose GRPCStatus panics used to end the process. The recovery reads it first.
func TestServer_ErrorThatPanicsWhenReadIsAnsweredWithInternal(t *testing.T) {
	logs := &logBuffer{}
	r := start(t, server.WithLogger(logs.logger()), server.WithServices(calls{noPoison}))
	conn := dial(t, r.grpcAddress)

	assertRecovered(t, callUnary(t, conn))
	assertRecovered(t, callStream(t, conn))

	_, metrics := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+unaryMethod+`"} 1`)
	assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+streamMethod+`"} 1`)
	require.NoError(t, r.stop(t))
}

// The same for an interceptor of the application, which sits below the middle
// recovery, and for one passed as a server option, which only the outer one covers.
func TestServer_InterceptorsErrorsThatPanicWhenReadAreAnsweredWithInternal(t *testing.T) {
	poison := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		return nil, noPoison()
	}
	ok := calls{func() error { return nil }}

	for name, option := range map[string]server.Option{
		"interceptor list": server.WithGRPCUnaryInterceptors(poison),
		"server option":    server.WithGRPCServerOptions(grpc.ChainUnaryInterceptor(poison)),
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, server.WithServices(ok), server.WithGRPCUnaryInterceptors(), option)
			assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))
			require.NoError(t, r.stop(t))
		})
	}
}

// Errors of the application whose methods panic: gRPC calls Is, As, Unwrap and
// Error on the goroutine of the call when it answers, outside any chain, which
// ends the process, unless the error has been made into a status already.
type (
	panickingIs     struct{}
	panickingAs     struct{}
	panickingUnwrap struct{}
	panickingError  struct{}
)

func (panickingIs) Error() string     { return "is panics" }
func (panickingIs) Is(error) bool     { panic("Is") }
func (panickingAs) Error() string     { return "as panics" }
func (panickingAs) As(any) bool       { panic("As") }
func (panickingUnwrap) Error() string { return "unwrap panics" }
func (panickingUnwrap) Unwrap() error { panic("Unwrap") }
func (panickingError) Error() string  { panic("Error") }

// Whatever method of a returned error panics, and whatever of them gRPC would
// have called, the call is answered with codes.Internal, counted and logged, and
// the server goes on: with logging and telemetry off, as they are by default, the
// error is read by nothing but gRPC after the chain.
func TestServer_ErrorsThatPanicWhenReadAreAnsweredWithInternal(t *testing.T) {
	for name, failure := range map[string]error{
		"typed nil with GRPCStatus": noPoison(),
		"Is":                        panickingIs{},
		"As":                        panickingAs{},
		"wrapping As":               fmt.Errorf("call: %w", panickingAs{}),
		"wrapping Is":               fmt.Errorf("call: %w", panickingIs{}),
		"Unwrap":                    panickingUnwrap{},
		"Error":                     panickingError{},
		"wrapping Unwrap":           fmt.Errorf("call: %w", panickingUnwrap{}),
		"typed nil in a chain":      fmt.Errorf("call: %w", noPoison()),
	} {
		t.Run(name, func(t *testing.T) {
			logs := &logBuffer{}
			r := start(t, server.WithLogger(logs.logger()), server.WithServices(calls{func() error { return failure }}))
			conn := dial(t, r.grpcAddress)

			assertRecovered(t, callUnary(t, conn))
			assertRecovered(t, callStream(t, conn))
			assertRecovered(t, callUnary(t, conn)) // the server is still there

			_, metrics := get(t, r.metricsURL+"/metrics")
			assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+unaryMethod+`"} 2`)
			assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+streamMethod+`"} 1`)
			assert.Contains(t, logs.String(), `msg="panic in interceptor or handler"`)
			require.NoError(t, r.stop(t))
		})
	}
}

// A handler's error is answered as gRPC would have answered it: the recovery
// makes it a status error itself, and the code, the message and the details are
// the ones the server gives without any recovery.
func TestServer_ErrorsAreAnsweredAsGRPCAnswersThem(t *testing.T) {
	withDetails, err := status.New(codes.FailedPrecondition, "not yet").WithDetails(wrapperspb.String("detail"))
	require.NoError(t, err)
	failure := new(atomic.Value) // of struct{ err error }
	set := func(err error) { failure.Store(struct{ err error }{err}) }
	handle := func() error { return failure.Load().(struct{ err error }).err }

	recovering := start(t, server.WithServices(calls{handle}))
	plain := start(t, server.WithRecovery(false), server.WithServices(calls{handle}))

	for name, returned := range map[string]error{
		"plain":                     errors.New("boom"),
		"status":                    status.Error(codes.NotFound, "no such thing"),
		"status with details":       withDetails.Err(),
		"wrapped status":            fmt.Errorf("call: %w", status.Error(codes.PermissionDenied, "no")),
		"canceled":                  context.Canceled,
		"deadline exceeded":         context.DeadlineExceeded,
		"wrapped canceled":          fmt.Errorf("call: %w", context.Canceled),
		"wrapped deadline exceeded": fmt.Errorf("call: %w", context.DeadlineExceeded),
		"joined":                    errors.Join(errors.New("a"), errors.New("b")),
		"canceled status":           status.Error(codes.Canceled, "gone"),
		"no error":                  nil,
	} {
		t.Run(name, func(t *testing.T) {
			set(returned)
			for call, invoke := range map[string]func(*testing.T, *grpc.ClientConn) error{"unary": callUnary, "stream": callStream} {
				want := status.Convert(invoke(t, dial(t, plain.grpcAddress)))
				got := status.Convert(invoke(t, dial(t, recovering.grpcAddress)))

				assert.Equal(t, want.Code(), got.Code(), call+": code")
				assert.Equal(t, want.Message(), got.Message(), call+": message")
				assert.True(t, proto.Equal(want.Proto(), got.Proto()), "%s: the status differs: %v != %v", call, want.Proto(), got.Proto())
			}
		})
	}
	require.NoError(t, recovering.stop(t))
	require.NoError(t, plain.stop(t))
}

// The interceptors of the application see the error the handler returned, not a
// status made of it: one that maps the errors of the domain to codes must still
// find them.
func TestServer_ApplicationInterceptorsSeeTheErrorTheHandlerReturned(t *testing.T) {
	errNoSuchThing := errors.New("no such thing")
	mapping := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		if errors.Is(err, errNoSuchThing) {
			return nil, status.Error(codes.NotFound, "mapped")
		}
		return resp, err
	}
	r := start(t, server.WithServices(calls{func() error { return fmt.Errorf("lookup: %w", errNoSuchThing) }}),
		server.WithGRPCUnaryInterceptors(mapping))

	err := callUnary(t, dial(t, r.grpcAddress))

	assert.Equal(t, codes.NotFound, status.Code(err))
	assert.Equal(t, "mapped", status.Convert(err).Message())
	require.NoError(t, r.stop(t))
}

// The interceptors that stand outside the chain, the single grpc.UnaryInterceptor
// and grpc.StreamInterceptor server options, and the stats handlers, still find
// the errors of the application in what a call returns: gRPC takes the status of
// it by type, from the error the outer recovery returns, which also wraps the
// original.
func TestServer_SingleServerOptionInterceptorsSeeTheErrorTheHandlerReturned(t *testing.T) {
	errNoSuchThing := errors.New("no such thing")
	mapping := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		if errors.Is(err, errNoSuchThing) {
			return nil, status.Error(codes.NotFound, "mapped")
		}
		return resp, err
	}
	mappingStream := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		err := next(srv, ss)
		if errors.Is(err, errNoSuchThing) {
			return status.Error(codes.NotFound, "mapped")
		}
		return err
	}
	r := start(t, server.WithServices(calls{func() error { return fmt.Errorf("lookup: %w", errNoSuchThing) }}),
		server.WithGRPCServerOptions(grpc.UnaryInterceptor(mapping), grpc.StreamInterceptor(mappingStream)))
	conn := dial(t, r.grpcAddress)

	for name, call := range map[string]func(*testing.T, *grpc.ClientConn) error{"unary": callUnary, "stream": callStream} {
		err := call(t, conn)
		assert.Equal(t, codes.NotFound, status.Code(err), name)
		assert.Equal(t, "mapped", status.Convert(err).Message(), name)
	}
	require.NoError(t, r.stop(t))
}

// An error whose status is the one the caller gets, wrapped around the original:
// what the application's interceptors outside the chain read is both.
func TestServer_AnsweredErrorCarriesTheStatusAndTheOriginal(t *testing.T) {
	original := fmt.Errorf("lookup: %w", context.Canceled)
	seen := make(chan error, 1)
	outside := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		seen <- err
		return resp, err
	}
	r := start(t, server.WithServices(calls{func() error { return original }}), server.WithGRPCServerOptions(grpc.UnaryInterceptor(outside)))

	err := callUnary(t, dial(t, r.grpcAddress))
	got := testkit.Receive(t, seen)

	assert.Equal(t, codes.Canceled, status.Code(err))
	assert.Equal(t, codes.Canceled, status.Code(got), "the status of the answered error")
	require.ErrorIs(t, got, original, "the original is behind it")
	assert.Equal(t, status.Convert(err).Err().Error(), got.Error(), "the text is that of the status")
	require.NoError(t, r.stop(t))
}

// domainError is an error of the application that wraps itself and counts the
// times its chain is walked.
type domainError struct{ walks *atomic.Int32 }

func (domainError) Error() string { return "domain" }
func (d domainError) Unwrap() error {
	d.walks.Add(1)
	return d
}

// The recoveries that stand before the interceptors of the application look at the
// error itself, never at its chain: an interceptor that translates the errors of
// its domain by a type assertion gets the error as the handler returned it, even
// when the chain of it has no end, and nothing has walked it by then.
func TestServer_InnerRecoveriesDoNotWalkTheChainOfAnError(t *testing.T) {
	walks := new(atomic.Int32)
	failure := domainError{walks}
	var seen atomic.Int32
	seen.Store(-1)
	translate := func(err error) error {
		seen.Store(walks.Load())
		if _, ok := err.(domainError); ok {
			return status.Error(codes.NotFound, "translated")
		}
		return err
	}
	unary := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		return resp, translate(err)
	}
	stream := func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		return translate(next(srv, ss))
	}
	r := start(t, server.WithServices(calls{func() error { return failure }}),
		server.WithGRPCUnaryInterceptors(unary), server.WithGRPCStreamInterceptors(stream))
	conn := dial(t, r.grpcAddress)

	for name, call := range map[string]func(*testing.T, *grpc.ClientConn) error{"unary": callUnary, "stream": callStream} {
		walks.Store(0)
		seen.Store(-1)

		err := call(t, conn)

		assert.Equal(t, codes.NotFound, status.Code(err), name)
		assert.Equal(t, int32(0), seen.Load(), "%s: the chain was walked before the interceptor of the application", name)
	}
	require.NoError(t, r.stop(t))
}

// An error that panics when its chain is read is one panic of the call, counted
// once and given to the application's handler once, whether request logging is on
// or off: only the recovery at the outer end reads the error, and logging and
// telemetry are told the result.
func TestServer_PanicWhenReadIsCountedOnceWithRequestLoggingOnAndOff(t *testing.T) {
	for name, failure := range map[string]error{"Error": panickingError{}, "Unwrap": panickingUnwrap{}} {
		for logging, enabled := range map[string]bool{"logging on": true, "logging off": false} {
			t.Run(name+" "+logging, func(t *testing.T) {
				logs, p := &logBuffer{}, &panics{}
				r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(enabled), server.WithPanicHandler(p.handle),
					server.WithServices(calls{func() error { return failure }}))

				assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))

				_, metrics := get(t, r.metricsURL+"/metrics")
				assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+unaryMethod+`"} 1`)
				assert.Len(t, p.got(), 1, "the panic handler was not called once")
				if enabled {
					assert.Equal(t, 1, countLines(logs.String(), `msg=rpc`, "method="+unaryMethod, "code=Internal"))
				}
				require.NoError(t, r.stop(t))
			})
		}
	}
}

// flaky is an error that cannot be compared (it is a slice), whose chain can be read
// once: the first read panics, and the next ones find a status that the first one
// did not.
type flaky []*atomic.Int32

func (flaky) Error() string { return "flaky" }
func (f flaky) Unwrap() error {
	if f[0].Add(1) == 1 {
		panic("the first read")
	}
	return status.Error(codes.NotFound, "the second read")
}

// The error of a call is read once, by the recovery at the outer end, and logging
// and telemetry are told what it found: the code on the wire, in the log and in the
// metrics are one, and the panic of the reading is counted and given to the handler
// once. The error is not comparable, so nothing can tell it from another by identity.
func TestServer_ErrorIsReadOncePerCall(t *testing.T) {
	for logging, enabled := range map[string]bool{"logging on": true, "logging off": false} {
		t.Run(logging, func(t *testing.T) {
			reads, logs, p := new(atomic.Int32), &logBuffer{}, &panics{}
			r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(enabled), server.WithPanicHandler(p.handle),
				server.WithMetricsBackend("prometheus", ""),
				server.WithServices(calls{func() error { return flaky{reads} }}))

			assertRecovered(t, callUnary(t, dial(t, r.grpcAddress)))

			_, metrics := get(t, r.metricsURL+"/metrics")
			assert.Contains(t, metrics, `netgex_grpc_panics_total{method="`+unaryMethod+`"} 1`)
			assert.Contains(t, metrics, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="Internal"} 1`)
			assert.NotContains(t, metrics, `status="NotFound"`, "a later read was given to the telemetry")
			assert.Len(t, p.got(), 1, "the panic handler was not called once")
			assert.EqualValues(t, 1, reads.Load(), "the chain of the error was read more than once")
			if enabled {
				assert.Equal(t, 1, countLines(logs.String(), `msg=rpc`, "method="+unaryMethod, "code=Internal"))
			}
			require.NoError(t, r.stop(t))
		})
	}
}

// An interceptor may change the error between the layers: one passed as a server
// option stands outside request logging and telemetry, which see the error of the
// handler. The error is read once, where the call is answered, so the wire, the log
// and the metrics agree on what the last interceptor returned.
func TestServer_InterceptorChangingTheErrorAgreesOnTheWireTheLogAndTheMetrics(t *testing.T) {
	changing := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		if err != nil {
			return resp, status.Error(codes.PermissionDenied, "changed")
		}
		return resp, nil
	}
	logs := &logBuffer{}
	r := start(t, server.WithLogger(logs.logger()), server.WithRequestLogging(true), server.WithMetricsBackend("prometheus", ""),
		server.WithGRPCServerOptions(grpc.ChainUnaryInterceptor(changing)),
		server.WithServices(calls{func() error { return status.Error(codes.NotFound, "original") }}))

	err := callUnary(t, dial(t, r.grpcAddress))

	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	_, metrics := get(t, r.metricsURL+"/metrics")
	assert.Contains(t, metrics, `netgex_grpc_requests_total{method="`+unaryMethod+`",status="PermissionDenied"} 1`)
	assert.NotContains(t, metrics, `status="NotFound"`)
	assert.Equal(t, 1, countLines(logs.String(), `msg=rpc`, "method="+unaryMethod, "code=PermissionDenied"))
	require.NoError(t, r.stop(t))
}

type mappedIdentityObservation struct {
	isOriginal bool
	isCause    bool
	asOriginal bool
	publicText bool
	errText    string
}

func TestServer_OuterInterceptorsRetainIdentityAfterMapping(t *testing.T) {
	const private = "private-mapped-cause"
	cause := errors.New(private)
	definition := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	original := definition.Cause(cause)
	seen := make(chan mappedIdentityObservation, 2)
	record := func(err error) {
		var occurrence *errx.Error
		asOriginal := errors.As(err, &occurrence) && occurrence == original
		seen <- mappedIdentityObservation{
			isOriginal: errors.Is(err, original),
			isCause:    errors.Is(err, cause),
			asOriginal: asOriginal,
			publicText: strings.Contains(err.Error(), definition.Message()) && !strings.Contains(err.Error(), private),
			errText:    err.Error(),
		}
	}
	outerUnary := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		record(err)
		return resp, err
	}
	outerStream := func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		err := next(srv, stream)
		record(err)
		return err
	}
	r := start(t,
		server.WithServices(calls{func() error { return original }}),
		server.WithErrorMapper(server.ErrorMapperConfig{}),
		server.WithGRPCServerOptions(grpc.UnaryInterceptor(outerUnary), grpc.StreamInterceptor(outerStream)),
	)
	conn := dial(t, r.grpcAddress)

	for name, call := range map[string]func(*testing.T, *grpc.ClientConn) error{"unary": callUnary, "stream": callStream} {
		clientErr := call(t, conn)
		assert.Equal(t, codes.NotFound, status.Code(clientErr), name+": mapped code reached the client")
		assert.Equal(t, definition.Message(), status.Convert(clientErr).Message(), name+": mapped text reached the client")
		observed := testkit.Receive(t, seen)
		assert.True(t, observed.isOriginal, name+": errors.Is lost the original occurrence")
		assert.True(t, observed.isCause, name+": errors.Is lost the original cause")
		assert.True(t, observed.asOriginal, name+": errors.As lost the original occurrence")
		assert.True(t, observed.publicText, name+": the wrapper exposed private text: %s", observed.errText)
	}
	require.NoError(t, r.stop(t))
}
