package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/errx"
)

var (
	// ErrNotStarted is in the error of a call whose method did not begin, so it had
	// no effect: the call was not written whole, or the server said so.
	ErrNotStarted = errors.New("stream: the call did not start")
	// ErrOutcomeUnknown is in the error of a call that was sent and whose effect
	// nothing says: the method may have taken effect, or may yet. No answer came, the
	// server made the error after the method began, or the response cannot be read.
	ErrOutcomeUnknown = errors.New("stream: the outcome of the call is unknown")

	errClosed = errors.New("stream: the client is closed")
)

// callError says what became of a call that failed. It has one cause, so that
// errx.Find looks through it.
type callError struct{ outcome, err error }

func (e *callError) Error() string        { return e.outcome.Error() + ": " + e.err.Error() }
func (e *callError) Is(target error) bool { return target == e.outcome }
func (e *callError) Unwrap() error        { return e.err }

func notStarted(err error) error { return &callError{ErrNotStarted, err} }
func unknown(err error) error    { return &callError{ErrOutcomeUnknown, err} }

// Client calls the methods of a Server. NewClient makes it. Any number of
// goroutines may use it.
type Client struct {
	r       io.Reader
	w       io.Writer
	options options

	wake    chan struct{} // the queue grew
	quit    chan struct{} // no more calls are written
	drop    chan struct{} // nothing more is waited for
	read    chan struct{} // the reader has returned
	written chan struct{} // the writer has returned

	mu      sync.Mutex
	last    uint64
	pending map[uint64]*pending
	queue   []*job // to write
	broken  error  // why no more calls are taken
	dropped bool   // r is let go of, and the calls are answered
}

type pending struct {
	id     uint64
	job    *job
	answer chan answer // takes one
}

type job struct {
	data           []byte
	call           *pending // nil for a cancellation
	taken, written bool     // by the writer
}

type answer struct {
	result json.RawMessage
	err    error
}

// NewClient makes the handshake on a stream to a Server, whose version has to be
// version, within the handshake timeout and ctx. The client then reads r and writes
// w until Close, which the end of ctx does not do for it. When r and w are
// io.Closers it closes them when the connection breaks, r up to a second later than
// w after a failed write, so that answers that have arrived are still read; a read or
// a write that this does not end stays behind on its goroutine. w must not keep back what was written
// to it, as a bufio.Writer does.
//
// A server that refuses the client is an error like that of a refused call, see
// Client.Call.
func NewClient(ctx context.Context, r io.Reader, w io.Writer, version string, opts ...Option) (*Client, error) {
	o, err := newOptions(opts)
	if err != nil {
		return nil, err
	}
	if err := handshake(ctx, r, w, version, o); err != nil {
		closeIf(w)
		closeIf(r)
		return nil, err
	}
	c := &Client{
		r: r, w: w, options: o, pending: map[uint64]*pending{},
		wake: make(chan struct{}, 1), quit: make(chan struct{}), drop: make(chan struct{}),
		read: make(chan struct{}), written: make(chan struct{}),
	}
	go c.reader()
	go c.writer()
	return c, nil
}

func handshake(ctx context.Context, r io.Reader, w io.Writer, version string, o options) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan struct{})
	var result error
	go func() {
		defer close(done)
		result = greet(r, w, hello{protocol, version}, o.maxFrame)
	}()
	timer := time.NewTimer(o.handshake)
	defer timer.Stop()
	var err error
	select {
	case <-done:
		return result
	case <-ctx.Done():
		err = fmt.Errorf("stream: handshake: %w", ctx.Err())
	case <-timer.C:
		err = errors.New("stream: the handshake took too long")
	}
	written, read := closeIf(w), closeIf(r)
	if written && read {
		wait(done)
	}
	return err
}

func greet(r io.Reader, w io.Writer, ours hello, limit int) error {
	data, err := frame(ours, limit)
	if err != nil {
		return err
	}
	if _, failed := w.Write(data); failed != nil {
		return fmt.Errorf("stream: handshake: %w", failed)
	}
	body, err := readFrame(r, limit)
	if err != nil {
		return fmt.Errorf("stream: handshake: %w", err)
	}
	fields, err := object(body)
	if err != nil {
		return err
	}
	if value, ok := fields["error"]; ok && len(fields) == 1 {
		refusal, unread := readError(value)
		if unread != nil {
			return unread
		}
		return refused(refusal)
	}
	theirs, err := readHello(fields)
	if err == nil && theirs != ours {
		err = errors.New("stream: the server has another protocol or version")
	}
	return err
}

// Call calls method, the name it has on the server, with req and fills resp.
//
// A refusal of the server is an error that errx.Find classifies, with the reason,
// the public message and the metadata of the answer and the domain "stream". A
// *connect.Error in it, found by errors.As, has the code, and the reason and the
// metadata in a google.rpc.ErrorInfo.
//
// When the method did not begin, the error matches ErrNotStarted. When the call was
// sent and no answer came, because the connection broke or ctx ended first, it
// matches ErrOutcomeUnknown; the error of ctx is in it too, and the server is told
// of the cancellation. It matches ErrOutcomeUnknown too when the method began and
// the server made the error itself, such as for a panic or an error that nothing
// classifies, and when the answer of the method does not fill resp. The two exclude
// each other, and a refusal that the method itself answered matches neither.
func (c *Client) Call(ctx context.Context, method string, req, resp proto.Message) error {
	if err := ctx.Err(); err != nil {
		return notStarted(err)
	}
	params, err := protojson.Marshal(req)
	if err != nil {
		return notStarted(fmt.Errorf("stream: the request: %w", err))
	}
	p, err := c.enqueue(method, params)
	if err != nil {
		return notStarted(err)
	}
	var got answer
	select {
	case got = <-p.answer:
	case <-ctx.Done():
		var answered bool
		if got, answered = c.giveUp(p, ctx.Err()); !answered {
			return got.err
		}
	}
	if got.err != nil {
		return got.err
	}
	if err := protojson.Unmarshal(got.result, resp); err != nil {
		return unknown(fmt.Errorf("stream: the response of %s: %w", method, err))
	}
	return nil
}

type request struct {
	ID     uint64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (c *Client) enqueue(method string, params []byte) (*pending, error) {
	c.mu.Lock()
	c.last++
	p := &pending{id: c.last, answer: make(chan answer, 1)}
	c.mu.Unlock()
	data, err := frame(request{p.id, method, params}, c.options.maxFrame)
	if err != nil {
		return nil, err
	}
	p.job = &job{data: data, call: p}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken != nil {
		return nil, c.broken
	}
	c.pending[p.id] = p
	c.push(p.job)
	return p, nil
}

// push needs the lock.
func (c *Client) push(j *job) {
	c.queue = append(c.queue, j)
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// giveUp ends a call whose context ended. answered reports that the answer came
// first, and stands.
func (c *Client) giveUp(p *pending, cause error) (got answer, answered bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case got = <-p.answer:
		return got, true
	default:
	}
	delete(c.pending, p.id)
	if !p.job.taken {
		c.queue = slices.DeleteFunc(c.queue, func(j *job) bool { return j == p.job })
		return answer{err: notStarted(cause)}, false
	}
	if c.broken == nil {
		if data, err := frame(map[string]uint64{"cancel": p.id}, c.options.maxFrame); err == nil {
			c.push(&job{data: data})
		}
	}
	return answer{err: unknown(cause)}, false
}

// deliver answers a call once. It needs the lock.
func (c *Client) deliver(p *pending, got answer) {
	if c.pending[p.id] == p {
		delete(c.pending, p.id)
		p.answer <- got
	}
}

func (c *Client) writer() {
	defer close(c.written)
	for {
		c.mu.Lock()
		if c.broken != nil {
			c.mu.Unlock()
			return
		}
		if len(c.queue) == 0 {
			c.mu.Unlock()
			select {
			case <-c.wake:
			case <-c.quit:
			}
			continue
		}
		next := c.queue[0]
		c.queue = c.queue[1:]
		next.taken = true
		c.mu.Unlock()
		c.write(next)
	}
}

func (c *Client) write(next *job) {
	n, err := c.w.Write(next.data)
	if err == nil && n < len(next.data) {
		err = io.ErrShortWrite
	}
	var cause error
	if err != nil {
		cause = fmt.Errorf("stream: write: %w", err)
	}
	whole := n >= len(next.data) // else the peer cannot have the frame
	c.mu.Lock()
	next.written = whole
	if next.call != nil {
		switch {
		case !whole:
			c.deliver(next.call, answer{err: notStarted(cause)})
		case c.dropped:
			c.deliver(next.call, answer{err: unknown(c.broken)})
		}
	}
	first := cause != nil && c.stop(cause)
	c.mu.Unlock()
	if cause == nil {
		return
	}
	if first {
		closeIf(c.w)
	}
	// Answers that have arrived may stand in r yet: the reader goes on for a while
	timer := time.NewTimer(patience)
	defer timer.Stop()
	select {
	case <-c.read:
	case <-c.drop:
	case <-timer.C:
	}
	c.fail(cause)
}

// stop takes no more calls and answers those that were not taken. It needs the
// lock, and reports whether it was the first, who has to close w.
func (c *Client) stop(cause error) bool {
	if c.broken != nil {
		return false
	}
	c.broken = cause
	for _, p := range slices.Collect(maps.Values(c.pending)) {
		if !p.job.taken {
			c.deliver(p, answer{err: notStarted(cause)})
		}
	}
	c.queue = nil
	close(c.quit)
	return true
}

// fail breaks the connection and answers every call that waits.
func (c *Client) fail(cause error) {
	c.mu.Lock()
	if c.dropped {
		c.mu.Unlock()
		return
	}
	first := c.stop(cause)
	c.dropped = true
	close(c.drop)
	_, closable := c.w.(io.Closer)
	for _, p := range slices.Collect(maps.Values(c.pending)) {
		// Of a write that has not ended, the writer knows how much was written
		if p.job.written || !closable {
			c.deliver(p, answer{err: unknown(c.broken)})
		}
	}
	c.mu.Unlock()
	if first {
		closeIf(c.w)
	}
	closeIf(c.r)
}

func (c *Client) reader() {
	defer close(c.read)
	for {
		body, err := readFrame(c.r, c.options.maxFrame)
		if err == nil {
			err = c.receive(body)
		}
		if err != nil {
			c.fail(fmt.Errorf("stream: the connection ended: %w", err))
			c.settle()
			return
		}
	}
}

func (c *Client) receive(body []byte) error {
	fields, err := object(body)
	if err != nil {
		return err
	}
	var id uint64
	if len(fields) != 2 || field(fields, "id", &id) != nil {
		return errShape
	}
	var got answer
	if value, ok := fields["error"]; ok {
		failure, err := readError(value)
		if err != nil {
			return err
		}
		got.err = refused(failure)
		if word := failure.Outcome; word != nil && *word == outcomeNotStarted {
			got.err = notStarted(got.err)
		} else if word != nil {
			got.err = unknown(got.err)
		}
	} else if got.result = fields["result"]; got.result == nil {
		return errShape
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// An answer for a call that was given up is dropped
	if p, ok := c.pending[id]; ok {
		if !p.job.taken {
			return fmt.Errorf("stream: an answer to the call %d, which was not sent", id)
		}
		c.deliver(p, got)
	}
	return nil
}

// Close ends the connection. The calls that wait for an answer fail. It closes w
// and then r, when they are io.Closers, and returns nil.
func (c *Client) Close() error {
	c.fail(errClosed)
	c.settle()
	if _, ok := c.r.(io.Closer); ok {
		wait(c.read)
	}
	return nil
}

// settle answers, after fail, the call whose write the end of w did not end.
func (c *Client) settle() {
	if wait(c.written) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range slices.Collect(maps.Values(c.pending)) {
		c.deliver(p, answer{err: unknown(c.broken)})
	}
}

const (
	domain    = "stream" // of the refusals a client gets
	maxFields = 8        // errx takes no more
)

var (
	reasonPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,62}$`) // of errx
	fieldPattern  = regexp.MustCompile(`^[a-z][a-zA-Z0-9_]{1,63}$`)    // of errx
)

var kinds = func() map[connect.Code]errx.Kind {
	byCode := make(map[connect.Code]errx.Kind, len(codes))
	for kind, code := range codes {
		byCode[code] = kind
	}
	return byCode
}()

// refused is the error of an answer: an errx.Error whose cause is a *connect.Error.
func refused(e wireError) error {
	var code connect.Code
	if err := code.UnmarshalText([]byte(e.Code)); err != nil {
		code = connect.CodeUnknown
	}
	remote := connect.NewError(code, e.Message).WithRemote()
	if e.Reason != "" {
		info := &errdetails.ErrorInfo{Reason: e.Reason, Domain: domain, Metadata: e.Metadata}
		if detail, err := connectproto.NewErrorDetail(info); err == nil {
			remote = remote.WithDetail(detail)
		}
	}
	if !reasonPattern.MatchString(e.Reason) {
		return errx.New(kinds[code], e.Message).Cause(remote)
	}
	var keys []string
	for _, key := range slices.Sorted(maps.Keys(e.Metadata)) {
		if fieldPattern.MatchString(key) && len(keys) < maxFields {
			keys = append(keys, key)
		}
	}
	failure := errx.Define(kinds[code], domain, e.Reason, e.Message, errx.Fields(keys...)).Cause(remote)
	for _, key := range keys {
		failure = failure.With(key, e.Metadata[key])
	}
	return failure
}
