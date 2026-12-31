// Package stream calls the methods of a connect.Server over one stream of bytes,
// such as the stdin and stdout of a program that a parent process started. Such a
// program needs no port. Server.Serve serves one stream, and a Client calls it.
// Methods are unary.
//
// # The wire
//
// A frame is the length of its body in 4 bytes, big endian, and then the body: one
// JSON object. A body of length 0, or longer than the limit of the side that reads
// it, ends the connection.
//
// The first frame of the client is {"protocol":1,"version":"<of the application>"}.
// The server answers with the same and its own version, or with {"error":{...}} and
// ends the connection. Protocol and version have to be equal: a peer of another
// version is refused before any call.
//
// Then the client sends
//
//	{"id":<uint64>,"method":"<name>","params":{...}}  a call
//	{"cancel":<id>}                                   its cancellation
//
// and the server answers each call once, in any order, with
//
//	{"id":<id>,"result":{...}}
//	{"id":<id>,"error":{"code":"<connect code>","reason":"...","message":"...","metadata":{...},"outcome":"unknown"}}
//
// Reason and metadata are left out when there are none. "outcome" says what the
// error tells of the effect of the call: "not_started" promises that the method did
// not begin, and "unknown" that it began and the server made the error itself, for a
// panic, an error that nothing classifies, a deadline, the end of the stream or an
// answer too long, so it may have taken effect. An error without it is a refusal
// that the method answered. Another word is a malformed frame. Params and result
// are protobuf JSON. An id that is in use twice, an object of another shape or
// broken JSON ends the connection.
//
// Nothing here authenticates: whoever holds the stream may call every method it
// serves.
package stream

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"time"
)

// Protocol is what connect.CallInfo.Protocol has in a call that a Server runs.
const Protocol = "stream"

// protocol is the version of the wire.
const protocol = 1

// Mode says beside which other calls of its stream a method runs.
type Mode int

const (
	// Parallel runs beside other calls.
	Parallel Mode = iota
	// Ordered methods run one after another in the order their calls arrived, beside
	// parallel ones.
	Ordered
	// Alone runs when nothing else does. Calls that arrive after it wait for it.
	Alone
)

// Option configures a Server or a Client.
type Option func(*options)

type options struct {
	maxFrame    int
	handshake   time.Duration
	drain       time.Duration
	concurrency int
	waiting     int
	mode        func(string) Mode
	logger      *slog.Logger
}

const (
	defaultMaxFrame    = 4 << 20
	defaultHandshake   = 10 * time.Second
	defaultDrain       = 10 * time.Second
	defaultConcurrency = 8
	defaultWaiting     = 64
)

// WithMaxFrame sets the longest body of a frame, sent or received. The default is
// 4 MiB. A longer frame that arrives ends the connection. A request over the limit is
// not sent, and a call whose answer is over it fails with resource_exhausted.
func WithMaxFrame(size int) Option { return func(o *options) { o.maxFrame = size } }

// WithHandshakeTimeout sets how long the handshake may take. The default is 10 s.
func WithHandshakeTimeout(d time.Duration) Option { return func(o *options) { o.handshake = d } }

// WithConcurrency sets how many calls of a stream a Server runs side by side. The
// default is 8. A Client ignores it.
func WithConcurrency(calls int) Option { return func(o *options) { o.concurrency = calls } }

// WithMaxWaiting sets how many calls of a stream may wait to run; a Server refuses
// the next with resource_exhausted. The default is 64. A Client ignores it.
func WithMaxWaiting(calls int) Option { return func(o *options) { o.waiting = calls } }

// WithMode gives each method its Mode, by its name. New asks once for every
// method. Without it every method is Parallel. A Client ignores it.
func WithMode(mode func(name string) Mode) Option { return func(o *options) { o.mode = mode } }

// WithDrainTimeout sets how long Server.Serve lets the running calls finish, and
// writes their answers, at its end before it cancels them. What is not written by
// then, the answers of the canceled calls among it, gets one more second. The
// default is 10 s. A Client ignores it.
func WithDrainTimeout(d time.Duration) Option { return func(o *options) { o.drain = d } }

// WithLogger sets where a Server writes the causes of internal errors and the
// panics, which the client does not get. The default is slog.Default. A Client
// ignores it.
func WithLogger(logger *slog.Logger) Option { return func(o *options) { o.logger = logger } }

func newOptions(opts []Option) (options, error) {
	o := options{
		maxFrame: defaultMaxFrame, handshake: defaultHandshake, drain: defaultDrain,
		concurrency: defaultConcurrency, waiting: defaultWaiting,
	}
	for _, opt := range opts {
		opt(&o)
	}
	switch {
	case o.maxFrame <= 0 || uint64(o.maxFrame) > math.MaxUint32:
		return o, errors.New("stream: the limit of a frame does not fit 4 bytes")
	case o.handshake <= 0 || o.drain < 0:
		return o, errors.New("stream: not a time limit")
	case o.concurrency <= 0 || o.waiting < 0:
		return o, errors.New("stream: not a limit of calls")
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	return o, nil
}

const header = 4 // the bytes of the length

var errTooLong = errors.New("stream: a frame is over the limit")

// readFrame returns the body of the next frame. The error is io.EOF itself only when
// the stream ended between two frames.
func readFrame(r io.Reader, limit int) ([]byte, error) {
	var length [header]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(length[:])
	switch {
	case n == 0:
		return nil, errors.New("stream: an empty frame")
	case uint64(n) > uint64(limit): //nolint:gosec // the limit is positive
		return nil, errTooLong
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return body, nil
}

// frame returns message as a frame, to be written by one Write.
func frame(message any, limit int) ([]byte, error) {
	body, err := json.Marshal(message)
	if err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	if len(body) > limit {
		return nil, errTooLong
	}
	out := make([]byte, header, header+len(body))
	binary.BigEndian.PutUint32(out, uint32(len(body))) //nolint:gosec // within the limit, which fits
	return append(out, body...), nil
}

var errShape = errors.New("stream: a frame of an unknown shape")

// object reads a body that has to be one JSON object.
func object(body []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("stream: not a JSON object: %w", err)
	}
	if fields == nil {
		return nil, errShape
	}
	return fields, nil
}

// field reads the value of a key that has to be there and not be null.
func field(fields map[string]json.RawMessage, key string, to any) error {
	value, ok := fields[key]
	if !ok || string(value) == "null" || json.Unmarshal(value, to) != nil {
		return errShape
	}
	return nil
}

type hello struct {
	Protocol uint64 `json:"protocol"`
	Version  string `json:"version"`
}

func readHello(fields map[string]json.RawMessage) (h hello, err error) {
	if len(fields) != 2 || field(fields, "protocol", &h.Protocol) != nil || field(fields, "version", &h.Version) != nil {
		return h, errShape
	}
	return h, nil
}

// wireError is the error of an answer.
type wireError struct {
	Code     string            `json:"code"`
	Reason   string            `json:"reason,omitempty"`
	Message  string            `json:"message"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Outcome  *string           `json:"outcome,omitempty"`
}

// The words of wireError.Outcome.
const (
	outcomeNotStarted = "not_started"
	outcomeUnknown    = "unknown"
)

func readError(value json.RawMessage) (e wireError, err error) {
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&e) != nil || e.Code == "" ||
		e.Outcome != nil && *e.Outcome != outcomeNotStarted && *e.Outcome != outcomeUnknown {
		return e, errShape
	}
	return e, nil
}

type errorAnswer struct {
	ID    *uint64   `json:"id,omitempty"` // none in the handshake
	Error wireError `json:"error"`
}

// closeIf closes a stream that can be closed, and reports whether it could.
func closeIf(stream any) bool {
	closer, ok := stream.(io.Closer)
	if ok {
		_ = closer.Close()
	}
	return ok
}

// patience is how long the end of a connection waits for what should end at once.
const patience = time.Second

// wait waits for done, for a time: a Close does not always end a blocked read. It
// reports whether done came.
func wait(done <-chan struct{}) bool {
	timer := time.NewTimer(patience)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}
