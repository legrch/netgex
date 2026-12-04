package grpc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// stubborn is a streaming handler that ignores its context.
type stubborn struct{ entered, release chan struct{} }

func (h stubborn) register(s *grpc.Server) {
	s.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Stubborn",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "Hang",
			ServerStreams: true,
			Handler: func(any, grpc.ServerStream) error {
				close(h.entered)
				<-h.release
				return nil
			},
		}},
	}, h)
}

// runStubborn serves a call that never ends and returns once it is running.
func runStubborn(t *testing.T, closeTimeout time.Duration) (*Server, *grpc.ClientConn) {
	t.Helper()
	h := stubborn{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(h.release) })

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), closeTimeout, address)
	require.NoError(t, s.PreRun(context.Background()))
	h.register(s.server)
	go func() { _ = s.Run(context.Background()) }()

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	_, err = conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, "/netgex.test.Stubborn/Hang",
		grpc.WaitForReady(true))
	require.NoError(t, err)
	select {
	case <-h.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not reach the handler")
	}
	return s, conn
}

func assertReturns(t *testing.T, within time.Duration, shutdown func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- shutdown() }()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(within):
		t.Fatal("Shutdown did not return")
	}
}

func TestServer_ShutdownKeepsItsOwnDrainPeriod(t *testing.T) {
	s, _ := runStubborn(t, 500*time.Millisecond)
	expired, cancel := context.WithCancel(context.Background())
	cancel()

	began := time.Now()
	assertReturns(t, 5*time.Second, func() error { return s.Shutdown(expired) })
	assert.GreaterOrEqual(t, time.Since(began), 500*time.Millisecond, "the drain period was cut short")
}

// With the client gone, GracefulStop waits for the handler while holding the
// lock a forced stop needs.
func TestServer_ShutdownLeavesAStubbornHandlerBehind(t *testing.T) {
	s, conn := runStubborn(t, 500*time.Millisecond)
	require.NoError(t, conn.Close())
	time.Sleep(100 * time.Millisecond)
	assertReturns(t, 5*time.Second, func() error { return s.Shutdown(context.Background()) })
}

// counted is a unary method and a streaming method that count how often they run.
type counted struct{ runs chan struct{} }

func (h counted) register(s *grpc.Server) {
	s.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Counted",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Do",
			Handler: func(_ any, ctx context.Context, decode func(any) error,
				intercept grpc.UnaryServerInterceptor) (any, error) {
				request := &emptypb.Empty{}
				if err := decode(request); err != nil {
					return nil, err
				}
				handler := func(context.Context, any) (any, error) {
					h.runs <- struct{}{}
					return &emptypb.Empty{}, nil
				}
				if intercept == nil {
					return handler(ctx, request)
				}
				return intercept(ctx, request, &grpc.UnaryServerInfo{FullMethod: "/netgex.test.Counted/Do"}, handler)
			},
		}},
		Streams: []grpc.StreamDesc{{
			StreamName:    "Watch",
			ServerStreams: true,
			Handler: func(any, grpc.ServerStream) error {
				h.runs <- struct{}{}
				return nil
			},
		}},
	}, h)
}

// A connection that never finishes its handshake keeps gRPC from stopping, even
// by force. No call, unary or streaming, may reach a handler once Shutdown has
// returned.
func TestServer_NoCallRunsAfterShutdown(t *testing.T) {
	for name, call := range map[string]func(context.Context, *grpc.ClientConn) error{
		"unary": func(ctx context.Context, conn *grpc.ClientConn) error {
			return conn.Invoke(ctx, "/netgex.test.Counted/Do", &emptypb.Empty{}, &emptypb.Empty{}, grpc.WaitForReady(true))
		},
		"stream": func(ctx context.Context, conn *grpc.ClientConn) error {
			stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, "/netgex.test.Counted/Watch",
				grpc.WaitForReady(true))
			if err != nil {
				return err
			}
			if err := stream.CloseSend(); err != nil {
				return err
			}
			if err := stream.RecvMsg(&emptypb.Empty{}); err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := counted{runs: make(chan struct{}, 10)}
			l, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			address := l.Addr().String()
			require.NoError(t, l.Close())

			s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), 300*time.Millisecond, address)
			require.NoError(t, s.PreRun(context.Background()))
			h.register(s.server)
			go func() { _ = s.Run(context.Background()) }()

			conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			do := func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				return call(ctx, conn)
			}
			require.NoError(t, do())

			silent, err := net.Dial("tcp", address)
			require.NoError(t, err)
			t.Cleanup(func() { _ = silent.Close() })
			time.Sleep(100 * time.Millisecond)

			assertReturns(t, 5*time.Second, func() error { return s.Shutdown(context.Background()) })

			assert.Equal(t, codes.Unavailable, status.Code(do()))
			assert.Len(t, h.runs, 1, "a call ran after Shutdown returned")
		})
	}
}

// refuse may be called from several goroutines at once, and again after it has
// done its work: closing the channel twice would panic.
func TestServer_RefuseIsSafeToRepeat(t *testing.T) {
	for range 200 {
		s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, "127.0.0.1:0")

		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				s.refuse()
			}()
		}
		close(start)
		wg.Wait()

		assert.NotPanics(t, s.refuse)
		assert.True(t, s.refused())
	}
}

// A refused call never reaches the handler, whether it is unary or a stream, and
// a call made before the refusal does.
func TestServer_RefusalCoversUnaryAndStreams(t *testing.T) {
	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, "127.0.0.1:0")
	runs := 0

	_, err := s.refuseUnary(context.Background(), nil, nil, func(context.Context, any) (any, error) { runs++; return nil, nil })
	require.NoError(t, err)
	require.NoError(t, s.refuseStream(nil, nil, nil, func(any, grpc.ServerStream) error { runs++; return nil }))
	require.Equal(t, 2, runs)

	s.refuse()

	_, err = s.refuseUnary(context.Background(), nil, nil, func(context.Context, any) (any, error) { runs++; return nil, nil })
	assert.Equal(t, codes.Unavailable, status.Code(err))
	err = s.refuseStream(nil, nil, nil, func(any, grpc.ServerStream) error { runs++; return nil })
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, 2, runs, "a refused call reached its handler")
}
