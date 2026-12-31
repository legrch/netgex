package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/safe"
	"github.com/legrch/netgex/rpc"
)

// Server serves methods on streams. New makes it.
type Server struct {
	methods map[string]served
	version string
	options options
}

type served struct {
	method rpc.Method
	mode   Mode
}

// New returns a server of methods, bound by rpc.Bind, under the names they are
// called by. version is the text of the application that a client has to have too.
//
// Every method given is served, whatever the options of its contract, one marked
// internal too: rpc.IsInternal tells which that is, so leave it out of methods, or
// refuse its callers in an interceptor, when strangers can hold the stream.
func New(methods map[string]rpc.Method, version string, opts ...Option) (*Server, error) {
	o, err := newOptions(opts)
	if err != nil {
		return nil, err
	}
	s := &Server{methods: make(map[string]served, len(methods)), version: version, options: o}
	for name, method := range methods {
		if name == "" || method.Descriptor() == nil {
			return nil, fmt.Errorf("stream: the method of %q has no name or is not bound", name)
		}
		mode := Parallel
		if o.mode != nil {
			mode = o.mode(name)
		}
		if mode < Parallel || mode > Alone {
			return nil, fmt.Errorf("stream: %q has no such mode", name)
		}
		s.methods[name] = served{method, mode}
	}
	return s, nil
}

// Serve serves the calls that come from r and writes the answers to w, one stream
// at a time: the limits and the modes are of this stream alone. It may be called
// for many streams at once, such as the accepted connections of a listener, each as
// r and w.
//
// The methods run through the interceptors of their server with the values of ctx.
// A cancellation by the client cancels the context of a running call, and a call
// that still waits never runs.
//
// At the end of the stream or of ctx Serve takes no more calls, answers the waiting
// ones unavailable and not started, lets the running ones finish and writes the
// answers within the drain timeout, cancels what still runs then, and returns when
// that has returned. It returns nil
// when the stream ended between two frames, the cause of ctx when that ended first,
// and else the fault.
//
// Serve closes r, when it is an io.Closer, if it still reads it at the end, and w
// too when it returns an error, so that the peer learns of the end. A read of an r
// that is not an io.Closer, or whose Close does not end it, such as that of an
// inherited stdin, stays behind on a goroutine of its own until the stream gives
// something or ends. So does a write to a w that the peer does not read and that
// cannot be closed. w must not keep back what was written to it, as a bufio.Writer
// does.
//
// A write to the stdout or stderr of the program whose reader has gone raises
// SIGPIPE, which ends the program before anything is drained. So while Serve runs
// and w is an *os.File it has that signal notified, and the write fails instead.
// Children of the program do not inherit that.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	c := &session{
		server: s, base: context.WithoutCancel(ctx), running: map[uint64]*call{},
		in: make(chan incoming), out: make(chan []byte), failed: make(chan error, 1), done: make(chan finished),
		stop: make(chan struct{}), read: make(chan struct{}), written: make(chan struct{}),
		r: r, w: w,
	}
	if _, file := w.(*os.File); file {
		// Nothing reads the channel: the failed write says all
		broken := make(chan os.Signal, 1)
		signal.Notify(broken, syscall.SIGPIPE)
		defer signal.Stop(broken)
	}
	go c.reader()
	go c.writer()
	c.loop(ctx)
	c.close()
	return c.result
}

// session is one stream. loop owns its state; the reader, the writer and the calls
// talk to it through the channels.
type session struct {
	server *Server
	base   context.Context //nolint:containedctx // the values of the context of Serve, for the calls
	r      io.Reader
	w      io.Writer

	in     chan incoming
	out    chan []byte
	failed chan error
	done   chan finished
	stop   chan struct{} // nothing more is read
	read   chan struct{} // the reader has returned
	// written is closed when the writer has returned
	written chan struct{}

	shaken         bool
	deaf           bool // no more frames are taken from the reader
	mute           bool // nothing more can be written
	ending         bool
	result         error
	waiting        []*call
	running        map[uint64]*call
	ordered, alone bool // one such call runs
	outbox         [][]byte
	writing        bool // the writer may still write what it took last
}

type incoming struct {
	body []byte
	err  error
}

type call struct {
	id     uint64
	served served
	params json.RawMessage
	cancel context.CancelFunc
}

type finished struct {
	id    uint64
	frame []byte
	err   error // the answer cannot be sent
}

func (c *session) reader() {
	defer close(c.read)
	for {
		body, err := readFrame(c.r, c.server.options.maxFrame)
		select {
		case c.in <- incoming{body, err}:
		case <-c.stop:
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *session) writer() {
	defer close(c.written)
	for data := range c.out {
		if data == nil { // the end of flush
			continue
		}
		n, err := c.w.Write(data)
		if err == nil && n < len(data) {
			err = io.ErrShortWrite
		}
		if err != nil {
			c.failed <- err
			return
		}
	}
}

// outboxLimit is how many answers may wait for the writer before no more frames are read.
const outboxLimit = 64

func (c *session) loop(ctx context.Context) {
	handshake := time.NewTimer(c.server.options.handshake)
	defer handshake.Stop()
	drain := time.NewTimer(c.server.options.drain)
	drain.Stop() // until the end begins
	defer drain.Stop()
	draining, expired := false, false
	over := ctx.Done()
	for c.busy(expired) {
		in, out, next := c.ready()
		late := handshake.C
		if c.shaken || c.ending {
			late = nil
		}
		select {
		case <-over:
			over = nil
			c.end(context.Cause(ctx))
		case got := <-in:
			c.receive(got)
		case out <- next:
			// An empty one is taken only when the write before it has ended
			if c.writing = next != nil; c.writing {
				c.outbox = c.outbox[1:]
			}
		case err := <-c.failed:
			c.silence(fmt.Errorf("stream: write: %w", err))
		case f := <-c.done:
			c.finish(f)
		case <-late:
			c.deaf = true
			c.end(errors.New("stream: the handshake took too long"))
		case <-drain.C:
			expired = true
			c.cancelAll()
		}
		if c.ending && !draining {
			draining = true
			drain.Reset(c.server.options.drain)
		}
	}
}

// busy reports whether the loop goes on: its end waits for the running calls, and
// until the drain timeout has expired for the answers.
func (c *session) busy(expired bool) bool {
	return !c.ending || len(c.running) > 0 || !expired && (len(c.outbox) > 0 || c.writing)
}

func (c *session) cancelAll() {
	for _, running := range c.running {
		running.cancel()
	}
}

// ready returns the channels that loop may use now: a nil one is never ready.
func (c *session) ready() (in <-chan incoming, out chan<- []byte, next []byte) {
	if !c.deaf && len(c.outbox) <= outboxLimit {
		in = c.in
	}
	switch {
	case len(c.outbox) > 0:
		out, next = c.out, c.outbox[0]
	case c.ending && c.writing:
		out = c.out
	}
	return in, out, next
}

// close writes what is left and lets go of the stream.
func (c *session) close() {
	close(c.stop)
	c.flush()
	close(c.out)
	if !wait(c.written) && closeIf(c.w) {
		wait(c.written)
	}
	if c.result != nil {
		closeIf(c.w)
	}
	select {
	case <-c.read:
	default:
		if closeIf(c.r) {
			wait(c.read)
		}
	}
}

// flush has a short patience for what the loop did not write.
func (c *session) flush() {
	timer := time.NewTimer(patience)
	defer timer.Stop()
	for len(c.outbox) > 0 {
		select {
		case c.out <- c.outbox[0]:
			c.outbox = c.outbox[1:]
		case err := <-c.failed:
			c.silence(fmt.Errorf("stream: write: %w", err))
		case <-timer.C:
			c.silence(errors.New("stream: the answers were not read"))
		}
	}
	// The write of the last answer may fail yet: an empty one is taken after it
	if !c.mute {
		select {
		case err := <-c.failed:
			c.silence(fmt.Errorf("stream: write: %w", err))
		case c.out <- nil:
		case <-timer.C:
			c.silence(errors.New("stream: the answers were not read"))
		}
	}
}

// end takes no more calls. The first cause stays.
func (c *session) end(cause error) {
	if c.result == nil {
		c.result = cause
	}
	if c.ending {
		return
	}
	c.ending = true
	for _, waiting := range c.waiting {
		c.refuse(waiting.id, connect.CodeUnavailable, "the server is stopping")
	}
	c.waiting = nil
}

// silence is the end of a stream that cannot be written any more.
func (c *session) silence(cause error) {
	c.mute, c.outbox, c.writing = true, nil, false
	closeIf(c.w)
	c.end(cause)
}

// fault is the end of a stream whose peer does not keep to the wire.
func (c *session) fault(err error) {
	c.deaf = true
	c.end(err)
}

func (c *session) receive(got incoming) {
	switch {
	case got.err == io.EOF: //nolint:errorlint // only the bare one is a clean end
		c.deaf = true
		c.end(nil)
	case got.err != nil:
		c.fault(fmt.Errorf("stream: read: %w", got.err))
	case c.shaken:
		if err := c.request(got.body); err != nil {
			c.fault(err)
		}
	case !c.ending:
		c.greet(got.body)
	}
}

// greet answers the handshake.
func (c *session) greet(body []byte) {
	fields, err := object(body)
	if err != nil {
		c.fault(err)
		return
	}
	theirs, err := readHello(fields)
	if err != nil {
		c.fault(err)
		return
	}
	ours := hello{protocol, c.server.version}
	if theirs != ours {
		reason, message := "version_mismatch", "the peer has another version"
		if theirs.Protocol != protocol {
			reason, message = "protocol_mismatch", "the peer speaks another protocol"
		}
		c.send(errorAnswer{Error: wireError{
			Code: connect.CodeFailedPrecondition.String(), Reason: reason, Message: message, Outcome: new(outcomeNotStarted),
		}})
		c.fault(fmt.Errorf("stream: the client was refused: %s", message))
		return
	}
	c.shaken = true
	c.send(ours)
}

// request handles a call or a cancellation.
func (c *session) request(body []byte) error {
	fields, err := object(body)
	if err != nil {
		return err
	}
	var id uint64
	if len(fields) == 1 {
		if err := field(fields, "cancel", &id); err != nil {
			return err
		}
		c.cancel(id)
		return nil
	}
	var name string
	if len(fields) != 3 || field(fields, "id", &id) != nil || field(fields, "method", &name) != nil || fields["params"] == nil {
		return errShape
	}
	if _, taken := c.running[id]; taken || c.queued(id) >= 0 {
		return fmt.Errorf("stream: the id %d is in use twice", id)
	}
	method, ok := c.server.methods[name]
	switch {
	case c.ending:
		c.refuse(id, connect.CodeUnavailable, "the server is stopping")
	case !ok:
		c.refuse(id, connect.CodeUnimplemented, "no such method")
	default:
		c.waiting = append(c.waiting, &call{id: id, served: method, params: fields["params"]})
		c.dispatch()
		if i := c.queued(id); i >= 0 && len(c.waiting) > c.server.options.waiting {
			c.waiting = slices.Delete(c.waiting, i, i+1)
			c.refuse(id, connect.CodeResourceExhausted, "too many calls are waiting")
		}
	}
	return nil
}

func (c *session) queued(id uint64) int {
	return slices.IndexFunc(c.waiting, func(waiting *call) bool { return waiting.id == id })
}

func (c *session) cancel(id uint64) {
	if running, ok := c.running[id]; ok {
		running.cancel()
		return
	}
	if i := c.queued(id); i >= 0 {
		c.waiting = slices.Delete(c.waiting, i, i+1)
		c.refuse(id, connect.CodeCanceled, "canceled")
		c.dispatch()
	}
}

// dispatch starts the waiting calls that may run now, in the order they arrived. An
// Alone call that cannot start holds back everything after it.
func (c *session) dispatch() {
	kept := c.waiting[:0]
	for i, next := range c.waiting {
		mode := next.served.mode
		full := c.alone || len(c.running) >= c.server.options.concurrency
		if full || mode == Alone && (len(kept) > 0 || len(c.running) > 0) {
			kept = append(kept, c.waiting[i:]...)
			break
		}
		if mode == Ordered && c.ordered {
			kept = append(kept, next)
			continue
		}
		c.start(next)
	}
	clear(c.waiting[len(kept):])
	c.waiting = kept
}

func (c *session) start(next *call) {
	ctx, cancel := context.WithCancel(c.base)
	next.cancel = cancel
	c.running[next.id] = next
	c.ordered = c.ordered || next.served.mode == Ordered
	c.alone = next.served.mode == Alone
	go c.run(ctx, next)
}

func (c *session) finish(f finished) {
	done := c.running[f.id]
	done.cancel()
	delete(c.running, f.id)
	if done.served.mode == Ordered {
		c.ordered = false
	}
	c.alone = false
	switch {
	case f.err != nil:
		c.silence(f.err)
	case !c.mute:
		c.outbox = append(c.outbox, f.frame)
	}
	if !c.ending {
		c.dispatch()
	}
}

func (c *session) send(message any) {
	data, err := frame(message, c.server.options.maxFrame)
	switch {
	case err != nil:
		c.silence(err)
	case !c.mute:
		c.outbox = append(c.outbox, data)
	}
}

// refuse answers a call whose method did not start.
func (c *session) refuse(id uint64, code connect.Code, message string) {
	c.send(errorAnswer{ID: &id, Error: wireError{Code: code.String(), Message: message, Outcome: new(outcomeNotStarted)}})
}

// run is one call, on a goroutine of its own.
func (c *session) run(ctx context.Context, next *call) {
	var started, malformed bool // written by decode, which ends before the call returns
	var answer any
	logger := safe.Logger(c.server.options.logger)
	procedure := next.served.method.Spec().Procedure
	// A method may also end its goroutine, and the call is answered then too
	defer func() {
		if answer == nil {
			answer = errorAnswer{ID: &next.id, Error: internal(started)}
		}
		f := finished{id: next.id}
		f.frame, f.err = frame(answer, c.server.options.maxFrame)
		if f.err != nil {
			// One answer too long fails its own call and leaves the others alone
			logger.ErrorContext(ctx, "answer not sent", slog.String("procedure", procedure), slog.Any("error", f.err))
			f.frame, f.err = frame(errorAnswer{ID: &next.id, Error: wireError{
				Code: connect.CodeResourceExhausted.String(), Message: "the answer is too long", Outcome: serverMade(started),
			}}, c.server.options.maxFrame)
		}
		c.done <- f
	}()
	safe.Call(func() {
		response, err := next.served.method.Call(ctx, &connect.CallInfo{Protocol: Protocol}, func(request proto.Message) error {
			err := protojson.Unmarshal(next.params, request)
			started, malformed = err == nil, err != nil
			return err
		})
		var result []byte
		if err == nil && !malformed {
			result, err = protojson.Marshal(response)
		}
		switch {
		case malformed:
			answer = errorAnswer{ID: &next.id, Error: wireError{
				Code: connect.CodeInvalidArgument.String(), Message: "invalid arguments", Outcome: new(outcomeNotStarted),
			}}
		case err == nil:
			answer = resultAnswer{next.id, result}
		default:
			answer = errorAnswer{ID: &next.id, Error: classify(ctx, logger, procedure, err, started)}
		}
	}, func(value any, stack []byte) {
		logger.ErrorContext(ctx, "call panicked", slog.String("procedure", procedure),
			slog.String("panic", (&safe.Panic{Value: value}).What()), slog.String("stack", safe.Sites(stack)))
	})
}

type resultAnswer struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result"`
}

var codes = map[errx.Kind]connect.Code{
	errx.Unknown:         connect.CodeUnknown,
	errx.Invalid:         connect.CodeInvalidArgument,
	errx.NotFound:        connect.CodeNotFound,
	errx.Conflict:        connect.CodeAlreadyExists,
	errx.Precondition:    connect.CodeFailedPrecondition,
	errx.Aborted:         connect.CodeAborted,
	errx.Forbidden:       connect.CodePermissionDenied,
	errx.Unauthenticated: connect.CodeUnauthenticated,
	errx.Exhausted:       connect.CodeResourceExhausted,
	errx.Unavailable:     connect.CodeUnavailable,
	errx.Unimplemented:   connect.CodeUnimplemented,
	errx.Internal:        connect.CodeInternal,
}

// serverMade is the outcome of an error that the server itself made.
func serverMade(started bool) *string {
	if started {
		return new(outcomeUnknown)
	}
	return new(outcomeNotStarted)
}

func internal(started bool) wireError {
	return wireError{Code: connect.CodeInternal.String(), Message: "internal error", Outcome: serverMade(started)}
}

// classify is what the client is told of the error of a method: a refusal of the
// application keeps its code, reason and public text, and of anything else only the
// log has the cause.
func classify(ctx context.Context, logger *slog.Logger, procedure string, err error, started bool) wireError {
	if failure, ok := errx.Find(err); ok {
		code, known := codes[failure.Kind()]
		if !known {
			code = connect.CodeInternal
		}
		refusal := wireError{
			Code: code.String(), Reason: failure.Reason(), Message: failure.Message(),
			Metadata: failure.Metadata(),
		}
		if !started {
			refusal.Outcome = new(outcomeNotStarted)
		}
		return refusal
	}
	// The client canceled, or the drain ended, before the method had its request
	if !started && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return wireError{Code: connect.CodeCanceled.String(), Message: "canceled", Outcome: new(outcomeNotStarted)}
	}
	logger.ErrorContext(ctx, "call failed", slog.String("procedure", procedure), slog.Any("error", err))
	return internal(started)
}
