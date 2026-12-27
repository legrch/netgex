package inproc_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/inproc"
)

const (
	balance = testapiconnect.LedgerBalanceProcedure
	audit   = testapiconnect.LedgerAuditProcedure
	post    = testapiconnect.LedgerPostProcedure
)

var listed = rpc.Name(rpcv1.Transport_TRANSPORT_INPROC)

// ledger implements the service with what a test gives.
type ledger struct {
	testapiconnect.UnimplementedLedgerHandler
	onAudit func(context.Context, *testapi.BalanceRequest) (*testapi.BalanceResponse, error)
	onPost  func(context.Context, *testapi.PostRequest) (*testapi.BalanceResponse, error)
}

func (l *ledger) Audit(ctx context.Context, req *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
	return l.onAudit(ctx, req)
}

func (l *ledger) Post(ctx context.Context, req *testapi.PostRequest) (*testapi.BalanceResponse, error) {
	return l.onPost(ctx, req)
}

type txKey struct{}

var errNoTx = errors.New("no transaction")

func inTx(ctx context.Context) error {
	if ctx.Value(txKey{}) == nil {
		return errNoTx
	}
	return nil
}

func withTx(ctx context.Context) context.Context { return context.WithValue(ctx, txKey{}, new(int)) }

func bind(t testing.TB, l *ledger, open []string, chain ...connect.ServerInterceptor) map[string]rpc.Method {
	t.Helper()
	srv := connect.NewServer(chain...)
	testapiconnect.RegisterLedgerHandler(srv, l)
	methods, err := rpc.Bind(srv, listed, open...)
	if err != nil {
		t.Fatal(err)
	}
	return methods
}

func dial(t testing.TB, l *ledger, chain ...connect.ServerInterceptor) testapiconnect.LedgerClient {
	t.Helper()
	return testapiconnect.NewLedgerClient(connect.NewClient(opened(t, bind(t, l, []string{audit, post}, chain...), inTx)))
}

func opened(t testing.TB, methods map[string]rpc.Method, inTransaction func(context.Context) error) *inproc.Transport {
	t.Helper()
	transport := &inproc.Transport{}
	if err := transport.Open(methods, inTransaction); err != nil {
		t.Fatal(err)
	}
	return transport
}

func before(check func(context.Context) error) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if err := check(ctx); err != nil {
				return err
			}
			return next(ctx, spec, stream)
		}
	}
}

func goroutine() string {
	stack := make([]byte, 64)
	return strings.Fields(string(stack[:runtime.Stack(stack, false)]))[1]
}

func TestTheMethodRunsInsideTheCall(t *testing.T) {
	var steps []string
	step := func(name string) connect.ServerInterceptor {
		return before(func(context.Context) error { steps = append(steps, name); return nil })
	}
	var ran, protocol, header string
	var tx any
	client := dial(t, &ledger{onPost: func(ctx context.Context, req *testapi.PostRequest) (*testapi.BalanceResponse, error) {
		info, _ := connect.CallInfoForServerContext(ctx)
		info.ResponseHeader().Set("X-Header", "h")
		info.ResponseTrailer().Set("X-Trailer", "t")
		ran, tx, protocol, header = goroutine(), ctx.Value(txKey{}), info.Protocol, info.RequestHeader().Get("X-From")
		return &testapi.BalanceResponse{Amount: req.GetAmount() + 1}, nil
	}}, step("outer"), step("inner"))

	ctx, info := connect.NewClientContext(withTx(t.Context()))
	info.RequestHeader().Set("X-From", "orders")
	resp, err := client.Post(ctx, &testapi.PostRequest{Amount: 1})
	if err != nil || resp.GetAmount() != 2 {
		t.Fatalf("Post() = %v, %v", resp, err)
	}
	if ran != goroutine() || tx != ctx.Value(txKey{}) || header != "orders" {
		t.Errorf("goroutine %s, transaction %v, header %q", ran, tx, header)
	}
	if !slices.Equal(steps, []string{"outer", "inner"}) {
		t.Errorf("interceptors %q", steps)
	}
	if protocol != inproc.Protocol || info.Protocol != inproc.Protocol || info.Spec.Procedure != post {
		t.Errorf("protocol %q for the method, %q for the caller of %s", protocol, info.Protocol, info.Spec.Procedure)
	}
	if h, tr := info.ResponseHeader().Get("X-Header"), info.ResponseTrailer().Get("X-Trailer"); h != "h" || tr != "t" {
		t.Errorf("header %q, trailer %q", h, tr)
	}
}

// An interceptor that gives up on a method leaves it running. A method that has not
// received its request by then never starts.
func TestNothingStartsAfterTheCall(t *testing.T) {
	goOn, ended := make(chan struct{}), make(chan error, 1)
	gaveUp := errors.New("gave up")
	abandon := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			go func() { <-goOn; ended <- next(ctx, spec, stream) }()
			return gaveUp
		}
	}
	started := false
	client := dial(t, &ledger{onAudit: func(context.Context, *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
		started = true
		return &testapi.BalanceResponse{}, nil
	}}, abandon)
	_, err := client.Audit(t.Context(), &testapi.BalanceRequest{})
	close(goOn)
	if late := <-ended; late == nil || started {
		t.Errorf("the method started, and returned %v", late)
	}
	if !errors.Is(err, gaveUp) || !inproc.NotStarted(err) {
		t.Errorf("Audit() = %v", err)
	}
}

type ownError struct{ code int }

func (*ownError) Error() string { return "own" }

func TestTheErrorOfTheMethodComesBack(t *testing.T) {
	overdrawn := errx.Define(errx.Precondition, "test", "overdrawn", "not enough", errx.Fields("account"))
	occurrence := overdrawn.With("account", "a1").Cause(errors.New("private"))
	own := &ownError{7}
	for name, returned := range map[string]error{
		"own type":       own,
		"wrapped":        fmt.Errorf("post: %w", own),
		"classified":     occurrence,
		"connect":        connect.NewError(connect.CodeNotFound, "nothing").WithCause(own),
		"end of a file":  io.EOF, // the end of a stream for connect.Client
		"of a context":   context.Canceled,
		"several causes": errors.Join(occurrence, own),
	} {
		t.Run(name, func(t *testing.T) {
			client := dial(t, &ledger{onAudit: func(context.Context, *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
				return nil, returned
			}})
			resp, err := client.Audit(t.Context(), &testapi.BalanceRequest{})
			if resp != nil || !errors.Is(err, returned) || err.Error() != returned.Error() {
				t.Fatalf("Audit() = %v, %v", resp, err)
			}
			if got, ok := errors.AsType[*ownError](err); ok != errors.Is(returned, own) || ok && got != own {
				t.Errorf("errors.As found %v", got)
			}
			if connect.CodeOf(err) != connect.CodeOf(returned) {
				t.Errorf("code %v", connect.CodeOf(err))
			}
			// The caller usually wraps it and returns it to its own transport
			got, ok := errx.Find(fmt.Errorf("order: %w", err))
			want, classified := errx.Find(returned)
			if ok != classified || got != want {
				t.Errorf("errx.Find() = %v, %v", got, ok)
			}
			if inproc.NotStarted(err) {
				t.Error("the method did start")
			}
		})
	}
}

func TestNotStarted(t *testing.T) {
	refused := errx.New(errx.Forbidden, "refused")
	ended, cancel := context.WithCancel(context.Background())
	cancel()

	calls := 0
	answer := func(ctx context.Context, _ *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
		calls++
		return &testapi.BalanceResponse{}, ctx.Err()
	}
	open := dial(t, &ledger{onAudit: answer})
	if _, err := open.Audit(ended, &testapi.BalanceRequest{}); !errors.Is(err, context.Canceled) || !inproc.NotStarted(err) {
		t.Errorf("ended before: %v", err)
	}
	closed := dial(t, &ledger{onAudit: answer}, before(func(context.Context) error { return refused }))
	_, err := closed.Audit(t.Context(), &testapi.BalanceRequest{})
	if got, ok := errx.Find(err); !ok || !errors.Is(got, refused) || !inproc.NotStarted(fmt.Errorf("order: %w", err)) {
		t.Errorf("refused: %v", err)
	}
	if calls != 0 {
		t.Errorf("the method ran %d times", calls)
	}

	// The same error of the context, but the method had started
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	running := dial(t, &ledger{onAudit: func(ctx context.Context, _ *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
		stop()
		return nil, ctx.Err()
	}})
	if _, err := running.Audit(ctx, &testapi.BalanceRequest{}); !errors.Is(err, context.Canceled) || inproc.NotStarted(err) {
		t.Errorf("ended while it ran: %v", err)
	}

	// The method did run, and a call of its own did not start
	outer := dial(t, &ledger{onAudit: func(ctx context.Context, req *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
		return closed.Audit(ctx, req)
	}})
	if _, err := outer.Audit(t.Context(), &testapi.BalanceRequest{}); !errors.Is(err, refused) || inproc.NotStarted(err) {
		t.Errorf("a nested call: %v", err)
	}
	if inproc.NotStarted(nil) || inproc.NotStarted(refused) || inproc.NotStarted(errors.Join(refused, err)) {
		t.Error("an error that is not of a call")
	}
}

func TestMessagesAreCopied(t *testing.T) {
	var got *testapi.PostRequest
	answer := &testapi.BalanceResponse{Amount: 1, Note: []byte("answer")}
	client := dial(t, &ledger{onPost: func(_ context.Context, req *testapi.PostRequest) (*testapi.BalanceResponse, error) {
		got = req
		return answer, nil
	}})
	sent := &testapi.PostRequest{Account: "a1", Note: []byte("note")}
	resp, err := client.Post(withTx(t.Context()), sent)
	if err != nil || !proto.Equal(got, sent) || !proto.Equal(resp, answer) {
		t.Fatalf("got %v, answered %v, %v", got, resp, err)
	}
	got.Account, got.Note[0] = "changed", 'X'
	resp.Amount, resp.Note[0] = 9, 'X'
	if sent.GetAccount() != "a1" || !bytes.Equal(sent.GetNote(), []byte("note")) {
		t.Errorf("the method changed the request of its caller: %v", sent)
	}
	if answer.GetAmount() != 1 || !bytes.Equal(answer.GetNote(), []byte("answer")) {
		t.Errorf("the caller changed the response of the method: %v", answer)
	}

	if _, err := client.Post(withTx(t.Context()), nil); err != nil || got == nil || got.GetAccount() != "" {
		t.Errorf("a nil request gave %v, %v", got, err)
	}
}

// The method is a server: a call it makes is not a part of the one it answers, so it
// neither sends the headers of that one on nor changes what its client reads.
func TestACallInsideACall(t *testing.T) {
	var client testapiconnect.LedgerClient
	client = dial(t, &ledger{
		onPost: func(ctx context.Context, _ *testapi.PostRequest) (*testapi.BalanceResponse, error) {
			if _, ok := connect.CallInfoForClientContext(ctx); ok {
				t.Error("the method sees the CallInfo of its client")
			}
			if ctx.Value(txKey{}) == nil {
				t.Error("the method lost the values of its caller")
			}
			var both sync.WaitGroup // under -race, two calls share nothing
			for range 2 {
				both.Go(func() {
					if _, err := client.Audit(ctx, &testapi.BalanceRequest{}); err != nil {
						t.Error(err)
					}
				})
			}
			both.Wait()
			return &testapi.BalanceResponse{}, nil
		},
		onAudit: func(ctx context.Context, _ *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
			info, _ := connect.CallInfoForServerContext(ctx)
			if got := info.RequestHeader().Get("Authorization"); got != "" {
				t.Errorf("the inner call got the header %q of the outer one", got)
			}
			info.ResponseHeader().Set("From", "audit")
			return &testapi.BalanceResponse{}, nil
		},
	})
	ctx, info := connect.NewClientContext(withTx(t.Context()))
	info.RequestHeader().Set("Authorization", "outer")
	if _, err := client.Post(ctx, &testapi.PostRequest{}); err != nil {
		t.Fatal(err)
	}
	if got := info.ResponseHeader().Get("From"); info.Spec.Procedure != post || got != "" {
		t.Errorf("the outer client reads %s and the header %q", info.Spec.Procedure, got)
	}
}

func TestOnlyListedMethodsOpen(t *testing.T) {
	client := dial(t, &ledger{})
	_, err := client.Balance(t.Context(), &testapi.BalanceRequest{}) // the contract opens it, the application does not
	if err == nil || !strings.Contains(err.Error(), balance+" is not open") || !inproc.NotStarted(err) {
		t.Errorf("Balance() = %v", err)
	}
	srv := connect.NewServer()
	testapiconnect.RegisterWorkspaceHandler(srv, &fake.Workspace{})
	name := func(m protoreflect.MethodDescriptor) string { return string(m.Name()) }
	if _, err := rpc.Bind(srv, name, testapiconnect.WorkspaceWatchProcedure); err == nil {
		t.Error("a streaming method is open")
	}
}

func TestATransactionIsNeeded(t *testing.T) {
	steps := 0
	l := &ledger{
		onAudit: func(context.Context, *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
			return &testapi.BalanceResponse{}, nil
		},
		onPost: func(context.Context, *testapi.PostRequest) (*testapi.BalanceResponse, error) {
			return &testapi.BalanceResponse{}, nil
		},
	}
	client := dial(t, l, before(func(context.Context) error { steps++; return nil }))
	_, err := client.Post(t.Context(), &testapi.PostRequest{})
	if !errors.Is(err, errNoTx) || !strings.Contains(err.Error(), post) || !inproc.NotStarted(err) || steps != 0 {
		t.Errorf("Post() = %v after %d interceptors", err, steps)
	}
	if _, err := client.Post(withTx(t.Context()), &testapi.PostRequest{}); err != nil {
		t.Error(err)
	}
	for _, ctx := range []context.Context{t.Context(), withTx(t.Context())} {
		if _, err := client.Audit(ctx, &testapi.BalanceRequest{}); err != nil {
			t.Errorf("a method without the option: %v", err)
		}
	}
}

func TestOpen(t *testing.T) {
	// Without a check, as long as no open method needs one: the server has Post too
	opened(t, bind(t, &ledger{}, []string{balance, audit}), nil)
	// An application with an option of its own
	srv := connect.NewServer()
	testapiconnect.RegisterAccountHandler(srv, &fake.Account{})
	own, err := rpc.Bind(srv, func(protoreflect.MethodDescriptor) string { return "own" }, testapiconnect.AccountRenameProcedure)
	if err != nil {
		t.Fatal(err)
	}
	client := testapiconnect.NewAccountClient(connect.NewClient(opened(t, own, nil)))
	if resp, err := client.Rename(t.Context(), &testapi.RenameRequest{Name: "n"}); err != nil || resp.GetName() != "n" {
		t.Errorf("Rename() = %v, %v", resp, err)
	}

	for want, methods := range map[string]map[string]rpc.Method{
		post + " joins the transaction of its caller, and there is no check": bind(t, &ledger{}, []string{post}),
		`the method of "x" is not bound`:                                     {"x": {}},
	} {
		transport := &inproc.Transport{}
		if err := transport.Open(methods, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Open() = %v, want %q", err, want)
		}
		if err := transport.Open(nil, nil); err != nil {
			t.Errorf("a failed Open() left the transport open: %v", err)
		}
	}
}

func auditor(t testing.TB) map[string]rpc.Method {
	return bind(t, &ledger{onAudit: func(context.Context, *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
		return &testapi.BalanceResponse{}, nil
	}}, []string{audit})
}

func TestOpenOnce(t *testing.T) {
	transport := &inproc.Transport{}
	client := testapiconnect.NewLedgerClient(connect.NewClient(transport))
	_, err := client.Audit(t.Context(), &testapi.BalanceRequest{})
	if err == nil || !strings.Contains(err.Error(), audit+" was called before Open") || !inproc.NotStarted(err) {
		t.Errorf("before Open: %v", err)
	}
	if err := transport.Open(auditor(t), nil); err != nil {
		t.Fatal(err)
	}
	if err := transport.Open(map[string]rpc.Method{}, nil); err == nil || !strings.Contains(err.Error(), "open already") {
		t.Errorf("a second Open() = %v", err)
	}
	if _, err := client.Audit(t.Context(), &testapi.BalanceRequest{}); err != nil {
		t.Errorf("after a second Open: %v", err)
	}
}

// For the race detector: calls run while the transport opens, and one Open wins.
func TestOpenBesideCalls(t *testing.T) {
	transport := &inproc.Transport{}
	client := testapiconnect.NewLedgerClient(connect.NewClient(transport))
	methods := auditor(t)
	var wins atomic.Int64
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			for { // until it is open
				_, err := client.Audit(t.Context(), &testapi.BalanceRequest{})
				if err == nil {
					return
				}
				if !inproc.NotStarted(err) {
					t.Error(err)
					return
				}
				runtime.Gosched()
			}
		})
		group.Go(func() {
			if transport.Open(methods, nil) == nil {
				wins.Add(1)
			}
		})
	}
	group.Wait()
	if wins.Load() != 1 {
		t.Errorf("Open succeeded %d times", wins.Load())
	}
}

// A client made by hand, or generated from another contract, gets an error.
func TestAClientThatDoesNotFit(t *testing.T) {
	transport := opened(t, auditor(t), nil)
	client, spec := connect.NewClient(transport), connect.Spec{Procedure: audit}
	req, resp := &testapi.BalanceRequest{}, &testapi.BalanceResponse{}
	for name, tc := range map[string]struct {
		req, resp any
		started   bool
	}{
		"request of another method":  {&testapi.PostRequest{}, resp, false},
		"request without protobuf":   {"x", resp, false},
		"response of another method": {req, &testapi.PostRequest{}, true},
		"response without protobuf":  {req, "x", false},
	} {
		if err := client.CallUnary(t.Context(), spec, tc.req, tc.resp); err == nil || inproc.NotStarted(err) == tc.started {
			t.Errorf("%s: %v", name, err)
		}
	}

	open := func() connect.ClientStream {
		stream, err := transport.NewClientStream(t.Context(), spec) // without a CallInfo
		if err != nil {
			t.Fatal(err)
		}
		return stream
	}
	stream := open()
	if err := errors.Join(stream.CloseSend(), stream.CloseSend()); err != nil {
		t.Error(err)
	}
	if err := stream.Send(req); err == nil {
		t.Error("a request was taken after the end of sending")
	}
	if err := stream.Receive(resp); err == nil || !inproc.NotStarted(err) {
		t.Errorf("a call without a request: %v", err)
	}
	stream = open()
	if err := stream.Send(req); err != nil {
		t.Error(err)
	}
	if err := stream.Send(req); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("a second request: %v", err)
	}
	stream = open()
	if err := errors.Join(stream.SendHeaders(), stream.Send(req), stream.CloseSend(), stream.Receive(resp)); err != nil {
		t.Error(err)
	}
	if err := stream.Send(req); !errors.Is(err, io.EOF) { // as connect asks of a call that ended
		t.Errorf("Send() after the call = %v", err)
	}
	if err := stream.Receive(resp); !errors.Is(err, io.EOF) {
		t.Errorf("a second Receive() = %v", err)
	}
}

// counter answers with the length of what it got, and tells on which goroutine it ran.
func counter(t *testing.T) (transport *inproc.Transport, ran *string) {
	ran = new(string)
	return opened(t, bind(t, &ledger{onAudit: func(_ context.Context, req *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
		*ran = goroutine()
		return &testapi.BalanceResponse{Amount: int64(len(req.GetAccount()))}, nil
	}}, []string{audit}), nil), ran
}

// connect lets one goroutine send while another receives, and any close.
func TestReceiveWaitsForTheRequest(t *testing.T) {
	transport, ran := counter(t)
	for name, tc := range map[string]struct {
		act  func(stream connect.ClientStream, end context.CancelFunc) error
		want error
	}{
		"sent": {func(s connect.ClientStream, _ context.CancelFunc) error {
			return s.Send(&testapi.BalanceRequest{Account: "abc"})
		}, nil},
		"closed": {func(s connect.ClientStream, _ context.CancelFunc) error {
			return errors.Join(s.Close(), s.Close())
		}, context.Canceled},
		"the context ends": {func(_ connect.ClientStream, end context.CancelFunc) error { end(); return nil }, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				*ran = ""
				ctx, end := context.WithCancel(t.Context())
				defer end()
				stream, err := transport.NewClientStream(ctx, connect.Spec{Procedure: audit})
				if err != nil {
					t.Fatal(err)
				}
				var resp testapi.BalanceResponse
				receiver, done := "", make(chan error, 1)
				go func() { receiver = goroutine(); done <- stream.Receive(&resp) }()
				synctest.Wait() // it waits for the request
				if err := tc.act(stream, end); err != nil {
					t.Error(err)
				}
				err = <-done
				if !errors.Is(err, tc.want) || inproc.NotStarted(err) != (tc.want != nil) {
					t.Errorf("Receive() = %v, want %v", err, tc.want)
				}
				if tc.want != nil {
					receiver = "" // nothing ran
				} else if resp.GetAmount() != 3 {
					t.Errorf("response %v", &resp)
				}
				if *ran != receiver {
					t.Errorf("the method ran on goroutine %q, want %q", *ran, receiver)
				}
			})
		})
	}
}

// For the race detector.
func TestSendBesideReceive(t *testing.T) {
	transport, _ := counter(t)
	for range 200 {
		stream, err := transport.NewClientStream(t.Context(), connect.Spec{Procedure: audit})
		if err != nil {
			t.Fatal(err)
		}
		var group sync.WaitGroup
		group.Go(func() {
			if err := errors.Join(stream.Send(&testapi.BalanceRequest{Account: "abc"}), stream.CloseSend()); err != nil {
				t.Error(err)
			}
		})
		var resp testapi.BalanceResponse
		if err := stream.Receive(&resp); err != nil || resp.GetAmount() != 3 {
			t.Errorf("Receive() = %v, %v", &resp, err)
		}
		group.Wait()
	}
}

func TestStreamsAreRefused(t *testing.T) {
	transport, _ := counter(t)
	for _, kind := range []connect.StreamType{connect.StreamTypeClient, connect.StreamTypeServer, connect.StreamTypeBidi} {
		_, err := transport.NewClientStream(t.Context(), connect.Spec{Procedure: audit, StreamType: kind})
		if err == nil || !strings.Contains(err.Error(), audit+" streams") || !inproc.NotStarted(err) {
			t.Errorf("a call that streams: %v", err)
		}
	}
}

type wrapping struct{ connect.ClientStream }

func (w wrapping) Receive(msg any) error {
	if err := w.ClientStream.Receive(msg); err != nil {
		return fmt.Errorf("ledger: %w", err)
	}
	return nil
}

// An interceptor of the client may put the error into another one.
func TestAWrappedError(t *testing.T) {
	refused := errx.New(errx.Forbidden, "refused")
	deny := true
	transport := opened(t, bind(t, &ledger{onAudit: func(context.Context, *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
		return nil, refused
	}}, []string{audit}, before(func(context.Context) error {
		if deny {
			return refused
		}
		return nil
	})), nil)
	client := testapiconnect.NewLedgerClient(connect.NewClient(transport, func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			stream, err := next(ctx, spec)
			return wrapping{stream}, err
		}
	}))
	for _, deny = range []bool{true, false} {
		_, err := client.Audit(t.Context(), &testapi.BalanceRequest{})
		if got, ok := errx.Find(err); !ok || !errors.Is(got, refused) || err.Error() != "ledger: "+refused.Error() {
			t.Errorf("Audit() = %v", err)
		}
		if inproc.NotStarted(err) != deny {
			t.Errorf("NotStarted() = %t for a call that was refused before: %t", !deny, deny)
		}
	}
}

func BenchmarkCall(b *testing.B) {
	l := &ledger{onAudit: func(_ context.Context, req *testapi.BalanceRequest) (*testapi.BalanceResponse, error) {
		return &testapi.BalanceResponse{Amount: int64(len(req.GetAccount()))}, nil
	}}
	srv := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(srv, l)
	for name, client := range map[string]interface {
		Audit(context.Context, *testapi.BalanceRequest) (*testapi.BalanceResponse, error)
	}{
		"direct":           l,
		"inproc":           dial(b, l),
		"connectinprocess": testapiconnect.NewLedgerClient(connect.NewClient(connectinprocess.New(srv))),
	} {
		b.Run(name, func(b *testing.B) {
			ctx, req := b.Context(), &testapi.BalanceRequest{Account: "account"}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := client.Audit(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
