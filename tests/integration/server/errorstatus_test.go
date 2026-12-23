package server_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/server"
)

func statusBytes(t *testing.T, st *status.Status) []byte {
	t.Helper()
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(st.Proto())
	require.NoError(t, err)
	return data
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
	mapped := server.ErrorStatus(t.Context(), failure)
	assert.Equal(t, codes.OK, mapped.Code())
	assert.Equal(t, "all fine", mapped.Message())

	for _, recovery := range []bool{true, false} {
		t.Run(fmt.Sprintf("recovery %t", recovery), func(t *testing.T) {
			r := start(t, server.WithServices(calls{func() error { return failure }}), server.WithErrorMapper(server.ErrorMapperConfig{}),
				server.WithRecovery(recovery))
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
			r := start(t, server.WithServices(calls{func() error { return occurrence }}), server.WithErrorMapper(server.ErrorMapperConfig{}))
			t.Cleanup(func() { assert.NoError(t, r.stop(t)) })
			conn := dial(t, r.grpcAddress)

			want := server.ErrorStatus(t.Context(), occurrence)
			assert.Len(t, want.Details(), tc.details)
			for _, err := range []error{callUnary(t, conn), callStream(t, conn)} {
				got := status.Convert(err)
				assert.Equal(t, statusBytes(t, want), statusBytes(t, got))
				assert.NotContains(t, got.Proto().String(), private)
			}
		})
	}
	plain := errx.New(errx.Forbidden, "access denied")
	assert.Equal(t, statusBytes(t, status.New(codes.PermissionDenied, "access denied")),
		statusBytes(t, server.ErrorStatus(t.Context(), plain)))
}
