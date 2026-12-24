package server_test

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/server"
)

// The size of a message is for the options of the gRPC server alone to bound: a limit in
// the gateway would refuse the answer of a method that has done its work.
func TestServer_GatewayPassesALargeResponse(t *testing.T) {
	const size = 5 << 20 // gRPC clients take 4 MiB by default
	large := &fake.Account{OnShow: func(context.Context) (*testapi.AccountResponse, error) {
		return &testapi.AccountResponse{Name: strings.Repeat("x", size)}, nil
	}}
	r := start(t, server.WithServices(account{large}), server.WithGRPCServerOptions(grpc.MaxSendMsgSize(2*size)))
	code, body := get(t, r.httpURL+"/v1/account")
	assert.Equal(t, http.StatusOK, code)
	assert.Greater(t, len(body), size)
	require.NoError(t, r.stop(t))
}

// The proxy settings are read once for each process, so the test runs itself in another.
func TestServer_GatewayUsesNoProxy(t *testing.T) {
	const inChild = "NETGEX_TEST_PROXY_CHILD"
	if os.Getenv(inChild) == "" {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServer_GatewayUsesNoProxy$")
		child.Env = append(os.Environ(), inChild+"=1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=", "no_proxy=")
		output, err := child.CombinedOutput()
		require.NoError(t, err, string(output))
		return
	}
	_, port, err := net.SplitHostPort(testkit.FreeAddress(t))
	require.NoError(t, err)
	// Unlike 127.0.0.1, this one goes through a proxy when there is one
	r := start(t, server.WithServices(account{&fake.Account{}}), server.WithGRPCAddress("0.0.0.0:"+port))
	code, body := get(t, r.httpURL+"/v1/account")
	assert.Equal(t, http.StatusOK, code, body)
	require.NoError(t, r.stop(t))
}
