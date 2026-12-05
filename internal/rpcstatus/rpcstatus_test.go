package rpcstatus

import (
	"context"
	"errors"
	"fmt"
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
func (panicking) Is(error) bool { panic("Is") }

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
