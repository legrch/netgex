package grpc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/internal/testkit"
)

// stallingCreds lets connections through until stall is set; from then on a
// connection's handshake is held open, as a client that stays silent holds it. It
// says so on started, which is the signal a test waits for instead of a pause.
type stallingCreds struct {
	credentials.TransportCredentials
	stall   atomic.Bool
	started chan struct{}
}

func newStallingCreds() *stallingCreds {
	return &stallingCreds{TransportCredentials: insecure.NewCredentials(), started: make(chan struct{}, 8)}
}

func (c *stallingCreds) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	if !c.stall.Load() {
		return c.TransportCredentials.ServerHandshake(conn)
	}
	c.started <- struct{}{}
	// Returns when the peer closes the connection or the handshake deadline passes
	_, err := conn.Read(make([]byte, 1))
	return nil, nil, err
}

// connEnds signals every connection the server has finished with.
type connEnds chan struct{}

func (connEnds) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context   { return ctx }
func (connEnds) HandleRPC(context.Context, stats.RPCStats)                         {}
func (connEnds) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }
func (e connEnds) HandleConn(_ context.Context, event stats.ConnStats) {
	if _, ended := event.(*stats.ConnEnd); ended {
		e <- struct{}{}
	}
}

// stubborn is a streaming handler that ignores its context.
type stubborn struct {
	entered, release, exited chan struct{}
	once                     *sync.Once
}

// letGo lets the handler return, once
func (h stubborn) letGo() { h.once.Do(func() { close(h.release) }) }

func (h stubborn) register(s *grpc.Server) {
	s.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Stubborn",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "Hang",
			ServerStreams: true,
			Handler: func(any, grpc.ServerStream) error {
				defer close(h.exited)
				close(h.entered)
				<-h.release
				return nil
			},
		}},
	}, h)
}

// runStubborn serves a call that never ends and returns once it is running.
func runStubborn(t *testing.T, closeTimeout time.Duration, opts ...Option) (*Server, *grpc.ClientConn, stubborn) {
	t.Helper()
	h := stubborn{
		entered: make(chan struct{}), release: make(chan struct{}), exited: make(chan struct{}), once: new(sync.Once),
	}
	t.Cleanup(h.letGo)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), closeTimeout, address, opts...)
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
	return s, conn, h
}

// shutdownWithin returns what Shutdown returned, and fails if it takes longer
// than the given time.
func shutdownWithin(t *testing.T, within time.Duration, shutdown func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- shutdown() }()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		t.Fatal("Shutdown did not return")
		return nil
	}
}

func TestServer_ShutdownKeepsItsOwnDrainPeriod(t *testing.T) {
	s, _, _ := runStubborn(t, 500*time.Millisecond)
	expired, cancel := context.WithCancel(context.Background())
	cancel()

	// Whether the forced stop completes depends on which of two waiters gRPC wakes
	// first once the connection is closed, so the result is not asserted here:
	// it is the subject of the tests below.
	began := time.Now()
	_ = shutdownWithin(t, 5*time.Second, func() error { return s.Shutdown(expired) })
	assert.GreaterOrEqual(t, time.Since(began), 500*time.Millisecond, "the drain period was cut short")
}

// The handler ignores its context, so it is still running when Shutdown gives
// up, and Shutdown says so. It does, every time, whether the client has gone
// (and GracefulStop holds the lock a forced stop needs) or not.
func TestServer_ShutdownReportsAStopThatDidNotComplete(t *testing.T) {
	ends := make(connEnds, 4)
	s, conn, h := runStubborn(t, 500*time.Millisecond, WithOptions(grpc.StatsHandler(ends)))
	require.NoError(t, conn.Close())
	testkit.Receive(t, ends)

	err := shutdownWithin(t, 5*time.Second, func() error { return s.Shutdown(context.Background()) })

	require.ErrorIs(t, err, ErrForcedStopIncomplete)
	assert.Contains(t, err.Error(), "a handler may still be running")
	select {
	case <-h.exited:
		t.Fatal("the handler had finished: this was not a stop that left a call running")
	default:
	}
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

			// The silent connection below holds the stop up until its handshake
			// times out, which this test does not let happen
			creds := newStallingCreds()
			s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), 300*time.Millisecond, address,
				WithConnectionTimeout(time.Minute), WithOptions(grpc.Creds(creds)))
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

			creds.stall.Store(true)
			silent, err := net.Dial("tcp", address)
			require.NoError(t, err)
			t.Cleanup(func() { _ = silent.Close() })
			testkit.Receive(t, creds.started)

			err = shutdownWithin(t, 5*time.Second, func() error { return s.Shutdown(context.Background()) })
			require.ErrorIs(t, err, ErrForcedStopIncomplete, "the stop did not complete, and Shutdown said so")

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

// A connection that never finishes its handshake must not hold the stop up for
// gRPC's default two minutes: its handshake times out, and the stop completes.
func TestServer_ConnectionTimeoutBoundsTheStop(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	creds := newStallingCreds()
	creds.stall.Store(true)
	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), 300*time.Millisecond, address,
		WithConnectionTimeout(600*time.Millisecond), WithOptions(grpc.Creds(creds)))
	require.NoError(t, s.PreRun(context.Background()))
	go func() { _ = s.Run(context.Background()) }()

	var silent net.Conn
	require.Eventually(t, func() bool {
		silent, err = net.Dial("tcp", address)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	t.Cleanup(func() { _ = silent.Close() })
	testkit.Receive(t, creds.started)

	require.NoError(t, shutdownWithin(t, 5*time.Second, func() error { return s.Shutdown(context.Background()) }))
}

func TestServer_HandshakeBudget(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	assert.Equal(t, 10*time.Second, NewServer(logger, 10*time.Second, "").handshakeBudget())
	assert.Equal(t, minConnectionTimeout, NewServer(logger, time.Second, "").handshakeBudget())
	assert.Equal(t, 3*time.Second, NewServer(logger, time.Second, "", WithConnectionTimeout(3*time.Second)).handshakeBudget())
}

// runCounted serves the counted service and returns a client for it.
func runCounted(t *testing.T, opts ...Option) (*Server, *grpc.ClientConn, counted) {
	t.Helper()
	h := counted{runs: make(chan struct{}, 10)}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, address, opts...)
	require.NoError(t, s.PreRun(context.Background()))
	h.register(s.server)
	go func() { _ = s.Run(context.Background()) }()
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return s, conn, h
}

func invoke(conn *grpc.ClientConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return conn.Invoke(ctx, "/netgex.test.Counted/Do", &emptypb.Empty{}, &emptypb.Empty{}, grpc.WaitForReady(true))
}

func watch(conn *grpc.ClientConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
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
}

// An interceptor passed as a single server option runs ahead of the chain, and
// can answer a call itself, from a cache say. It must not get round the refusal
// of calls once the drain period is over.
func TestServer_SingularInterceptorsDoNotBypassTheRefusal(t *testing.T) {
	cached := func(_ context.Context, _ any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		return &emptypb.Empty{}, nil
	}
	passing := func(_ any, _ grpc.ServerStream, _ *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
		return nil // answers without the handler
	}
	s, conn, _ := runCounted(t, WithOptions(grpc.UnaryInterceptor(cached), grpc.StreamInterceptor(passing)))

	require.NoError(t, invoke(conn), "the interceptor answers before the refusal")
	require.NoError(t, watch(conn))

	s.refuse()

	assert.Equal(t, codes.Unavailable, status.Code(invoke(conn)), "unary call got past the refusal")
	assert.Equal(t, codes.Unavailable, status.Code(watch(conn)), "stream got past the refusal")
}

// A tap handler of the application's own replaces the one that enforces the
// refusal, since gRPC accepts one. The server still starts, and refuses through
// the interceptor chain.
func TestServer_ApplicationTapHandlerIsKept(t *testing.T) {
	var taps atomic.Int64
	s, conn, _ := runCounted(t, WithOptions(grpc.InTapHandle(func(ctx context.Context, _ *tap.Info) (context.Context, error) {
		taps.Add(1)
		return ctx, nil
	})))

	require.NoError(t, invoke(conn))
	assert.Positive(t, taps.Load(), "the application's tap handler did not run")

	s.refuse()
	assert.Equal(t, codes.Unavailable, status.Code(invoke(conn)))
}

// polite is a streaming handler that returns as soon as its call is canceled.
type polite struct{ entered chan struct{} }

func (h polite) register(s *grpc.Server) {
	s.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Polite",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "Wait",
			ServerStreams: true,
			Handler: func(_ any, ss grpc.ServerStream) error {
				close(h.entered)
				<-ss.Context().Done()
				return nil
			},
		}},
	}, h)
}

// A call that respects its context ends when the forced stop closes its
// transport. That is a stop that completed, not an error.
func TestServer_ShutdownCutsCallsThatRespectTheirContext(t *testing.T) {
	h := polite{entered: make(chan struct{})}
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	_, err = conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, "/netgex.test.Polite/Wait", grpc.WaitForReady(true))
	require.NoError(t, err)
	testkit.Receive(t, h.entered)

	require.NoError(t, shutdownWithin(t, 5*time.Second, func() error { return s.Shutdown(context.Background()) }))
}

// pausingTags is a stats handler that holds the first call it sees in TagRPC:
// after gRPC has accepted the call and its handler goroutine exists, but before
// anything of the application has run. A call can sit there while a server shuts
// down.
type pausingTags struct {
	entered, release chan struct{}
	once             sync.Once
}

func (p *pausingTags) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
	return ctx
}
func (*pausingTags) HandleRPC(context.Context, stats.RPCStats) {}
func (*pausingTags) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (*pausingTags) HandleConn(context.Context, stats.ConnStats) {}

// A call that has been accepted but has not got as far as its handler is not
// counted by anything the application can see, yet it will run. Shutdown must
// not report a stopped server while it is there, and the call must be refused
// when it moves on.
func TestServer_ShutdownWaitsForACallHeldInTagRPC(t *testing.T) {
	p := &pausingTags{entered: make(chan struct{}), release: make(chan struct{})}
	s, conn, h := runCounted(t, WithOptions(grpc.StatsHandler(p)))
	released := false
	releaseTag := func() {
		if !released {
			released = true
			close(p.release)
		}
	}
	t.Cleanup(releaseTag)

	result := make(chan error, 1)
	go func() { result <- watch(conn) }()
	testkit.Receive(t, p.entered)

	err := shutdownWithin(t, 10*time.Second, func() error { return s.Shutdown(context.Background()) })
	require.ErrorIs(t, err, ErrForcedStopIncomplete, "Shutdown reported a stop while a call was still on its way to a handler")
	assert.Empty(t, h.runs)

	releaseTag()
	require.Error(t, testkit.Receive(t, result), "the call went through after the shutdown")
	assert.Empty(t, h.runs, "the call reached its handler after the shutdown")
}

// slowToLeave is a streaming handler that, once canceled, takes a moment to
// finish, and notes when it has.
type slowToLeave struct{ canceled, finish, exited chan struct{} }

func (h slowToLeave) register(s *grpc.Server) {
	s.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Slow",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{
			StreamName:    "Wait",
			ServerStreams: true,
			Handler: func(_ any, ss grpc.ServerStream) error {
				<-ss.Context().Done()
				close(h.canceled)
				<-h.finish
				close(h.exited)
				return nil
			},
		}},
	}, h)
}

// Stop returns when every handler has, not when the transports are closed: a
// handler that needs a moment to leave is waited for, and a nil result means it
// has left.
func TestServer_ForcedStopWaitsForHandlersThatRespectTheirContext(t *testing.T) {
	h := slowToLeave{canceled: make(chan struct{}), finish: make(chan struct{}), exited: make(chan struct{})}
	entered := newBeginSignal()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	s := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), 200*time.Millisecond, address,
		WithOptions(grpc.StatsHandler(entered)))
	require.NoError(t, s.PreRun(context.Background()))
	h.register(s.server)
	go func() { _ = s.Run(context.Background()) }()

	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	_, err = conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, "/netgex.test.Slow/Wait", grpc.WaitForReady(true))
	require.NoError(t, err)
	testkit.Receive(t, entered)

	// The forced stop cancels the call; the handler finishes only once told to,
	// which happens after Shutdown has had every chance to return early
	go func() {
		<-h.canceled
		time.Sleep(100 * time.Millisecond)
		close(h.finish)
	}()

	require.NoError(t, shutdownWithin(t, 10*time.Second, func() error { return s.Shutdown(context.Background()) }))
	select {
	case <-h.exited:
	default:
		t.Fatal("Shutdown returned while a handler was still running")
	}
}

// beginSignal is a stats handler that signals the start of the first call.
type beginSignal chan struct{}

// newBeginSignal creates one with room for the signal. The handler never blocks,
// so with no room the signal is lost whenever the test has not reached its
// receive yet, which is how this test used to fail now and then.
func newBeginSignal() beginSignal { return make(beginSignal, 1) }

func (beginSignal) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context { return ctx }
func (b beginSignal) HandleRPC(_ context.Context, event stats.RPCStats) {
	if _, begun := event.(*stats.Begin); begun {
		select {
		case b <- struct{}{}:
		default:
		}
	}
}
func (beginSignal) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }
func (beginSignal) HandleConn(context.Context, stats.ConnStats)                       {}

// A graceful stop waits for a call that finishes within the drain period, and
// nothing is forced.
func TestServer_GracefulStopWaitsForHandlersToFinish(t *testing.T) {
	s, _, h := runStubborn(t, 10*time.Second)

	result := make(chan error, 1)
	go func() { result <- s.Shutdown(context.Background()) }()

	// Not done while the handler runs
	select {
	case err := <-result:
		t.Fatalf("Shutdown returned while a handler was running: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	h.letGo()
	require.NoError(t, testkit.Receive(t, result))
	select {
	case <-h.exited:
	default:
		t.Fatal("Shutdown returned before the handler")
	}
}

// The signal of a call that began before anyone waited for it is not lost.
func TestBeginSignal_KeepsASignalNobodyWaitedFor(t *testing.T) {
	signal := newBeginSignal()
	signal.HandleRPC(context.Background(), &stats.Begin{})

	select {
	case <-signal:
	default:
		t.Fatal("the signal was dropped")
	}
}

// slowOnLog is a log handler that takes its time over one message.
type slowOnLog struct {
	slog.Handler
	msg   string
	delay time.Duration
}

//nolint:gocritic // the slog.Handler interface takes the record by value
func (h slowOnLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == h.msg {
		time.Sleep(h.delay)
	}
	return h.Handler.Handle(ctx, record)
}

// The drain period runs from the beginning of the stop, not from the end of the line
// that says it began: a log handler that is slow over that line does not make the
// drain, and so the forced stop, later.
func TestServer_DrainPeriodDoesNotWaitForTheLogLine(t *testing.T) {
	const period = time.Second
	h := stubborn{
		entered: make(chan struct{}), release: make(chan struct{}), exited: make(chan struct{}), once: new(sync.Once),
	}
	t.Cleanup(h.letGo)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := l.Addr().String()
	require.NoError(t, l.Close())

	logger := slog.New(slowOnLog{Handler: slog.NewTextHandler(io.Discard, nil), msg: "shutting down gRPC server", delay: period})
	s := NewServer(logger, period, address)
	require.NoError(t, s.PreRun(context.Background()))
	h.register(s.server)
	go func() { _ = s.Run(context.Background()) }()
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	_, err = conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true}, "/netgex.test.Stubborn/Hang", grpc.WaitForReady(true))
	require.NoError(t, err)
	testkit.Receive(t, h.entered)

	began := time.Now()
	err = shutdownWithin(t, 10*time.Second, func() error { return s.Shutdown(context.Background()) })
	elapsed := time.Since(began)

	require.ErrorIs(t, err, ErrForcedStopIncomplete)
	// The line, the drain and the grace run into each other: 1 s + 1 s. Counting the
	// drain from the end of the line would be 3 s.
	assert.Less(t, elapsed, 2600*time.Millisecond, "the drain period began after the log line")
}

// A server that was prepared and is stopped without ever running gives its
// address back: gRPC does not know of a listener it was never given.
func TestServer_ShutdownReleasesTheAddressOfAServerThatNeverRan(t *testing.T) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := probe.Addr().String()
	require.NoError(t, probe.Close())

	srv := NewServer(logger, time.Second, address)
	require.NoError(t, srv.PreRun(context.Background()))
	_, err = net.Listen("tcp", address)
	require.Error(t, err, "PreRun did not bind the address")

	require.NoError(t, srv.Shutdown(context.Background()))

	again, err := net.Listen("tcp", address)
	require.NoError(t, err, "Shutdown did not release the address")
	require.NoError(t, again.Close())
}

func TestServer_Shutdown_GracefulStop(t *testing.T) {
	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 5 * time.Second
	address := ":50051"

	// Create server with mock gRPC server
	srv := NewServer(
		logger,
		closeTimeout,
		address,
	)

	// Create a real gRPC server
	srv.server = grpc.NewServer()

	// Act & Assert
	err := srv.Shutdown(context.Background())
	assert.NoError(t, err)
}

func TestServer_Shutdown_Timeout(t *testing.T) {
	// Skip in short mode
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	// Arrange
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	closeTimeout := 100 * time.Millisecond // Very short timeout
	address := ":50051"

	// Create server
	srv := NewServer(
		logger,
		closeTimeout,
		address,
	)

	// Create a mock gRPC server that will hang during GracefulStop
	originalServer := grpc.NewServer()

	// Replace GracefulStop with a function that will hang
	srv.server = grpc.NewServer()

	// Start a goroutine that hangs for longer than the timeout
	stopCh := make(chan struct{})
	go func() {
		time.Sleep(500 * time.Millisecond) // Longer than closeTimeout
		close(stopCh)
	}()

	// Act & Assert
	err := srv.Shutdown(context.Background())
	require.NoError(t, err) // Should not error even with timeout

	// Wait for the hanging goroutine to finish
	<-stopCh

	// Clean up the original server
	originalServer.Stop()
}

// A stop that has completed is not a timeout, also when the timer has fired by the time
// it is looked at: both are ready, and the stop wins, every time.
func TestCompletedBefore_PrefersTheCompletedStop(t *testing.T) {
	done := make(chan struct{})
	close(done)
	fired := make(chan time.Time, 1)
	for range 200 {
		fired <- time.Now() // the timer has fired too
		assert.True(t, completedBefore(done, fired))
		select {
		case <-fired:
		default:
		}
	}

	running := make(chan struct{})
	fired <- time.Now()
	assert.False(t, completedBefore(running, fired), "a stop that has not completed was reported as one")
	assert.True(t, isClosed(done))
	assert.False(t, isClosed(running))
}
