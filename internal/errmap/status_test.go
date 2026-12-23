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

// The mapper calls Status for every method that is not neutral, so both give
// the same bytes and the same dropped keys.
func TestStatusIsWhatTheMapperSends(t *testing.T) {
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input", errx.Fields("field"), errx.Retry(time.Second))
	cases := statusCases()
	cases = append(cases, statusCase{name: "metadata", ctx: liveContext,
		err: def.With("field", "public").With("secret", "private")})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx(t)
			var logged []string
			mapper := New(func(_ context.Context, _ string, _ error, dropped []string) { logged = dropped }, nil, []string{neutralMethod}, false)
			want, dropped, _ := Status(ctx, tc.err, false)
			got := status.Convert(mapper.mapError(ctx, unaryMethod, tc.err))
			assert.Equal(t, wireBytes(t, want), wireBytes(t, got))
			assert.Equal(t, dropped, logged)
		})
	}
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

// With inspectJoined several causes are answered like one that is not classified,
// and nothing else changes.
func TestInspectJoined(t *testing.T) {
	private := errors.New("private dependency error")
	classified := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	timeout := fmt.Errorf("database: %w", context.DeadlineExceeded)
	for _, tc := range []statusCase{
		{"no context error", liveContext, errors.Join(private, private), codes.Internal, "internal error", 0, false},
		{
			"an inner timeout", liveContext, fmt.Errorf("w: %w", errors.Join(private, timeout)),
			codes.Unavailable, "service temporarily unavailable", 0, false,
		},
		{"two %w", liveContext, fmt.Errorf("%w: %w", private, context.Canceled), codes.Unavailable, "service temporarily unavailable", 0, false},
		{"caller expired", expiredContext, errors.Join(private, timeout), codes.DeadlineExceeded, "deadline exceeded", 0, false},
		{"caller canceled", canceledContext, errors.Join(private, timeout), codes.Canceled, "request canceled", 0, false},
		{"a classified branch is not used", liveContext, errors.Join(private, classified), codes.Internal, "internal error", 0, false},
		{"classified above the join", liveContext, classified.Cause(errors.Join(private, timeout)), codes.NotFound, "record not found", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapped := New(nil, nil, nil, true).mapError(tc.ctx(t), unaryMethod, tc.err)
			st := status.Convert(mapped)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, tc.message, st.Message())
			assert.Len(t, st.Details(), tc.details)
			assert.Equal(t, tc.err, Original(mapped))
		})
	}
	for _, tc := range statusCases() {
		var multi multiCause
		if errors.As(tc.err, &multi) {
			continue
		}
		plain, _, _ := Status(tc.ctx(t), tc.err, false)
		inspected, _, _ := Status(tc.ctx(t), tc.err, true)
		assert.True(t, proto.Equal(plain.Proto(), inspected.Proto()), tc.name)
	}
	joined := errors.Join(private, timeout)
	assert.Equal(t, joined, Original(joined))
}
