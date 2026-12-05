package rpcstatus

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// sliceError is an error that cannot be compared, and carries a status.
type sliceError []string

func (sliceError) Error() string              { return "slice" }
func (sliceError) GRPCStatus() *status.Status { return status.New(codes.AlreadyExists, "carried") }

// nilStatus carries a status that is nil, around another error.
type nilStatus struct{ wrapped error }

func (nilStatus) Error() string              { return "nil status" }
func (e nilStatus) Unwrap() error            { return e.wrapped }
func (nilStatus) GRPCStatus() *status.Status { return nil }

// saysItIs is an error that says it is the context error, by its Is method, as the
// timeouts of net and net/http do.
type saysItIs struct{ target error }

func (saysItIs) Error() string     { return "says it is" }
func (e saysItIs) Is(t error) bool { return t == e.target }

// multi is a join that keeps its nil errors.
type multi []error

func (multi) Error() string     { return "multi" }
func (m multi) Unwrap() []error { return m }

// dialWith returns the error of a dial made with a context that has ended in the
// way ctx did.
func dialWith(t *testing.T, ctx context.Context) error {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1")
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err)
	return err
}

// The mapping is the one gRPC makes: the first status in the chain, in the order
// errors.As takes, then DeadlineExceeded wherever it is, then Canceled, then Unknown.
func TestOf_MapsAsGRPCDoes(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	permission := status.Error(codes.PermissionDenied, "no")

	for name, tc := range map[string]struct {
		err  error
		code codes.Code
	}{
		"dial with an expired context":    {dialWith(t, expired), codes.DeadlineExceeded},
		"dial with a canceled context":    {dialWith(t, canceled), codes.Canceled},
		"wrapped dial, expired":           {fmt.Errorf("connect: %w", dialWith(t, expired)), codes.DeadlineExceeded},
		"wrapped dial, canceled":          {fmt.Errorf("connect: %w", dialWith(t, canceled)), codes.Canceled},
		"says it is a deadline":           {saysItIs{context.DeadlineExceeded}, codes.DeadlineExceeded},
		"wrapped, says it is canceled":    {fmt.Errorf("x: %w", saysItIs{context.Canceled}), codes.Canceled},
		"status first in a join":          {errors.Join(context.Canceled, permission), codes.PermissionDenied},
		"deadline over canceled":          {errors.Join(context.Canceled, context.DeadlineExceeded), codes.DeadlineExceeded},
		"deadline later in the chain":     {errors.Join(context.Canceled, fmt.Errorf("x: %w", context.DeadlineExceeded)), codes.DeadlineExceeded},
		"non-comparable with a status":    {sliceError{"a"}, codes.AlreadyExists},
		"non-comparable, wrapped":         {fmt.Errorf("x: %w", sliceError{"a"}), codes.AlreadyExists},
		"nil status, context after it":    {nilStatus{context.Canceled}, codes.Canceled},
		"nil status, nothing after it":    {nilStatus{errors.New("x")}, codes.Unknown},
		"wrapped nil status, canceled":    {fmt.Errorf("x: %w", nilStatus{context.Canceled}), codes.Canceled},
		"wrapped nil status, plain":       {fmt.Errorf("x: %w", nilStatus{errors.New("x")}), codes.Unknown},
		"nil status hides a later status": {nilStatus{permission}, codes.Unknown},
		"plain":                           {errors.New("boom"), codes.Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.code, Of(tc.err).Code())
			// and it is what gRPC itself makes of it
			want, ok := status.FromError(tc.err)
			if !ok {
				want = status.FromContextError(tc.err)
			}
			assert.Equal(t, want.Code(), Of(tc.err).Code(), "not what gRPC makes of it")
			assert.Equal(t, want.Message(), Of(tc.err).Message(), "not the text gRPC gives it")
		})
	}
}

// The nil errors a join keeps are part of the budget: 1e6 of them are not
// iterated, and a status that comes after the budget is not seen.
func TestOf_NilErrorsOfAJoinAreBounded(t *testing.T) {
	nils := make(multi, 1_000_000)
	nils = append(nils, status.Error(codes.NotFound, "late"))

	done := make(chan *status.Status, 1)
	go func() { done <- Of(nils) }()
	select {
	case st := <-done:
		assert.Equal(t, codes.Unknown, st.Code())
	case <-time.After(5 * time.Second):
		t.Fatal("Of iterated a join of a million nils")
	}
}

// Read gives the status made of an error once per call, and the same failure to
// everyone who asks after it met one; another error is read afresh.
func TestRead_OncePerCallAndPerError(t *testing.T) {
	asked := new(atomic.Int32)
	flaky := panicsOnce{asked}
	ctx := WithHolder(context.Background())

	first, failure := Read(ctx, flaky)
	require.NotNil(t, failure, "the first read did not meet the panic")
	assert.Equal(t, codes.Internal, first.Code())
	assert.Equal(t, "first read", failure.Value)
	assert.NotEmpty(t, failure.Stack)

	second, again := Read(ctx, flaky)
	assert.Same(t, failure, again, "the second reader was not given the failure of the first")
	assert.Same(t, first, second)
	assert.EqualValues(t, 1, asked.Load(), "the error was read more than once")

	other, otherFailure := Read(ctx, status.Error(codes.NotFound, "x"))
	assert.Nil(t, otherFailure)
	assert.Equal(t, codes.NotFound, other.Code(), "another error was given the status of the first")

	// without a holder every read is its own
	asked.Store(0)
	_, _ = Read(context.Background(), flaky)
	st, failure := Read(context.Background(), flaky)
	assert.Nil(t, failure)
	assert.Equal(t, codes.NotFound, st.Code())
}

// panicsOnce is an error whose Unwrap panics the first time it is asked and then
// wraps a status.
type panicsOnce struct{ asked *atomic.Int32 }

func (panicsOnce) Error() string { return "panics once" }
func (e panicsOnce) Unwrap() error {
	if e.asked.Add(1) == 1 {
		panic("first read")
	}
	return status.Error(codes.NotFound, "second read")
}
