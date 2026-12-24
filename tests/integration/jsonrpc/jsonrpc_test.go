// Package jsonrpc_test serves one typed method as JSON-RPC over a pipe and over a
// local socket. The loop below stands for the one of an application, which owns the
// messages, the session and the answers; the library gives it rpc.Bind and
// Method.Call, and nothing here is a server beside connect.Server.
package jsonrpc_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/interceptors/recovery"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
)

const (
	patience = 5 * time.Second
	readOne  = `{"id":"1","method":"workspace.read","params":{"workspaceId":"w1"}}`
)

// What an answer says about the method.
const (
	notStarted = "not started" // it never got the request, so the caller may send it again
	refused    = "refused"     // the application said no, with a public reason
	unknown    = "unknown"     // it got the request and may have taken effect
)

type request struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type answer struct {
	ID      string          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Code    int             `json:"code,omitempty"`
	Outcome string          `json:"outcome,omitempty"`
	Message string          `json:"message,omitempty"`
}

type session struct{}

// loop is the application's side of one connection. A peer gives every call an id of
// its own.
type loop struct {
	methods map[string]rpc.Method
	user    string // who the application found at the other end; no message can change it

	mu      sync.Mutex
	cancels map[string]context.CancelFunc
}

// serve answers until the peer leaves, then cancels what runs and waits for it.
func (l *loop) serve(ctx context.Context, conn io.ReadWriter) {
	ctx, cancel := context.WithCancel(context.WithValue(ctx, session{}, l.user))
	var calls sync.WaitGroup
	defer calls.Wait()
	defer cancel()
	var out sync.Mutex
	write := func(a answer) {
		out.Lock()
		defer out.Unlock()
		_ = json.NewEncoder(conn).Encode(a)
	}
	for lines := bufio.NewScanner(conn); lines.Scan(); {
		var req request
		if json.Unmarshal(lines.Bytes(), &req) != nil {
			write(answer{Code: -32700, Outcome: notStarted})
			continue
		}
		if req.Method == "cancel" {
			l.cancel(req.ID)
			continue
		}
		method, ok := l.methods[req.Method]
		if !ok {
			write(answer{ID: req.ID, Code: -32601, Outcome: notStarted})
			continue
		}
		callCtx := l.begin(ctx, req.ID)
		calls.Go(func() {
			defer l.cancel(req.ID)
			write(call(callCtx, method, req))
		})
	}
}

func (l *loop) begin(ctx context.Context, id string) context.Context {
	ctx, cancel := context.WithCancel(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cancels[id] = cancel
	return ctx
}

func (l *loop) cancel(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if cancel, ok := l.cancels[id]; ok {
		cancel()
		delete(l.cancels, id)
	}
}

// call runs a method once. That decode ended well is what tells a call that never
// started from one that may have taken effect.
func call(ctx context.Context, method rpc.Method, req request) answer {
	received, malformed := false, false
	resp, err := method.Call(ctx, &connect.CallInfo{Protocol: "jsonrpc"}, func(msg proto.Message) error {
		if err := protojson.Unmarshal(req.Params, msg); err != nil {
			malformed = true
			return err
		}
		received = true
		return nil
	})
	if err != nil {
		failure, public := errx.Find(err)
		switch {
		case malformed:
			return answer{ID: req.ID, Code: -32602, Outcome: notStarted}
		case public:
			return answer{ID: req.ID, Code: -32000, Outcome: refused, Message: failure.Message()}
		case !received:
			return answer{ID: req.ID, Code: -32000, Outcome: notStarted}
		default:
			return answer{ID: req.ID, Code: -32000, Outcome: unknown}
		}
	}
	result, err := protojson.MarshalOptions{EmitDefaultValues: true}.Marshal(resp)
	if err != nil {
		return answer{ID: req.ID, Code: -32000, Outcome: unknown}
	}
	return answer{ID: req.ID, Result: result}
}

// app is an application with one service and the interceptors every transport shares.
type app struct {
	workspace *fake.Workspace
	methods   map[string]rpc.Method
	chain     atomic.Int64 // how many times the interceptors ran
	panics    atomic.Int64
	// hold, when set, stops a call in the chain, before the method.
	hold func(context.Context)
}

func newApp(t *testing.T) *app {
	t.Helper()
	a := &app{workspace: &fake.Workspace{}}
	gate := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			a.chain.Add(1)
			if a.hold != nil {
				a.hold(ctx)
			}
			if ctx.Value(session{}) != "owner" {
				return errx.New(errx.Forbidden, "access denied")
			}
			return next(ctx, spec, stream)
		}
	}
	srv := connect.NewServer(recovery.New(func(context.Context, string, any, []byte) { a.panics.Add(1) }), gate)
	testapiconnect.RegisterWorkspaceHandler(srv, a.workspace)
	methods, err := rpc.Bind(srv, func(protoreflect.MethodDescriptor) string { return "workspace.read" },
		testapiconnect.WorkspaceReadProcedure)
	if err != nil {
		t.Fatal(err)
	}
	a.methods = methods
	return a
}

// peer is the other end of a connection.
type peer struct {
	t     *testing.T
	conn  net.Conn
	lines *bufio.Scanner
	ended chan struct{} // closed when the loop returned
}

func (p *peer) send(line string) {
	p.t.Helper()
	if _, err := io.WriteString(p.conn, line+"\n"); err != nil {
		p.t.Fatal(err)
	}
}

func (p *peer) receive() answer {
	p.t.Helper()
	var a answer
	if !p.lines.Scan() {
		p.t.Fatalf("no answer: %v", p.lines.Err())
	}
	if err := json.Unmarshal(p.lines.Bytes(), &a); err != nil {
		p.t.Fatal(err)
	}
	return a
}

func (p *peer) ask(line string) answer {
	p.t.Helper()
	p.send(line)
	return p.receive()
}

func (a *app) connect(t *testing.T, user string, server, client net.Conn) *peer {
	t.Helper()
	if err := client.SetDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}
	p := &peer{t: t, conn: client, lines: bufio.NewScanner(client), ended: make(chan struct{})}
	l := &loop{methods: a.methods, user: user, cancels: map[string]context.CancelFunc{}}
	go func() {
		defer close(p.ended)
		l.serve(context.WithoutCancel(t.Context()), server)
	}()
	t.Cleanup(func() {
		_ = client.Close()
		wait(t, p.ended, "the loop to end")
		_ = server.Close()
	})
	return p
}

func (a *app) pipe(t *testing.T, user string) *peer {
	t.Helper()
	server, client := net.Pipe()
	return a.connect(t, user, server, client)
}

func (a *app) socket(t *testing.T, user string) *peer {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "rpc") // the path of a socket has to be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	var listen net.ListenConfig
	listener, err := listen.Listen(t.Context(), "unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	var dial net.Dialer
	client, err := dial.DialContext(t.Context(), "unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	return a.connect(t, user, server, client)
}

func wait(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(patience):
		t.Fatalf("waited too long for %s", what)
	}
}

// carriers runs a test over a pipe and over a socket.
func carriers(t *testing.T, test func(t *testing.T, a *app, open func(t *testing.T, user string) *peer)) {
	t.Helper()
	t.Run("pipe", func(t *testing.T) { a := newApp(t); test(t, a, a.pipe) })
	t.Run("socket", func(t *testing.T) { a := newApp(t); test(t, a, a.socket) })
}

func (a *app) expect(t *testing.T, chain, calls int64) {
	t.Helper()
	if a.chain.Load() != chain || a.workspace.Calls.Load() != calls {
		t.Errorf("the interceptors ran %d times and the method %d, want %d and %d",
			a.chain.Load(), a.workspace.Calls.Load(), chain, calls)
	}
}

func TestACallRunsOnce(t *testing.T) {
	carriers(t, func(t *testing.T, a *app, open func(*testing.T, string) *peer) {
		got := open(t, "owner").ask(readOne)
		var result map[string]any
		if err := json.Unmarshal(got.Result, &result); err != nil {
			t.Fatalf("%v in %+v", err, got)
		}
		// The zero of size is there, as the string protobuf JSON makes of 64 bits, and
		// an optional field that is not set is not.
		if _, ok := result["offset"]; ok || got.ID != "1" || result["content"] != "content of w1" || result["size"] != "0" {
			t.Errorf("answer %+v, result %v", got, result)
		}
		a.expect(t, 1, 1)
	})
}

func TestARefusedCallDoesNotRun(t *testing.T) {
	for name, tt := range map[string]struct {
		user, line string
		code       int
		outcome    string
		chain      int64
	}{
		"malformed message": {"owner", `{"id":`, -32700, notStarted, 0},
		"unknown method":    {"owner", `{"id":"1","method":"workspace.apply"}`, -32601, notStarted, 0},
		"no params":         {"owner", `{"id":"1","method":"workspace.read"}`, -32602, notStarted, 1},
		"unknown field":     {"owner", `{"id":"1","method":"workspace.read","params":{"user":"owner"}}`, -32602, notStarted, 1},
		"repeated field":    {"owner", `{"id":"1","method":"workspace.read","params":{"depth":1,"depth":2}}`, -32602, notStarted, 1},
		"no access":         {"guest", readOne, -32000, refused, 1},
		// A guest does not learn that its request was wrong too.
		"no access, bad params": {"guest", `{"id":"1","method":"workspace.read","params":{"x":1}}`, -32000, refused, 1},
	} {
		t.Run(name, func(t *testing.T) {
			carriers(t, func(t *testing.T, a *app, open func(*testing.T, string) *peer) {
				if got := open(t, tt.user).ask(tt.line); got.Code != tt.code || got.Outcome != tt.outcome {
					t.Errorf("answer %+v", got)
				}
				a.expect(t, tt.chain, 0)
			})
		})
	}
}

func TestCancelReachesTheMethod(t *testing.T) {
	carriers(t, func(t *testing.T, a *app, open func(*testing.T, string) *peer) {
		running := make(chan struct{})
		a.workspace.OnRead = func(ctx context.Context, _ *testapi.ReadRequest) (*testapi.ReadResponse, error) {
			close(running)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		p := open(t, "owner")
		p.send(readOne)
		wait(t, running, "the method")
		if got := p.ask(`{"id":"1","method":"cancel"}`); got.ID != "1" || got.Outcome != unknown {
			t.Errorf("answer %+v", got)
		}
		a.expect(t, 1, 1)
	})
}

func TestACallCancelledBeforeTheMethodDoesNotRun(t *testing.T) {
	carriers(t, func(t *testing.T, a *app, open func(*testing.T, string) *peer) {
		held := make(chan struct{})
		a.hold = func(ctx context.Context) { close(held); <-ctx.Done() }
		p := open(t, "owner")
		p.send(readOne)
		wait(t, held, "the interceptor")
		if got := p.ask(`{"id":"1","method":"cancel"}`); got.ID != "1" || got.Outcome != notStarted {
			t.Errorf("answer %+v", got)
		}
		a.expect(t, 1, 0)
	})
}

func TestTheLoopWaitsForItsCallsWhenThePeerLeaves(t *testing.T) {
	carriers(t, func(t *testing.T, a *app, open func(*testing.T, string) *peer) {
		running, stopped := make(chan struct{}), atomic.Bool{}
		a.workspace.OnRead = func(ctx context.Context, _ *testapi.ReadRequest) (*testapi.ReadResponse, error) {
			close(running)
			<-ctx.Done()
			stopped.Store(true)
			return nil, ctx.Err()
		}
		p := open(t, "owner")
		p.send(readOne)
		wait(t, running, "the method")
		_ = p.conn.Close()
		wait(t, p.ended, "the loop")
		if !stopped.Load() {
			t.Error("the loop left a method behind")
		}
	})
}

func TestAPanicKeepsTheConnection(t *testing.T) {
	carriers(t, func(t *testing.T, a *app, open func(*testing.T, string) *peer) {
		a.workspace.OnRead = func(context.Context, *testapi.ReadRequest) (*testapi.ReadResponse, error) {
			if a.workspace.Calls.Load() == 1 {
				panic(errors.New("private"))
			}
			return &testapi.ReadResponse{}, nil
		}
		p := open(t, "owner")
		if got := p.ask(readOne); got.Outcome != unknown || got.Message != "" || a.panics.Load() != 1 {
			t.Errorf("answer %+v after %d panics", got, a.panics.Load())
		}
		if got := p.ask(`{"id":"2","method":"workspace.read","params":{}}`); got.Result == nil {
			t.Errorf("answer %+v", got)
		}
	})
}

func TestParallelCallsKeepTheirAnswers(t *testing.T) {
	carriers(t, func(t *testing.T, a *app, open func(*testing.T, string) *peer) {
		const calls = 8
		var together sync.WaitGroup
		together.Add(calls)
		a.workspace.OnRead = func(_ context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
			together.Done()
			together.Wait() // all of them run at once
			return &testapi.ReadResponse{Content: req.GetWorkspaceId()}, nil
		}
		p := open(t, "owner")
		var want, got []string
		for i := range calls {
			id := fmt.Sprint(i)
			want = append(want, id+" "+id)
			p.send(fmt.Sprintf(`{"id":%q,"method":"workspace.read","params":{"workspaceId":%q}}`, id, id))
		}
		for range calls {
			next := p.receive()
			var result struct{ Content string }
			if err := json.Unmarshal(next.Result, &result); err != nil {
				t.Fatalf("%v in %+v", err, next)
			}
			got = append(got, next.ID+" "+result.Content)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
		a.expect(t, calls, calls)
	})
}
