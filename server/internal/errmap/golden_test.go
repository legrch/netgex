package errmap

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/errx"
)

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
