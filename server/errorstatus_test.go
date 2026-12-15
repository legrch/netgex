package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/errx"
)

type contextStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s contextStream) Context() context.Context { return s.ctx }

func statusBytes(t *testing.T, st *status.Status) []byte {
	t.Helper()
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(st.Proto())
	require.NoError(t, err)
	return data
}

// ErrorStatus and the mapper WithErrorMapper installs give the same bytes, for
// unary and streaming calls, in every branch of the documented order.
func TestErrorStatus_IsWhatTheInstalledMapperSends(t *testing.T) {
	live := t.Context()
	canceled, cancel := context.WithCancel(live)
	cancel()
	expired, stop := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer stop()

	classified := errx.Define(errx.Exhausted, "example.api", "busy", "try again", errx.Fields("queue"), errx.Retry(time.Second))
	derived := classified.Derive(errx.Message("try again later"), errx.Text("queue busy: low"))
	bare := errx.New(errx.Forbidden, "access denied", errx.Text("device revoked"))
	retried := errx.New(errx.Unavailable, "unavailable for now", errx.Retry(2*time.Second))
	private := errors.New("private")
	errs := []error{
		status.Error(codes.Aborted, "deliberate"),
		fmt.Errorf("w: %w", status.Error(codes.Aborted, "deliberate")),
		errors.Join(private, classified),
		fmt.Errorf("w: %w", classified.Cause(private).With("queue", "low").With("secret", "x")),
		derived.With("queue", "high"),
		bare.Cause(private),
		retried,
		fmt.Errorf("db: %w", context.DeadlineExceeded),
		context.Canceled,
		private,
	}

	srv := NewServer(WithErrorMapper(ErrorMapperConfig{}))
	require.NotNil(t, srv.errorMapper)
	for _, ctx := range []context.Context{live, canceled, expired} {
		for _, err := range errs {
			want := statusBytes(t, ErrorStatus(ctx, err))
			_, unary := srv.errorMapper.Unary(ctx, nil, &grpc.UnaryServerInfo{FullMethod: unaryMethod},
				func(context.Context, any) (any, error) { return nil, err })
			assert.Equal(t, want, statusBytes(t, status.Convert(unary)), "unary %v", err)
			stream := srv.errorMapper.Stream(nil, contextStream{ctx: ctx}, &grpc.StreamServerInfo{FullMethod: streamMethod},
				func(any, grpc.ServerStream) error { return err })
			assert.Equal(t, want, statusBytes(t, status.Convert(stream)), "stream %v", err)
		}
	}
	assert.Nil(t, ErrorStatus(live, nil))
}

// ErrorInfo metadata is a map: its packing must not depend on map order, or
// the same occurrence would give different bytes from call to call.
func TestErrorStatus_MultiKeyMetadataGivesTheSameBytesEveryTime(t *testing.T) {
	const repeats = 50
	keys := []string{"aa", "bb", "cc", "dd", "ee", "ff", "gg", "hh"}
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input", errx.Fields(keys...), errx.Retry(time.Second))
	occurrence := def.Cause(errors.New("private"))
	for _, key := range keys {
		occurrence = occurrence.With(key, "value of "+key)
	}
	srv := NewServer(WithErrorMapper(ErrorMapperConfig{}))
	want := statusBytes(t, ErrorStatus(t.Context(), occurrence))
	for range repeats {
		require.Equal(t, want, statusBytes(t, ErrorStatus(t.Context(), occurrence)))
		_, unary := srv.errorMapper.Unary(t.Context(), nil, &grpc.UnaryServerInfo{FullMethod: unaryMethod},
			func(context.Context, any) (any, error) { return nil, occurrence })
		require.Equal(t, want, statusBytes(t, status.Convert(unary)))
		stream := srv.errorMapper.Stream(nil, contextStream{ctx: t.Context()}, &grpc.StreamServerInfo{FullMethod: streamMethod},
			func(any, grpc.ServerStream) error { return occurrence })
		require.Equal(t, want, statusBytes(t, status.Convert(stream)))
	}
}

// okStatusError is a failed call that claims success through GRPCStatus.
type okStatusError struct{}

func (okStatusError) Error() string              { return "private_ok_marker" }
func (okStatusError) GRPCStatus() *status.Status { return status.New(codes.OK, "all fine") }

// ErrorStatus is what the mapper produces. A status with the code OK on a
// failed call is the one case where the client receives something else: the
// built-in recovery answers the call Unknown. Without recovery gRPC answers
// it itself, and the code depends on the gRPC version (Unknown or Internal),
// so that case checks only that the call fails without details.
func TestErrorStatus_OKStatusOnAFailedCallDoesNotReachTheClient(t *testing.T) {
	var failure error = okStatusError{}
	mapped := ErrorStatus(t.Context(), failure)
	assert.Equal(t, codes.OK, mapped.Code())
	assert.Equal(t, "all fine", mapped.Message())

	for _, recovery := range []bool{true, false} {
		t.Run(fmt.Sprintf("recovery %t", recovery), func(t *testing.T) {
			r := start(t, WithServices(calls{func() error { return failure }}), WithErrorMapper(ErrorMapperConfig{}),
				WithRecovery(recovery))
			t.Cleanup(func() { assert.NoError(t, r.stop(t)) })
			conn := dial(t, r.grpcAddress)
			for _, err := range []error{callUnary(t, conn), callStream(t, conn)} {
				got := status.Convert(err)
				assert.NotEqual(t, codes.OK, got.Code())
				if recovery {
					assert.Equal(t, codes.Unknown, got.Code())
					assert.Equal(t, "rpc error: code = OK desc = all fine", got.Message())
				}
				assert.Empty(t, got.Details())
			}
		})
	}
}

// A bare definition reaches a gRPC client as code and message, with a lone
// RetryInfo when it declares one, and the bytes equal ErrorStatus.
func TestErrorStatus_BareDefinitionOnTheWire(t *testing.T) {
	const private = "private_marker_77"
	cases := []struct {
		name    string
		def     *errx.Def
		details int
	}{
		{"plain", errx.New(errx.Forbidden, "access denied", errx.Text(private)), 0},
		{"retried", errx.New(errx.Unavailable, "unavailable for now", errx.Retry(2*time.Second), errx.Text(private)), 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The handler captures an occurrence made before the server starts and never changed.
			occurrence := tc.def.Cause(errors.New(private))
			r := start(t, WithServices(calls{func() error { return occurrence }}), WithErrorMapper(ErrorMapperConfig{}))
			t.Cleanup(func() { assert.NoError(t, r.stop(t)) })
			conn := dial(t, r.grpcAddress)

			want := ErrorStatus(t.Context(), occurrence)
			assert.Len(t, want.Details(), tc.details)
			for _, err := range []error{callUnary(t, conn), callStream(t, conn)} {
				got := status.Convert(err)
				assert.Equal(t, statusBytes(t, want), statusBytes(t, got))
				assert.NotContains(t, got.Proto().String(), private)
			}
		})
	}
	plain := errx.New(errx.Forbidden, "access denied")
	assert.Equal(t, statusBytes(t, status.New(codes.PermissionDenied, "access denied")), statusBytes(t, ErrorStatus(t.Context(), plain)))
}
