// Package inproc calls the methods of a connect.Server from another module of the same
// process, through the generated client of the contract and inside the database
// transaction of the caller.
package inproc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/internal/contract"
	"github.com/legrch/netgex/internal/passed"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
	"github.com/legrch/netgex/rpc"
)

// Protocol is what connect.CallInfo.Protocol has on both sides of a call.
const Protocol = "inproc"

// Transport calls the methods it was opened with. Give it to connect.NewClient. The zero
// Transport is ready for that: modules that call each other get their clients first, are
// registered on a server then, and Open comes last. A Transport must not be copied.
//
// The method runs on the goroutine of the caller, through the interceptors of its
// server, and with the context of the caller, so it finds the transaction there. The
// request and the response are copied. The call is over when it returns; only an
// interceptor that gives up on a method and returns first can leave it running, see
// rpc.Method.Call. Do not use such an interceptor here: the transaction may end
// before the method does.
//
// The error of the method comes back unchanged inside the wrappers of this package and
// of connect.Client: errors.Is, errors.As and errx.Find see it, and == does not. See
// NotStarted for the outcome of a failed call. A panic goes on to the caller, unless an
// interceptor recovers it.
//
// Nothing here authenticates. That belongs to the transports of the network, and the
// rules about who owns what belong to the application. Give the calls between modules a
// connect.Server with an interceptor chain of its own, and register the same
// implementations there.
type Transport struct {
	open atomic.Pointer[map[string]target] // by procedure; nil before Open
}

// Open opens methods, bound by rpc.Bind, for the calls that begin after it. Their names
// do not matter: a client calls by the procedure. A call of any other method fails and
// names it. So does every call before Open, at once: it does not wait. Other goroutines
// may call while Open runs.
//
// inTransaction returns an error when ctx has no open transaction. A method whose
// option netgex.rpc.v1.method says joins_transaction is refused then, before its
// interceptors run. It may be nil when no method says so. Other methods run either way,
// and in the transaction of the caller when they look for one in the context.
//
// Open fails, naming the method, when one is not bound, when its option contradicts
// itself or does not list INPROC, and when it joins a transaction and inTransaction is
// nil. It fails too when the transport is open already. A failed Open changes nothing.
// Treat an error as fatal.
func (t *Transport) Open(methods map[string]rpc.Method, inTransaction func(context.Context) error) error {
	open := make(map[string]target, len(methods))
	for name, method := range methods {
		desc := method.Descriptor()
		if desc == nil {
			return fmt.Errorf("inproc: the method of %q is not bound", name)
		}
		if err := contract.CheckTransport(desc, rpcv1.Transport_TRANSPORT_INPROC); err != nil {
			return fmt.Errorf("inproc: %w", err)
		}
		to, procedure := target{method: method}, method.Spec().Procedure
		if contract.Options(desc).GetJoinsTransaction() {
			if inTransaction == nil {
				return fmt.Errorf("inproc: %s joins the transaction of its caller, and there is no check for one", procedure)
			}
			to.inTransaction = inTransaction
		}
		open[procedure] = to
	}
	if !t.open.CompareAndSwap(nil, &open) {
		return errors.New("inproc: the transport is open already")
	}
	return nil
}

// NotStarted reports whether err, as a client over a Transport returned it, means that
// the method did not receive its request, and so had no effect: the context ended
// before, an interceptor refused the call, there was no transaction, or the method or
// the transport is not open. It is the rule of rpc.Method.Call. After any other error
// the method may have taken effect, also when the error is that of a context.
//
// Ask right where the call was made. The answer is about the call that err came from,
// and a plain Go function that makes two calls hides which one that was:
//
//	func transfer(ctx context.Context) error {
//		if _, err := ledger.Post(ctx, debit); err != nil {
//			return err
//		}
//		_, err := ledger.Post(ctx, credit)
//		return err
//	}
//
//	err := transfer(ctx)
//	inproc.NotStarted(err) // wrong: true when credit did not start, and debit took effect
//
// A method called through a Transport does not have this problem: the error it returns
// is one of a method that started, whatever its own calls did. NotStarted looks through
// the wrappers of one error, and not into several joined ones.
func NotStarted(err error) bool {
	for several := false; err != nil && !several; err, several = passed.Next(err) {
		if from, ok := err.(*passed.Error); ok {
			return !from.Started
		}
	}
	return false
}

type target struct {
	method        rpc.Method
	inTransaction func(context.Context) error // nil when the method does not join one
}

// NewClientStream implements connect.Transport.
func (t *Transport) NewClientStream(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
	open := t.open.Load()
	if open == nil {
		return nil, &passed.Error{Err: fmt.Errorf("inproc: %s was called before Open", spec.Procedure)}
	}
	if spec.StreamType != connect.StreamTypeUnary {
		return nil, &passed.Error{Err: fmt.Errorf("inproc: %s streams, and only unary methods open", spec.Procedure)}
	}
	to, ok := (*open)[spec.Procedure]
	if !ok {
		return nil, &passed.Error{Err: fmt.Errorf("inproc: %s is not open", spec.Procedure)}
	}
	if to.inTransaction != nil {
		if err := to.inTransaction(ctx); err != nil {
			return nil, &passed.Error{Err: fmt.Errorf("inproc: %s joins the transaction of its caller: %w", spec.Procedure, err)}
		}
	}
	return &stream{ctx: ctx, method: to.method}, nil
}

// stream is one call. The method runs in Receive, on its goroutine, where the message for
// the response is known. The request is copied there too, so whoever drives a stream by
// hand leaves the request as it is until Receive has returned.
//
// One goroutine may send while another receives, as connect allows, and any may close.
// Close ends a Receive that waits for the request. It does not stop a method that runs:
// the method has the context of the caller itself, which outlives the call, as a method
// may leave work there for the end of the transaction. End that context to stop it.
type stream struct {
	ctx    context.Context //nolint:containedctx // of the call that the stream is
	method rpc.Method

	mu       sync.Mutex
	request  proto.Message
	noMore   bool          // the client sends nothing more
	closed   bool          // by the client
	received bool          // Receive took the call
	over     bool          // the call has ended
	changed  chan struct{} // for a Receive that waits, or nil
}

func (*stream) SendHeaders() error { return nil }

func (s *stream) Send(msg any) error {
	request, ok := msg.(proto.Message)
	if !ok {
		return s.failed(fmt.Errorf("the request %T is not a protobuf message", msg))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.over:
		return io.EOF
	case s.closed || s.noMore:
		return s.failed(errors.New("a request after the end of sending"))
	case s.request != nil:
		return s.failed(errors.New("a unary method takes one request"))
	}
	s.request = request
	s.wake()
	return nil
}

func (s *stream) CloseSend() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noMore = true
	s.wake()
	return nil
}

func (s *stream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.wake()
	return nil
}

// wake needs the lock.
func (s *stream) wake() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

// take waits for the request. The usual client has sent it before.
func (s *stream) take() (proto.Message, error) {
	for {
		s.mu.Lock()
		request, noMore, closed := s.request, s.noMore, s.closed
		var changed chan struct{}
		if request == nil && !noMore && !closed {
			changed = make(chan struct{})
			s.changed = changed
		}
		s.mu.Unlock()
		switch {
		case closed:
			return nil, s.failed(fmt.Errorf("the client closed the call: %w", context.Canceled))
		case request != nil:
			return request, nil
		case noMore:
			return nil, s.failed(errors.New("there is no request"))
		}
		select {
		case <-changed:
		case <-s.ctx.Done():
			return nil, &passed.Error{Err: s.ctx.Err()}
		}
	}
}

func (s *stream) Receive(msg any) error {
	s.mu.Lock()
	again := s.received
	s.received = true
	s.mu.Unlock()
	if again {
		return io.EOF
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.over = true
	}()
	response, ok := msg.(proto.Message)
	if !ok {
		return s.failed(fmt.Errorf("the response %T is not a protobuf message", msg))
	}
	sent, err := s.take()
	if err != nil {
		return err
	}
	return s.call(sent, response)
}

// call runs the method.
func (s *stream) call(sent, response proto.Message) error {
	info := &connect.CallInfo{Protocol: Protocol}
	client, _ := connect.CallInfoForClientContext(s.ctx)
	if client != nil {
		client.Spec, client.Protocol = s.method.Spec(), Protocol
		copyHeader(info.RequestHeader(), client.RequestHeader())
	}
	started := false // written by the decoder, which ends before the call returns
	answer, err := s.method.CallWithHeaders(s.ctx, info, func(request proto.Message) error {
		err := copyMessage(request, sent)
		started = err == nil
		return err
	})
	if err != nil {
		return &passed.Error{Err: err, Started: started}
	}
	if client != nil {
		copyHeader(client.ResponseHeader(), answer.Header)
		copyHeader(client.ResponseTrailer(), answer.Trailer)
	}
	if err := copyMessage(response, answer.Message); err != nil {
		return &passed.Error{Err: err, Started: started}
	}
	return nil
}

// failed is for a client that does not fit the method.
func (s *stream) failed(err error) error {
	return &passed.Error{Err: fmt.Errorf("inproc: %s: %w", s.method.Spec().Procedure, err)}
}

func copyMessage(to, from proto.Message) error {
	want, got := to.ProtoReflect().Descriptor(), from.ProtoReflect().Descriptor()
	if want != got {
		return fmt.Errorf("inproc: the message is a %s, want a %s", got.FullName(), want.FullName())
	}
	proto.Reset(to)
	proto.Merge(to, from)
	return nil
}

func copyHeader(to, from *connect.Header) {
	for key, values := range from.All() {
		to.SetValues(key, slices.Clone(values))
	}
}
