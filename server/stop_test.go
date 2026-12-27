package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/internal/passed"
)

// poisoned is an error of the application whose methods panic when the receiver
// is nil, which it is when a function returns a typed nil pointer as an error.
type poisoned struct{ code codes.Code }

func (p *poisoned) Error() string              { return p.code.String() }
func (p *poisoned) GRPCStatus() *status.Status { return status.New(p.code, "poisoned") }

func TestEndedByStop(t *testing.T) {
	const stopping, running = true, false

	assert.True(t, endedByStop(stopping, context.Canceled), "the server has begun to stop")
	assert.True(t, endedByStop(stopping, http.ErrServerClosed))
	assert.True(t, endedByStop(stopping, fmt.Errorf("server error: %w", grpc.ErrServerStopped)))
	assert.False(t, endedByStop(running, context.Canceled), "nothing has stopped yet")
	assert.False(t, endedByStop(running, http.ErrServerClosed), "nothing has stopped yet")
	assert.False(t, endedByStop(stopping, net.ErrClosed), "net.ErrClosed is a failure")
	assert.False(t, endedByStop(stopping, errors.New("other")))
	assert.True(t, endedByStop(stopping, fmt.Errorf("a: %w", fmt.Errorf("b: %w", context.Canceled))))

	// What a client call returns when its context ends is a status with Canceled
	canceled := status.Error(codes.Canceled, "context canceled")
	assert.True(t, endedByStop(stopping, canceled), "a Canceled status after the stop")
	assert.True(t, endedByStop(stopping, fmt.Errorf("call: %w", canceled)))
	assert.False(t, endedByStop(running, canceled), "nothing has stopped yet")
	assert.False(t, endedByStop(stopping, status.Error(codes.Unavailable, "down")), "another code is a failure")
	assert.False(t, endedByStop(stopping, errors.Join(canceled, errors.New("flush failed"))),
		"a Canceled status joined to a failure is a failure")
	assert.False(t, endedByStop(stopping, (*poisoned)(nil)), "a status that panics when read is not a stop")

	// The shape first: an error that says Canceled and joins others hides them
	assert.False(t, endedByStop(stopping, canceledJoin{errs: []error{errors.New("flush failed")}}),
		"a Canceled status on a join is a failure")
	assert.False(t, endedByStop(stopping, fmt.Errorf("x: %w", canceledJoin{})), "wrapped, too")
	// Unwrap is code of the application as well
	assert.False(t, endedByStop(stopping, (*brokenWrapper)(nil)), "an Unwrap that panics is not a stop")
	assert.False(t, endedByStop(stopping, fmt.Errorf("x: %w", (*brokenWrapper)(nil))))
}

// panickingWrapper panics in Unwrap, whatever the receiver.
type panickingWrapper struct{}

func (panickingWrapper) Error() string { return "panicking wrapper" }
func (panickingWrapper) Unwrap() error { panic("Unwrap") }

// canceledWrapper wraps one error, which it may not have, and says it was canceled.
type canceledWrapper struct{ inner error }

func (canceledWrapper) Error() string              { return "canceled, and more" }
func (canceledWrapper) GRPCStatus() *status.Status { return status.New(codes.Canceled, "canceled") }
func (c canceledWrapper) Unwrap() error            { return c.inner }

// wrapperOf is a wrapper that says nothing of itself.
type wrapperOf struct{ inner error }

func (wrapperOf) Error() string   { return "wrapper" }
func (w wrapperOf) Unwrap() error { return w.inner }

// statusWrapper wraps one error and carries a status of its own.
type statusWrapper struct {
	st    *status.Status
	inner error
}

func (statusWrapper) Error() string                { return "status wrapper" }
func (w statusWrapper) GRPCStatus() *status.Status { return w.st }
func (w statusWrapper) Unwrap() error              { return w.inner }

// loop is a wrapper of itself.
type loop struct{}

func (loop) Error() string   { return "loop" }
func (l loop) Unwrap() error { return l }

// An error counts as the stop only when the whole chain has been walked and has
// shown nothing but wrappers of one error and, at its end, an error of a stop:
// whatever else is found anywhere in it, a join, a leaf of its own, a method that
// panics, makes it a failure, and so does anything said before that.
func TestOnlyAStop(t *testing.T) {
	canceled := status.Error(codes.Canceled, "canceled")
	boom := errors.New("boom")
	deep := context.Canceled
	for range maxStopChain + 1 {
		deep = fmt.Errorf("w: %w", deep)
	}

	for name, tc := range map[string]struct {
		err  error
		stop bool
	}{
		"canceled":                          {context.Canceled, true},
		"server closed":                     {http.ErrServerClosed, true},
		"server stopped":                    {grpc.ErrServerStopped, true},
		"canceled status":                   {canceled, true},
		"wrapped":                           {fmt.Errorf("a: %w", fmt.Errorf("b: %w", context.Canceled)), true},
		"wrapped status":                    {fmt.Errorf("a: %w", canceled), true},
		"wrapper of a status that stops":    {wrapperOf{canceled}, true},
		"canceled wrapper of nothing":       {canceledWrapper{}, true},
		"canceled wrapper of a stop":        {canceledWrapper{context.Canceled}, true},
		"wrapper of nothing":                {wrapperOf{}, false},
		"other":                             {boom, false},
		"other status":                      {status.Error(codes.Unavailable, "down"), false},
		"wrapped other":                     {fmt.Errorf("a: %w", boom), false},
		"net.ErrClosed":                     {net.ErrClosed, false},
		"join":                              {errors.Join(context.Canceled), false},
		"from a method in the process":      {errors.Join(&passed.Error{Err: context.Canceled}), true},
		"join with a failure":               {errors.Join(context.Canceled, boom), false},
		"failure joined first":              {errors.Join(boom, context.Canceled), false},
		"wrapped join":                      {fmt.Errorf("a: %w", errors.Join(context.Canceled, boom)), false},
		"two verbs":                         {fmt.Errorf("a: %w, %w", context.Canceled, boom), false},
		"canceled wrapper of a join":        {canceledWrapper{errors.Join(boom)}, false},
		"canceled wrapper of a failure":     {canceledWrapper{boom}, false},
		"canceled wrapper of a wrapped one": {canceledWrapper{fmt.Errorf("x: %w", boom)}, false},
		"stop that wraps a failure":         {wrapperOf{canceledWrapper{boom}}, false},
		"unreadable wrapper":                {panickingWrapper{}, false},
		"unreadable wrapper of a stop":      {fmt.Errorf("a: %w", panickingWrapper{}), false},
		"unreadable status":                 {(*poisoned)(nil), false},
		"unreadable status after a stop":    {fmt.Errorf("a: %w", (*poisoned)(nil)), false},
		"canceled join":                     {canceledJoin{errs: []error{boom}}, false},
		"wrapped canceled join":             {fmt.Errorf("x: %w", canceledJoin{}), false},
		"nil receiver":                      {(*brokenWrapper)(nil), false},
		"wrapped nil receiver":              {fmt.Errorf("x: %w", (*brokenWrapper)(nil)), false},
		"a loop":                            {loop{}, false},
		"a chain that is too long":          {deep, false},
		"nil":                               {nil, false},

		// A status that says what the error is outranks a cancellation under it
		"data loss over a cancellation":    {statusWrapper{status.New(codes.DataLoss, "lost"), context.Canceled}, false},
		"data loss over a canceled status": {statusWrapper{status.New(codes.DataLoss, "lost"), canceled}, false},
		"wrapped data loss over a cancellation": {
			fmt.Errorf("x: %w", statusWrapper{status.New(codes.DataLoss, "lost"), context.Canceled}), false,
		},
		"canceled status over a cancellation":  {statusWrapper{status.New(codes.Canceled, "gone"), context.Canceled}, true},
		"OK status over a cancellation":        {statusWrapper{status.New(codes.OK, ""), context.Canceled}, false},
		"no status over a cancellation":        {statusWrapper{nil, context.Canceled}, false},
		"wrapper over a data loss over a stop": {wrapperOf{statusWrapper{status.New(codes.DataLoss, "lost"), http.ErrServerClosed}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.stop, onlyAStop(tc.err))
		})
	}
}

// canceledJoin has a Canceled status and carries other errors.
type canceledJoin struct{ errs []error }

func (canceledJoin) Error() string              { return "canceled and more" }
func (canceledJoin) GRPCStatus() *status.Status { return status.New(codes.Canceled, "canceled") }
func (c canceledJoin) Unwrap() []error          { return c.errs }

// brokenWrapper panics in Unwrap when its receiver is nil.
type brokenWrapper struct{ inner error }

func (*brokenWrapper) Error() string   { return "broken" }
func (b *brokenWrapper) Unwrap() error { return b.inner }

// A stop joined to a failure is a failure: the flush error must not be lost
// because the error it travels with is an ordinary stop.
func TestEndedByStop_JoinedFailuresAreKept(t *testing.T) {
	flushErr := errors.New("flush failed")

	for name, stop := range map[string]error{
		"canceled":    context.Canceled,
		"server":      http.ErrServerClosed,
		"grpc":        grpc.ErrServerStopped,
		"wrapped":     fmt.Errorf("x: %w", context.Canceled),
		"joined last": nil,
	} {
		t.Run(name, func(t *testing.T) {
			joined := errors.Join(stop, flushErr)
			if stop == nil {
				joined = errors.Join(flushErr, context.Canceled)
			}
			assert.False(t, endedByStop(true, joined))
			assert.False(t, endedByStop(true, fmt.Errorf("wrapping: %w", joined)))
			assert.False(t, endedByStop(true, fmt.Errorf("both: %w, %w", stop, flushErr)))
		})
	}
}

// selfWrapping wraps itself: errors.Is on it never returns.
type selfWrapping struct{}

func (selfWrapping) Error() string   { return "self wrapping" }
func (s selfWrapping) Unwrap() error { return s }

// panickingIsError panics when it is asked whether it is another error.
type panickingIsError struct{}

func (panickingIsError) Error() string { return "panicking Is" }
func (panickingIsError) Is(error) bool { panic("Is") }

// wide is a join of many errors, each one a join again: a tree no walk can
// finish.
func wide(depth int) error {
	if depth == 0 {
		return errors.New("leaf")
	}
	return errors.Join(wide(depth-1), wide(depth-1))
}

func TestChainHas(t *testing.T) {
	target := errors.New("target")

	assert.True(t, chainHas(target, target))
	assert.True(t, chainHas(fmt.Errorf("a: %w", fmt.Errorf("b: %w", target)), target))
	assert.True(t, chainHas(errors.Join(errors.New("other"), fmt.Errorf("a: %w", target)), target))
	assert.False(t, chainHas(errors.New("other"), target))
	assert.False(t, chainHas(nil, target))
	assert.False(t, chainHas(selfWrapping{}, target), "a chain that wraps itself does not end")
	assert.False(t, chainHas(panickingIsError{}, target), "the Is method of the application is not asked")
	assert.False(t, chainHas(fmt.Errorf("a: %w", (*brokenWrapper)(nil)), target), "an Unwrap that panics ends the walk")

	// The budget is one for the whole walk: a tree that has no end, and a join of a
	// million leaves, are asked no more often than the budget, counted in the
	// Unwrap calls they receive
	asked := new(atomic.Int64)
	var endless func() []error
	endless = func() []error { return []error{countedNode{asked, endless}, countedNode{asked, endless}} }
	assert.False(t, chainHas(countedNode{asked, endless}, target))
	assert.LessOrEqual(t, asked.Load(), int64(maxChainNodes), "the tree was walked beyond the budget")

	asked.Store(0)
	leaves := make([]error, 1_000_000)
	for i := range leaves {
		leaves[i] = countedLeaf{asked}
	}
	assert.False(t, chainHas(errors.Join(leaves...), target))
	assert.LessOrEqual(t, asked.Load(), int64(maxChainNodes), "the siblings were walked beyond the budget")
	assert.False(t, chainHas(wide(20), target), "a tree of a million errors is not walked")
}

// countedNode is a join that counts the times it is asked what it wraps.
type countedNode struct {
	asked *atomic.Int64
	kids  func() []error
}

func (countedNode) Error() string { return "node" }
func (n countedNode) Unwrap() []error {
	n.asked.Add(1)
	return n.kids()
}

// countedLeaf is a wrapper of nothing that counts the times it is asked.
type countedLeaf struct{ asked *atomic.Int64 }

func (countedLeaf) Error() string { return "leaf" }
func (l countedLeaf) Unwrap() error {
	l.asked.Add(1)
	return nil
}
