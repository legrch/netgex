package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/errx"
)

type gatewayErrorCalls struct{ calls }

func (gatewayErrorCalls) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	conn, err := grpc.NewClient(endpoint, opts...)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { _ = conn.Close() })

	return mux.HandlePath(http.MethodGet, "/records/error", func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		err := conn.Invoke(r.Context(), unaryMethod, new(emptypb.Empty), new(emptypb.Empty))
		if err != nil {
			_, outbound := runtime.MarshalerForRequest(mux, r)
			runtime.HTTPError(r.Context(), mux, outbound, w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func TestErrorMapper_GRPCAndGateway(t *testing.T) {
	const private = "private_marker_41"
	def := errx.Define(errx.Exhausted, "example.api", "limit_reached", "try again",
		errx.Fields("scope"), errx.Retry(2*time.Second))
	handler := calls{func() error {
		return fmt.Errorf("%s: %w", private, def.Cause(errors.New(private)).
			With("scope", "records").With(private, private))
	}}
	r := start(t, WithServices(gatewayErrorCalls{handler}), WithErrorMapper(ErrorMapperConfig{}))
	t.Cleanup(func() { assert.NoError(t, r.stop(t)) })

	conn := dial(t, r.grpcAddress)
	for _, err := range []error{callUnary(t, conn), callStream(t, conn)} {
		st := status.Convert(err)
		assert.NotContains(t, st.Proto().String(), private)
		assertRetryStatus(t, st)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, r.httpURL+"/records/error", http.NoBody)
	require.NoError(t, err)
	resp, err := noKeepAlive.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.NotContains(t, string(body), private)
	var wire statuspb.Status
	require.NoError(t, protojson.Unmarshal(body, &wire))
	assertRetryStatus(t, status.FromProto(&wire))
}

func assertRetryStatus(t *testing.T, st *status.Status) {
	t.Helper()
	assert.Equal(t, codes.ResourceExhausted, st.Code())
	assert.Equal(t, "try again", st.Message())
	details := st.Details()
	require.Len(t, details, 2)
	info, ok := details[0].(*errdetails.ErrorInfo)
	require.True(t, ok)
	assert.Equal(t, "example.api", info.GetDomain())
	assert.Equal(t, "limit_reached", info.GetReason())
	assert.Equal(t, map[string]string{"scope": "records"}, info.GetMetadata())
	retry, ok := details[1].(*errdetails.RetryInfo)
	require.True(t, ok)
	assert.Equal(t, 2*time.Second, retry.GetRetryDelay().AsDuration())
}

func TestErrorMapper_OptIn(t *testing.T) {
	def := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	r := start(t, WithServices(calls{func() error { return def }}))
	t.Cleanup(func() { assert.NoError(t, r.stop(t)) })
	st := status.Convert(callUnary(t, dial(t, r.grpcAddress)))
	assert.Equal(t, codes.Unknown, st.Code())
	assert.Equal(t, def.Message(), st.Message())
	assert.Empty(t, st.Details())
}
