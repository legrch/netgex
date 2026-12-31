package stream_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/stream"
)

type handler func(ctx context.Context, account string) (*testapi.BalanceResponse, error)

type ledger struct {
	testapiconnect.UnimplementedLedgerHandler
	on handler
}

func (l ledger) Balance(ctx context.Context, req *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
	return l.on(ctx, req.GetAccount())
}

func (l ledger) Audit(ctx context.Context, req *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
	return l.on(ctx, req.GetAccount())
}

func (l ledger) Post(ctx context.Context, req *testapi.PostRequest) (*testapi.BalanceResponse, error) {
	return l.on(ctx, req.GetAccount())
}

// bound opens balance, audit and post, which all run on.
func bound(t testing.TB, on handler) map[string]rpc.Method {
	t.Helper()
	srv := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(srv, ledger{on: on})
	name := func(m protoreflect.MethodDescriptor) string { return strings.ToLower(string(m.Name())) }
	methods, err := rpc.Bind(srv, name, testapiconnect.LedgerBalanceProcedure,
		testapiconnect.LedgerAuditProcedure, testapiconnect.LedgerPostProcedure)
	if err != nil {
		t.Fatal(err)
	}
	return methods
}

// gates holds every method until its account is released.
type gates struct {
	mu      sync.Mutex
	open    map[string]chan struct{}
	started []string
}

func (g *gates) of(account string) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open == nil {
		g.open = map[string]chan struct{}{}
	}
	if g.open[account] == nil {
		g.open[account] = make(chan struct{})
	}
	return g.open[account]
}

func (g *gates) on(ctx context.Context, account string) (*testapi.BalanceResponse, error) {
	gate := g.of(account)
	g.mu.Lock()
	g.started = append(g.started, account)
	g.mu.Unlock()
	select {
	case <-gate:
		return &testapi.BalanceResponse{Amount: 1}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (g *gates) release(account string) { close(g.of(account)) }

// ran waits until nothing moves and says which methods started since it was asked.
func (g *gates) ran() string {
	synctest.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	started := strings.Join(g.started, " ")
	g.started = nil
	return started
}

func framed(body string) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	return append(out, body...)
}

// peer is a client that writes its frames by hand, in pipes.
type peer struct {
	t      *testing.T
	w      *io.PipeWriter // to the server
	r      *io.PipeReader // from the server
	got    chan string
	served chan error
	cancel context.CancelCauseFunc
}

func serve(t *testing.T, on handler, opts ...stream.Option) *peer {
	t.Helper()
	opts = append([]stream.Option{stream.WithLogger(slog.New(slog.DiscardHandler))}, opts...)
	server, err := stream.New(bound(t, on), "v1", opts...)
	if err != nil {
		t.Fatal(err)
	}
	in, w := io.Pipe()
	r, out := io.Pipe()
	ctx, cancel := context.WithCancelCause(context.Background())
	p := &peer{t: t, w: w, r: r, got: make(chan string, 1000), served: make(chan error, 1), cancel: cancel}
	go func() { p.served <- server.Serve(ctx, in, out) }()
	go func() {
		defer close(p.got)
		for {
			var length [4]byte
			if _, err := io.ReadFull(r, length[:]); err != nil {
				return
			}
			body := make([]byte, binary.BigEndian.Uint32(length[:]))
			if _, err := io.ReadFull(r, body); err != nil {
				return
			}
			p.got <- string(body)
		}
	}()
	return p
}

// greeted is serve after the handshake.
func greeted(t *testing.T, on handler, opts ...stream.Option) *peer {
	t.Helper()
	p := serve(t, on, opts...)
	p.send(`{"protocol":1,"version":"v1"}`)
	p.want(`{"protocol":1,"version":"v1"}`)
	return p
}

func (p *peer) send(body string) {
	p.t.Helper()
	if _, err := p.w.Write(framed(body)); err != nil {
		p.t.Fatalf("send %s: %v", body, err)
	}
}

func (p *peer) call(id, method, account string) {
	p.t.Helper()
	p.send(`{"id":` + id + `,"method":"` + method + `","params":{"account":"` + account + `"}}`)
}

// want reads the next frames. protojson varies its spaces, and json.Marshal drops them.
func (p *peer) want(bodies ...string) {
	p.t.Helper()
	for _, body := range bodies {
		if got := <-p.got; got != body {
			p.t.Errorf("got %q, want %q", got, body)
		}
	}
}

// ended returns what Serve returned and checks that the server wrote nothing more.
func (p *peer) ended() error {
	p.t.Helper()
	err := <-p.served
	_ = p.w.Close()
	_ = p.r.Close()
	for body := range p.got {
		p.t.Errorf("one more frame: %s", body)
	}
	return err
}

func (p *peer) done() {
	p.t.Helper()
	_ = p.w.Close()
	if err := p.ended(); err != nil {
		p.t.Errorf("Serve: %v", err)
	}
}

func result(id string) string { return `{"id":` + id + `,"result":{"amount":"1"}}` }

func failed(id, code, message, outcome string) string {
	return `{"id":` + id + `,"error":{"code":"` + code + `","message":"` + message + `","outcome":"` + outcome + `"}}`
}

func TestNew(t *testing.T) {
	methods := bound(t, nil)
	for name, tt := range map[string]struct {
		methods map[string]rpc.Method
		option  stream.Option
	}{
		"not bound": {map[string]rpc.Method{"a": {}}, stream.WithMaxFrame(1)},
		"no name":   {map[string]rpc.Method{"": methods["post"]}, stream.WithMaxFrame(1)},
		"mode":      {methods, stream.WithMode(func(string) stream.Mode { return 3 })},
		"frame":     {methods, stream.WithMaxFrame(0)},
		"handshake": {methods, stream.WithHandshakeTimeout(0)},
		"drain":     {methods, stream.WithDrainTimeout(-1)},
		"slots":     {methods, stream.WithConcurrency(0)},
		"waiting":   {methods, stream.WithMaxWaiting(-1)},
	} {
		if _, err := stream.New(tt.methods, "v1", tt.option); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestHandshakeRefused(t *testing.T) {
	for name, tt := range map[string]struct{ hello, reason, message string }{
		"version":  {`{"protocol":1,"version":"v2"}`, "version_mismatch", "the peer has another version"},
		"protocol": {`{"protocol":2,"version":"v1"}`, "protocol_mismatch", "the peer speaks another protocol"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := serve(t, nil)
				p.send(tt.hello)
				p.want(`{"error":{"code":"failed_precondition","reason":"` + tt.reason + `","message":"` + tt.message + `","outcome":"not_started"}}`)
				if err := p.ended(); err == nil {
					t.Error("Serve: no error")
				}
			})
		})
	}
}

func TestHandshakeTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := serve(t, nil, stream.WithHandshakeTimeout(time.Minute))
		begun := time.Now()
		if err := p.ended(); err == nil || time.Since(begun) != time.Minute {
			t.Errorf("after %v: %v", time.Since(begun), err)
		}
	})
}

func TestAnswersOutOfOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gates{}
		p := greeted(t, g.on)
		p.call("1", "balance", "a")
		p.call("2", "balance", "b")
		g.release("b")
		p.want(result("2"))
		g.release("a")
		p.want(result("1"))
		p.done()
	})
}

func modes(name string) stream.Mode {
	switch name {
	case "audit":
		return stream.Ordered
	case "post":
		return stream.Alone
	}
	return stream.Parallel
}

func TestOrdered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gates{}
		p := greeted(t, g.on, stream.WithMode(modes))
		p.call("1", "audit", "first")
		p.call("2", "audit", "second")
		p.call("3", "audit", "third")
		p.call("4", "balance", "beside")
		if got := g.ran(); got != "first beside" && got != "beside first" {
			t.Errorf("ran %q", got)
		}
		for i, next := range []string{"second", "third", ""} {
			g.release([]string{"first", "second", "third"}[i])
			p.want(result([]string{"1", "2", "3"}[i]))
			if got := g.ran(); got != next {
				t.Errorf("ran %q, want %q", got, next)
			}
		}
		g.release("beside")
		p.want(result("4"))
		p.done()
	})
}

// A call that runs alone is not starved: what arrives after it waits for it.
func TestAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gates{}
		p := greeted(t, g.on, stream.WithMode(modes))
		p.call("1", "balance", "before")
		p.call("2", "post", "alone")
		p.call("3", "balance", "after")
		if got := g.ran(); got != "before" {
			t.Errorf("ran %q", got)
		}
		g.release("before")
		p.want(result("1"))
		if got := g.ran(); got != "alone" {
			t.Errorf("ran %q", got)
		}
		p.call("4", "balance", "late")
		if got := g.ran(); got != "" {
			t.Errorf("ran %q beside the call that is alone", got)
		}
		g.release("alone")
		p.want(result("2"))
		if got := g.ran(); got != "after late" && got != "late after" {
			t.Errorf("ran %q", got)
		}
		g.release("after")
		p.want(result("3"))
		g.release("late")
		p.want(result("4"))
		p.done()
	})
}

func TestLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gates{}
		p := greeted(t, g.on, stream.WithConcurrency(1), stream.WithMaxWaiting(1))
		p.call("1", "balance", "a")
		p.call("2", "balance", "b")
		p.call("3", "balance", "c")
		p.want(failed("3", "resource_exhausted", "too many calls are waiting", "not_started"))
		if got := g.ran(); got != "a" {
			t.Errorf("ran %q", got)
		}
		g.release("a")
		p.want(result("1"))
		g.release("b")
		p.want(result("2"))
		if got := g.ran(); got != "b" {
			t.Errorf("ran %q", got)
		}
		p.done()
	})
}

func TestCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gates{}
		p := greeted(t, g.on, stream.WithMode(modes))
		p.send(`{"cancel":9}`) // unknown, and ignored
		p.call("1", "balance", "running")
		p.call("2", "post", "waiting")
		p.call("3", "balance", "behind")
		synctest.Wait()
		p.send(`{"cancel":2}`)
		p.want(failed("2", "canceled", "canceled", "not_started"))
		if got := g.ran(); got != "running behind" && got != "behind running" {
			t.Errorf("ran %q", got)
		}
		p.send(`{"cancel":1}`)
		p.want(failed("1", "internal", "internal error", "unknown"))
		g.release("behind")
		p.want(result("3"))
		p.done()
	})
}

func TestEndOfStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gates{}
		p := greeted(t, g.on, stream.WithConcurrency(2), stream.WithDrainTimeout(time.Minute))
		p.call("1", "balance", "finishes")
		p.call("2", "balance", "hangs")
		p.call("3", "balance", "waits")
		synctest.Wait()
		begun := time.Now()
		_ = p.w.Close()
		p.want(failed("3", "unavailable", "the server is stopping", "not_started"))
		g.release("finishes")
		p.want(result("1"))
		p.want(failed("2", "internal", "internal error", "unknown"))
		if err := p.ended(); err != nil || time.Since(begun) != time.Minute {
			t.Errorf("after %v: %v", time.Since(begun), err)
		}
	})
}

func TestContextEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gates{}
		p := greeted(t, g.on, stream.WithConcurrency(1))
		p.call("1", "balance", "a")
		p.call("2", "balance", "b")
		synctest.Wait()
		cause := errors.New("enough")
		p.cancel(cause)
		p.want(failed("2", "unavailable", "the server is stopping", "not_started"))
		p.call("3", "balance", "c")
		p.want(failed("3", "unavailable", "the server is stopping", "not_started"))
		g.release("a") // the end of ctx does not cancel a running call at once
		p.want(result("1"))
		// The reader is blocked, and closing it ends it
		if err := p.ended(); !errors.Is(err, cause) {
			t.Errorf("Serve: %v", err)
		}
	})
}

// plain hides the Close of a stream.
type plain struct{ io.Reader }

func TestContextEndWithAReaderThatCannotClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, err := stream.New(nil, "v1")
		if err != nil {
			t.Fatal(err)
		}
		in, w := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := server.Serve(ctx, plain{in}, io.Discard); !errors.Is(err, context.Canceled) {
			t.Errorf("Serve: %v", err)
		}
		_ = w.Close() // the read that stayed behind ends
	})
}

func TestFaults(t *testing.T) {
	for name, frame := range map[string][]byte{
		"empty":           {0, 0, 0, 0},
		"too long":        binary.BigEndian.AppendUint32(nil, 1025),
		"cut":             {0, 0},
		"broken JSON":     framed(`{"id":`),
		"not an object":   framed(`[1]`),
		"null":            framed(`null`),
		"two values":      framed(`{"cancel":1}{}`),
		"unknown shape":   framed(`{"id":1}`),
		"one more key":    framed(`{"id":1,"method":"balance","params":{},"x":1}`),
		"no params":       framed(`{"id":1,"method":"balance","x":1}`),
		"negative id":     framed(`{"id":-1,"method":"balance","params":{}}`),
		"null id":         framed(`{"cancel":null}`),
		"the id is taken": framed(`{"id":7,"method":"balance","params":{}}`), // for the second time
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := &gates{}
				p := greeted(t, g.on, stream.WithMaxFrame(1024), stream.WithDrainTimeout(0))
				if name == "the id is taken" {
					p.call("7", "balance", "a")
					synctest.Wait()
				}
				go func() {
					_, _ = p.w.Write(frame)
					if name == "cut" {
						_ = p.w.Close()
					}
				}()
				synctest.Wait()
				if name == "the id is taken" {
					p.want(failed("7", "internal", "internal error", "unknown"))
				}
				if err := p.ended(); err == nil {
					t.Error("Serve: no error")
				}
			})
		})
	}
}

// An answer over the limit fails its own call, and the connection goes on.
func TestAnswerTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := greeted(t, func(_ context.Context, account string) (*testapi.BalanceResponse, error) {
			if account == "short" {
				return &testapi.BalanceResponse{Amount: 1}, nil
			}
			return &testapi.BalanceResponse{Note: bytes.Repeat([]byte{1}, 2000)}, nil
		}, stream.WithMaxFrame(1024))
		p.call("1", "balance", "long")
		p.want(failed("1", "resource_exhausted", "the answer is too long", "unknown"))
		p.call("2", "balance", "short")
		p.want(result("2"))
		p.done()
	})
}

func TestErrors(t *testing.T) {
	refusal := errx.Define(errx.NotFound, "ledger", "no_account", "no such account", errx.Fields("account"))
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		p := greeted(t, func(_ context.Context, account string) (*testapi.BalanceResponse, error) {
			switch account {
			case "refused":
				return nil, refusal.With("account", account).Cause(errors.New("private"))
			case "panic":
				panic("private")
			case "exit":
				runtime.Goexit()
			}
			return nil, errors.New("secret of the store")
		}, stream.WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
		p.call("1", "balance", "refused")
		p.want(`{"id":1,"error":{"code":"not_found","reason":"no_account","message":"no such account",` +
			`"metadata":{"account":"refused"}}}`)
		p.call("2", "balance", "other")
		p.want(failed("2", "internal", "internal error", "unknown"))
		p.call("3", "balance", "panic")
		p.want(failed("3", "internal", "internal error", "unknown"))
		p.call("4", "balance", "exit")
		p.want(failed("4", "internal", "internal error", "unknown"))
		p.send(`{"id":5,"method":"balance","params":{"nothing":1}}`)
		p.want(failed("5", "invalid_argument", "invalid arguments", "not_started"))
		p.call("6", "close", "a")
		p.want(failed("6", "unimplemented", "no such method", "not_started"))
		p.done()
		got := log.String()
		if !strings.Contains(got, "secret of the store") || !strings.Contains(got, "a value of type string") ||
			strings.Contains(got, "panic=private") {
			t.Errorf("the log: %s", got)
		}
	})
}

// broken fails every write after the first.
type broken struct {
	io.Writer
	writes int
}

func (b *broken) Write(p []byte) (int, error) {
	b.writes++
	if b.writes > 1 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestWriteFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, err := stream.New(nil, "v1")
		if err != nil {
			t.Fatal(err)
		}
		in, w := io.Pipe()
		go func() {
			_, _ = w.Write(framed(`{"protocol":1,"version":"v1"}`))
			_, _ = w.Write(framed(`{"id":1,"method":"x","params":{}}`))
		}()
		if err := server.Serve(context.Background(), in, &broken{}); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Serve: %v", err)
		}
	})
}

// A peer that does not read its answers does not keep Serve from returning.
func TestPeerDoesNotRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, err := stream.New(nil, "v1")
		if err != nil {
			t.Fatal(err)
		}
		in, w := io.Pipe()
		r, out := io.Pipe()
		go func() {
			_, _ = w.Write(framed(`{"protocol":1,"version":"v1"}`))
			_ = w.Close()
		}()
		if err := server.Serve(context.Background(), in, out); err == nil {
			t.Error("Serve: no error")
		}
		_ = r.Close()
	})
}

// A peer that reads slowly gets every answer, for as long as the drain lasts.
func TestSlowPeerAtTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, err := stream.New(bound(t, func(context.Context, string) (*testapi.BalanceResponse, error) {
			return &testapi.BalanceResponse{Amount: 1}, nil
		}), "v1")
		if err != nil {
			t.Fatal(err)
		}
		in, w := io.Pipe()
		r, out := io.Pipe()
		served := make(chan error, 1)
		go func() {
			served <- server.Serve(context.Background(), in, out)
			_ = out.Close()
		}()
		go func() {
			_, _ = w.Write(framed(`{"protocol":1,"version":"v1"}`))
			for _, id := range []string{"1", "2"} {
				_, _ = w.Write(framed(`{"id":` + id + `,"method":"balance","params":{}}`))
			}
			_ = w.Close()
		}()
		var got []string
		for {
			time.Sleep(3 * time.Second)
			body, err := next(r)
			if err != nil {
				break
			}
			got = append(got, body)
		}
		if len(got) != 3 || !slices.Contains(got, result("1")) || !slices.Contains(got, result("2")) {
			t.Errorf("got %q", got)
		}
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
}

// pipedProgram names the variable that makes the test binary the program of
// TestPeerGoneFromStdout.
const pipedProgram = "NETGEX_TEST_STREAM_PROGRAM"

// serveStdio is a program that serves its stdin and stdout, and says on stderr how
// that went.
func serveStdio(t *testing.T) {
	server, err := stream.New(bound(t, func(_ context.Context, account string) (*testapi.BalanceResponse, error) {
		fmt.Fprintln(os.Stderr, "runs", account)
		time.Sleep(500 * time.Millisecond) // until the peer has gone
		fmt.Fprintln(os.Stderr, "finished", account)
		return &testapi.BalanceResponse{Amount: 1}, nil
	}), "v1", stream.WithConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	served := server.Serve(context.Background(), os.Stdin, os.Stdout)
	fmt.Fprintln(os.Stderr, "served:", served)
	os.Exit(0) // the testing package would write to the closed stdout
}

// A write to stdout after the peer has gone does not end the program by SIGPIPE.
func TestPeerGoneFromStdout(t *testing.T) {
	if os.Getenv(pipedProgram) != "" {
		serveStdio(t)
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPeerGoneFromStdout$")
	child.Env = append(os.Environ(), pipedProgram+"=1")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"protocol":1,"version":"v1"}`,
		`{"id":1,"method":"balance","params":{"account":"first"}}`,
		`{"id":2,"method":"balance","params":{"account":"second"}}`,
	} {
		if _, err := stdin.Write(framed(body)); err != nil {
			t.Fatal(err)
		}
	}
	said := bufio.NewReader(stderr)
	if line, err := said.ReadString('\n'); line != "runs first\n" {
		t.Fatalf("%q %v", line, err)
	}
	_ = stdout.Close()
	_ = stdin.Close()
	rest, err := io.ReadAll(said)
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Errorf("the program: %v", err)
	}
	if got := string(rest); !strings.HasPrefix(got, "finished first\nserved: stream: write: ") {
		t.Errorf("the program said %q", got)
	}
}
