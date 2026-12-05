package rpcstatus

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// okStatus is a non-nil error that carries a status with the code OK.
type okStatus struct{}

func (okStatus) Error() string              { return "ok and failed" }
func (okStatus) GRPCStatus() *status.Status { return status.New(codes.OK, "") }

func TestOf(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		code    codes.Code
		message string
	}{
		"plain":  {errors.New("boom"), codes.Unknown, "boom"},
		"status": {status.Error(codes.NotFound, "gone"), codes.NotFound, "gone"},
		"wrapped status": {
			fmt.Errorf("call: %w", status.Error(codes.NotFound, "gone")), codes.NotFound, "call: rpc error: code = NotFound desc = gone",
		},
		"canceled":             {context.Canceled, codes.Canceled, "context canceled"},
		"wrapped canceled":     {fmt.Errorf("call: %w", context.Canceled), codes.Canceled, "call: context canceled"},
		"deadline exceeded":    {context.DeadlineExceeded, codes.DeadlineExceeded, "context deadline exceeded"},
		"OK status of a error": {okStatus{}, codes.Unknown, "ok and failed"},
	} {
		t.Run(name, func(t *testing.T) {
			st := Of(tc.err)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, tc.message, st.Message())
		})
	}
	assert.Nil(t, Of(nil))
}

// selfWrapping wraps itself: errors.Is and errors.As on it never return.
type selfWrapping struct{}

func (selfWrapping) Error() string   { return "self wrapping" }
func (s selfWrapping) Unwrap() error { return s }

// selfWrappingStatus wraps itself, and carries a status.
type selfWrappingStatus struct{}

func (selfWrappingStatus) Error() string              { return "self wrapping status" }
func (s selfWrappingStatus) Unwrap() error            { return s }
func (selfWrappingStatus) GRPCStatus() *status.Status { return status.New(codes.NotFound, "carried") }

// flat is a join of n leaves.
func flat(n int) error {
	leaves := make([]error, n)
	for i := range leaves {
		leaves[i] = errors.New("leaf")
	}
	return errors.Join(leaves...)
}

// An error whose chain has no end, or whose tree is too large to finish, is not
// walked: Of answers without waiting for it, with the status the error itself
// carries or Unknown.
func TestOf_ChainsThatDoNotEndAreNotWalked(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.Equal(t, codes.Unknown, Of(selfWrapping{}).Code())
		assert.Equal(t, "self wrapping", Of(selfWrapping{}).Message())
		assert.Equal(t, codes.NotFound, Of(selfWrappingStatus{}).Code())
		assert.Equal(t, codes.Unknown, Of(flat(1_000_000)).Code())
		assert.Equal(t, codes.Canceled, Of(fmt.Errorf("call: %w", context.Canceled)).Code(), "an ordinary chain is walked")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Of walked a chain that does not end")
	}
}

// Safe reports an error that panics when it is read as Internal.
type panicking struct{}

func (panicking) Error() string { return "panics" }
func (panicking) Unwrap() error { panic("Unwrap") }

func TestSafe(t *testing.T) {
	st, ok := Safe(panicking{})
	assert.False(t, ok)
	assert.Equal(t, codes.Internal, st.Code())

	st, ok = Safe(status.Error(codes.NotFound, "gone"))
	assert.True(t, ok)
	assert.Equal(t, codes.NotFound, st.Code())

	st, ok = Safe(nil)
	assert.True(t, ok)
	assert.Nil(t, st)
}

// statefulUnwrap ends its chain at the first look and wraps itself at every other
// one: whoever asks it twice is not told the same.
type statefulUnwrap struct{ asked *atomic.Int32 }

func (statefulUnwrap) Error() string { return "stateful" }
func (e statefulUnwrap) Unwrap() error {
	if e.asked.Add(1) == 1 {
		return nil
	}
	return e
}

// An error that answers its Unwrap differently each time is looked at once by
// the walk: it is read as the chain that ended, and does not hang a later look.
func TestOf_ErrorWithAnUnwrapThatChangesItsAnswerIsWalkedOnce(t *testing.T) {
	asked := new(atomic.Int32)
	done := make(chan *status.Status, 1)
	go func() { done <- Of(statefulUnwrap{asked}) }()
	select {
	case st := <-done:
		assert.Equal(t, codes.Unknown, st.Code())
		assert.Equal(t, int32(1), asked.Load(), "Unwrap was asked more than once")
	case <-time.After(5 * time.Second):
		t.Fatal("Of asked an Unwrap that changes its answer more than once")
	}
}

// layers wraps err in n errors of one wrapper each.
func layers(err error, n int) error {
	for range n {
		err = fmt.Errorf("layer: %w", err)
	}
	return err
}

// countingNode is an error that counts the times it is asked what it wraps.
type countingNode struct {
	asked *atomic.Int64
	next  func() []error
}

func (countingNode) Error() string { return "counting" }
func (n countingNode) Unwrap() []error {
	n.asked.Add(1)
	return n.next()
}

// The budget is one for the whole tree: a status at a depth of 300, beyond it, is
// not found, and a tree of a million errors is asked no more than the budget of
// them.
func TestOf_BudgetIsOneForTheWholeWalk(t *testing.T) {
	deep := layers(status.Error(codes.NotFound, "deep"), 300)
	assert.Equal(t, codes.Unknown, Of(deep).Code(), "a status beyond the budget was found")
	shallow := layers(status.Error(codes.NotFound, "shallow"), 100)
	assert.Equal(t, codes.NotFound, Of(shallow).Code(), "a status within the budget was not")

	asked := new(atomic.Int64)
	var tree func() []error
	tree = func() []error { return []error{countingNode{asked, tree}, countingNode{asked, tree}} }
	assert.Equal(t, codes.Unknown, Of(countingNode{asked, tree}).Code())
	assert.LessOrEqual(t, asked.Load(), int64(maxNodes), "the tree was walked beyond the budget")
}

// An error that is a status itself is read as it is, and one that wraps a status
// is given the code and details of it under the text of the whole error.
func TestOf_StatusOfTheErrorItselfAndOfWhatItWraps(t *testing.T) {
	inner := status.Error(codes.NotFound, "gone")
	assert.Equal(t, "gone", Of(inner).Message())
	wrapped := Of(fmt.Errorf("call: %w", inner))
	assert.Equal(t, codes.NotFound, wrapped.Code())
	assert.Equal(t, "call: rpc error: code = NotFound desc = gone", wrapped.Message())
	assert.Equal(t, codes.DeadlineExceeded, Of(errors.Join(errors.New("a"), fmt.Errorf("b: %w", context.DeadlineExceeded))).Code())
}
