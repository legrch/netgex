package errmap

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/passed"
)

type nilStatus struct{ cause error }

func (nilStatus) Error() string              { return "no status" }
func (e nilStatus) Unwrap() error            { return e.cause }
func (nilStatus) GRPCStatus() *status.Status { return nil }

type statusCase struct {
	name    string
	ctx     func(t *testing.T) context.Context
	err     error
	code    codes.Code
	message string
	details int
	direct  bool
}

func liveContext(t *testing.T) context.Context { return t.Context() }

func canceledContext(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

func expiredContext(t *testing.T) context.Context {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)
	return ctx
}

func statusCases() []statusCase {
	classified := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	bare := errx.New(errx.Forbidden, "access denied", errx.Text("device revoked"))
	direct := status.Error(codes.Aborted, "deliberate status")
	private := errors.New("private dependency error")
	innerDeadline := fmt.Errorf("database: %w", context.DeadlineExceeded)
	return []statusCase{
		{"outermost status", liveContext, direct, codes.Aborted, "deliberate status", 0, true},
		{"outermost status, caller canceled", canceledContext, direct, codes.Aborted, "deliberate status", 0, true},
		{"wrapped status is not outermost", liveContext, fmt.Errorf("w: %w", direct), codes.Internal, "internal error", 0, false},
		{"nil outermost status falls through", liveContext, nilStatus{cause: classified}, codes.NotFound, "record not found", 1, false},
		{"multi-cause", liveContext, errors.Join(private, classified), codes.Unavailable, "unavailable", 0, false},
		{"multi-cause, caller expired", expiredContext, fmt.Errorf("w: %w", errors.Join(classified)), codes.Unavailable, "unavailable", 0, false},
		{"classified", liveContext, fmt.Errorf("w: %w", classified.Cause(private)), codes.NotFound, "record not found", 1, false},
		{"classified wins over an expired caller", expiredContext, classified, codes.NotFound, "record not found", 1, false},
		{"classified wins over a canceled caller", canceledContext, classified, codes.NotFound, "record not found", 1, false},
		{"bare", liveContext, fmt.Errorf("w: %w", bare), codes.PermissionDenied, "access denied", 0, false},
		{"ended deadline", expiredContext, private, codes.DeadlineExceeded, "deadline exceeded", 0, false},
		{"ended deadline, inner cancel", expiredContext, context.Canceled, codes.DeadlineExceeded, "deadline exceeded", 0, false},
		{"canceled caller", canceledContext, innerDeadline, codes.Canceled, "request canceled", 0, false},
		{"inner deadline, caller live", liveContext, innerDeadline, codes.Unavailable, "service temporarily unavailable", 0, false},
		{"inner cancel, caller live", liveContext, context.Canceled, codes.Unavailable, "service temporarily unavailable", 0, false},
		{"unclassified", liveContext, private, codes.Internal, "internal error", 0, false},
	}
}

func TestStatusFollowsTheDocumentedOrder(t *testing.T) {
	for _, tc := range statusCases() {
		t.Run(tc.name, func(t *testing.T) {
			st, dropped, direct := Status(tc.ctx(t), tc.err, false)
			require.NotNil(t, st)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, tc.message, st.Message())
			assert.Len(t, st.Details(), tc.details)
			assert.Equal(t, tc.direct, direct)
			assert.Empty(t, dropped)
		})
	}

	st, dropped, direct := Status(t.Context(), nil, false)
	assert.Nil(t, st)
	assert.Nil(t, dropped)
	assert.False(t, direct)
}

func TestStatusReturnsTheDroppedKeys(t *testing.T) {
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input", errx.Fields("field"))
	_, dropped, _ := Status(t.Context(), fmt.Errorf("w: %w", def.With("secret", "x").With("field", "y")), false)
	assert.Equal(t, []string{"secret"}, dropped)
}

func wireBytes(t *testing.T, st *status.Status) []byte {
	t.Helper()
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(st.Proto())
	require.NoError(t, err)
	return data
}

func TestGoldenBareStatus(t *testing.T) {
	for kind, code := range map[errx.Kind]codes.Code{
		errx.Unknown: codes.Internal, errx.Invalid: codes.InvalidArgument, errx.NotFound: codes.NotFound,
		errx.Conflict: codes.AlreadyExists, errx.Precondition: codes.FailedPrecondition, errx.Aborted: codes.Aborted,
		errx.Forbidden: codes.PermissionDenied, errx.Unauthenticated: codes.Unauthenticated,
		errx.Exhausted: codes.ResourceExhausted, errx.Unavailable: codes.Unavailable,
		errx.Unimplemented: codes.Unimplemented, errx.Internal: codes.Internal,
	} {
		t.Run(kind.String(), func(t *testing.T) {
			plain, _, _ := Status(t.Context(), errx.New(kind, "operation failed", errx.Text("private text")), false)
			assert.Equal(t, status.New(code, "operation failed").Proto(), plain.Proto(), "code and message only")
			wire := wireBytes(t, plain)
			assert.Equal(t, wireBytes(t, status.New(code, "operation failed")), wire)

			retried, _, _ := Status(t.Context(), errx.New(kind, "operation failed", errx.Retry(2*time.Second)).Cause(errors.New("x")), false)
			assert.Equal(t, code, retried.Code())
			assert.Equal(t, "operation failed", retried.Message())
			details := retried.Details()
			require.Len(t, details, 1)
			retry, ok := details[0].(*errdetails.RetryInfo)
			require.True(t, ok)
			assert.Equal(t, 2*time.Second, retry.GetRetryDelay().AsDuration())
		})
	}
}

// Deterministic packing changes nothing for details with at most one map
// entry: the bytes equal what Status.WithDetails produced in 1.5.0.
func TestDeterministicPackingKeepsTheSingleKeyBytes(t *testing.T) {
	def := errx.Define(errx.Exhausted, "example.api", "busy", "try again", errx.Fields("queue"), errx.Retry(time.Second))
	for _, err := range []error{def, def.With("queue", "low")} {
		got, _, _ := Status(t.Context(), err, false)
		legacy, detailErr := status.New(codes.ResourceExhausted, "try again").WithDetails(
			&errdetails.ErrorInfo{Reason: "busy", Domain: "example.api", Metadata: got.Details()[0].(*errdetails.ErrorInfo).GetMetadata()},
			&errdetails.RetryInfo{RetryDelay: durationpb.New(time.Second)})
		require.NoError(t, detailErr)
		assert.Equal(t, wireBytes(t, legacy), wireBytes(t, got))
	}
}

func TestTextDoesNotReachTheWire(t *testing.T) {
	without := errx.Define(errx.Exhausted, "example.api", "busy", "try again", errx.Fields("queue"), errx.Retry(time.Second))
	with := errx.Define(errx.Exhausted, "example.api", "busy", "try again", errx.Fields("queue"), errx.Retry(time.Second),
		errx.Text("private queue text"))
	a, _, _ := Status(t.Context(), without.With("queue", "q"), false)
	b, _, _ := Status(t.Context(), with.With("queue", "q"), false)
	assert.Equal(t, wireBytes(t, a), wireBytes(t, b))
	assert.NotContains(t, string(wireBytes(t, b)), "private")
}

func TestDerivedStatusUsesTheChildValues(t *testing.T) {
	parent := errx.Define(errx.Exhausted, "example.api", "rate_limited", "slow down", errx.Retry(time.Second))
	child := parent.Derive(errx.Message("slow down, account"), errx.Fields("account"), errx.Retry(3*time.Second),
		errx.Text("rate limited: account"))
	st, _, _ := Status(t.Context(), fmt.Errorf("w: %w", child.With("account", "a")), false)
	assert.Equal(t, codes.ResourceExhausted, st.Code())
	assert.Equal(t, "slow down, account", st.Message())
	details := st.Details()
	require.Len(t, details, 2)
	info, ok := details[0].(*errdetails.ErrorInfo)
	require.True(t, ok)
	assert.Equal(t, "example.api", info.GetDomain())
	assert.Equal(t, "rate_limited", info.GetReason())
	assert.Equal(t, map[string]string{"account": "a"}, info.GetMetadata())
	retry, ok := details[1].(*errdetails.RetryInfo)
	require.True(t, ok)
	assert.Equal(t, 3*time.Second, retry.GetRetryDelay().AsDuration())

	bareChild := errx.New(errx.Forbidden, "access denied").Derive(errx.Message("device revoked"))
	st, _, _ = Status(t.Context(), bareChild, false)
	assert.Equal(t, status.New(codes.PermissionDenied, "device revoked").Proto(), st.Proto())
}

// Find is only the classification step: the mapper first preserves the status of
// the outermost error.
func TestStatusOfTheOutermostErrorPrecedesFind(t *testing.T) {
	cause := errx.New(errx.Forbidden, "denied")
	err := &statusWithCause{status: status.New(codes.Aborted, "deliberate"), cause: cause}
	st, _, direct := Status(t.Context(), err, false)
	if !direct || st.Code() != codes.Aborted {
		t.Errorf("Status() = %v, direct %v", st, direct)
	}
	if found, ok := errx.Find(err); !ok || !errors.Is(found, cause) {
		t.Errorf("Find() = %v, %v", found, ok)
	}
}

func TestGoldenClassifiedStatus(t *testing.T) {
	cases := []struct {
		kind errx.Kind
		code codes.Code
	}{
		{errx.Unknown, codes.Internal},
		{errx.Invalid, codes.InvalidArgument},
		{errx.NotFound, codes.NotFound},
		{errx.Conflict, codes.AlreadyExists},
		{errx.Precondition, codes.FailedPrecondition},
		{errx.Aborted, codes.Aborted},
		{errx.Forbidden, codes.PermissionDenied},
		{errx.Unauthenticated, codes.Unauthenticated},
		{errx.Exhausted, codes.ResourceExhausted},
		{errx.Unavailable, codes.Unavailable},
		{errx.Unimplemented, codes.Unimplemented},
		{errx.Internal, codes.Internal},
	}
	mapper := New(nil, nil, nil, false)
	for _, tc := range cases {
		t.Run(tc.kind.String(), func(t *testing.T) {
			const (
				domain = "example.api"
				reason = "operation_failed"
				msg    = "operation failed"
				delay  = 2 * time.Second
			)
			def := errx.Define(tc.kind, domain, reason, msg, errx.Fields("resource"), errx.Retry(delay))
			err := mapper.mapError(t.Context(), unaryMethod, def.With("resource", "public"))
			st := status.Convert(err)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, msg, st.Message())
			details := st.Details()
			require.Len(t, details, 2)

			info, ok := details[0].(*errdetails.ErrorInfo)
			require.True(t, ok)
			assert.Equal(t, reason, info.GetReason())
			assert.Equal(t, domain, info.GetDomain())
			assert.Equal(t, map[string]string{"resource": "public"}, info.GetMetadata())

			retry, ok := details[1].(*errdetails.RetryInfo)
			require.True(t, ok)
			assert.Equal(t, delay, retry.GetRetryDelay().AsDuration())
		})
	}
}

func TestDefinitionWithoutMetadata(t *testing.T) {
	def := errx.Define(errx.Invalid, "example.api", "bad_request", "bad request")
	st := status.Convert(New(nil, nil, nil, false).mapError(t.Context(), unaryMethod, def))
	details := st.Details()
	require.Len(t, details, 1)
	info, ok := details[0].(*errdetails.ErrorInfo)
	require.True(t, ok)
	assert.Equal(t, def.Reason(), info.GetReason())
	assert.Equal(t, def.Domain(), info.GetDomain())
	assert.Empty(t, info.GetMetadata())
}

// An error that a method called within the process returned has one cause, although the
// client of connect joined it.
func TestStatusOfAnErrorFromTheProcess(t *testing.T) {
	joined := func(err error) error { return fmt.Errorf("order: %w", errors.Join(&passed.Error{Err: err})) }
	for want, err := range map[codes.Code]error{
		codes.PermissionDenied: joined(errx.New(errx.Forbidden, "refused")),
		codes.Internal:         joined(errors.New("private")),
		codes.Unavailable:      errors.Join(errors.New("private")), // as before
	} {
		if st, _, _ := Status(context.Background(), err, false); st.Code() != want {
			t.Errorf("%v: %v, want %v", err, st.Code(), want)
		}
	}
}
