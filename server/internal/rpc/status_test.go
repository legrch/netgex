package rpc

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

// grpcAnswer is what the gRPC server makes of the error of a call (server.go,
// processUnaryRPC): the table below is run against it directly.
func grpcAnswer(err error) *status.Status {
	st, ok := status.FromError(err)
	if !ok {
		st = status.FromContextError(err)
	}
	return st
}

// sliceError cannot be compared, and carries a status.
type sliceError []string

func (sliceError) Error() string              { return "slice" }
func (sliceError) GRPCStatus() *status.Status { return status.New(codes.AlreadyExists, "carried") }

// nilStatus carries a status that is nil, around another error.
type nilStatus struct{ wrapped error }

func (nilStatus) Error() string              { return "nil status" }
func (e nilStatus) Unwrap() error            { return e.wrapped }
func (nilStatus) GRPCStatus() *status.Status { return nil }

// saysItIs says it is the context error by its Is method, as the timeouts of net
// and net/http do.
type saysItIs struct{ target error }

func (saysItIs) Error() string     { return "says it is" }
func (e saysItIs) Is(t error) bool { return t == e.target }

// okStatus carries the status OK.
type okStatus struct{}

func (okStatus) Error() string              { return "ok" }
func (okStatus) GRPCStatus() *status.Status { return status.New(codes.OK, "") }

func dialWith(t *testing.T, ctx context.Context) error {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1")
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err)
	return err
}

// Of answers what gRPC answers, code and text, for any error: it is not a copy of
// its mapping.
func TestStatusOf_AnswersWhatGRPCAnswers(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	permission := status.Error(codes.PermissionDenied, "no")

	for name, tc := range map[string]error{
		"plain":                       errors.New("boom"),
		"status":                      permission,
		"wrapped status":              fmt.Errorf("call: %w", permission),
		"canceled":                    context.Canceled,
		"wrapped deadline":            fmt.Errorf("call: %w", context.DeadlineExceeded),
		"dial, expired":               dialWith(t, expired),
		"dial, canceled":              dialWith(t, canceled),
		"wrapped dial, expired":       fmt.Errorf("connect: %w", dialWith(t, expired)),
		"says it is a deadline":       saysItIs{context.DeadlineExceeded},
		"wrapped, says it is":         fmt.Errorf("x: %w", saysItIs{context.Canceled}),
		"status before canceled":      errors.Join(context.Canceled, permission),
		"deadline over canceled":      errors.Join(context.Canceled, context.DeadlineExceeded),
		"non-comparable with status":  sliceError{"a"},
		"non-comparable, wrapped":     fmt.Errorf("x: %w", sliceError{"a"}),
		"nil status":                  nilStatus{context.Canceled},
		"wrapped nil status":          fmt.Errorf("x: %w", nilStatus{context.Canceled}),
		"nil status over a status":    nilStatus{permission},
		"nil in a join, then a code":  errors.Join(nil, permission),
		"status of a different order": errors.Join(fmt.Errorf("a: %w", errors.New("x")), permission, context.Canceled),
	} {
		t.Run(name, func(t *testing.T) {
			st, failure := StatusOf(tc)
			require.Nil(t, failure)
			want := grpcAnswer(tc)
			assert.Equal(t, want.Code(), st.Code())
			assert.Equal(t, want.Message(), st.Message())
			assert.Equal(t, want.Proto().GetDetails(), st.Proto().GetDetails())
		})
	}
}

// A status with the code OK is answered Unknown, as the call has failed.
func TestStatusOf_StatusOKOfAFailedCallIsUnknown(t *testing.T) {
	st, failure := StatusOf(okStatus{})
	require.Nil(t, failure)
	assert.Equal(t, codes.Unknown, st.Code())
}

// panics is an error whose methods panic.
type panics struct{ method string }

func (p panics) Error() string {
	if p.method == "Error" {
		panic("Error")
	}
	return "panics"
}

func (p panics) Unwrap() error {
	if p.method == "Unwrap" {
		panic("Unwrap")
	}
	return nil
}

func (p panics) GRPCStatus() *status.Status {
	if p.method == "GRPCStatus" {
		panic("GRPCStatus")
	}
	return nil
}

// A panic while the error is read is Internal, with what it panicked with.
func TestStatusOf_AnErrorThatPanicsIsInternal(t *testing.T) {
	for _, method := range []string{"Error", "Unwrap", "GRPCStatus"} {
		t.Run(method, func(t *testing.T) {
			st, failure := StatusOf(panics{method})
			require.NotNil(t, failure)
			assert.Equal(t, codes.Internal, st.Code())
			assert.Equal(t, "internal error", st.Message())
			assert.Equal(t, method, failure.Value)
			assert.NotEmpty(t, failure.Stack)
		})
	}
}

// Whoever observes a call is told how it ended by the one that reads its error,
// which is read once; without one, each observer reads for itself.
func TestObserve_ErrorIsReadOnce(t *testing.T) {
	reads := new(atomic.Int32)
	err := countedError{reads}

	ctx := WithReports(context.Background())
	var first, second Report
	Observe(ctx, err, func(rep Report) { first = rep })
	Observe(ctx, err, func(rep Report) { second = rep })
	assert.EqualValues(t, 0, reads.Load(), "an observer read the error")
	assert.Nil(t, first.Status, "an observer was told before the call was answered")

	st, failure := Finish(ctx, err)
	require.Nil(t, failure)
	assert.EqualValues(t, 1, reads.Load(), "the error was read more than once")
	assert.Equal(t, codes.NotFound, st.Code())
	assert.Equal(t, st, first.Status)
	assert.Equal(t, st, second.Status)
	assert.True(t, first.Failed)

	var alone Report
	Observe(context.Background(), err, func(rep Report) { alone = rep })
	assert.Equal(t, codes.NotFound, alone.Status.Code())
}

// An observer that panics does not fail the call, or the ones after it.
func TestFinish_ObserverThatPanicsIsDropped(t *testing.T) {
	ctx := WithReports(context.Background())
	var told bool
	Observe(ctx, nil, func(Report) { panic("observer") })
	Observe(ctx, nil, func(rep Report) { told = !rep.Failed && rep.Status.Code() == codes.OK })

	st, failure := Finish(ctx, nil)

	assert.Nil(t, failure)
	assert.Equal(t, codes.OK, st.Code())
	assert.True(t, told)
}

// countedError counts how often its chain is read.
type countedError struct{ reads *atomic.Int32 }

func (countedError) Error() string { return "counted" }
func (e countedError) Unwrap() error {
	e.reads.Add(1)
	return status.Error(codes.NotFound, "x")
}
