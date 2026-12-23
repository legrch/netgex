package server_test

import (
	"net/http"
	"testing"

	"github.com/rs/cors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/server"
)

func allowOriginHeader(t *testing.T, url, origin string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Origin", origin)
	resp, err := noKeepAlive.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.Header.Get("Access-Control-Allow-Origin")
}

func TestServer_CORSOnlyWhenRequested(t *testing.T) {
	r := start(t)
	assert.Empty(t, allowOriginHeader(t, r.httpURL+"/health", "https://other.example"))
	require.NoError(t, r.stop(t))
}

func TestServer_CORSAllowlist(t *testing.T) {
	r := start(t, server.WithGatewayCORS(cors.Options{AllowedOrigins: []string{"https://app.example"}}))
	assert.Equal(t, "https://app.example", allowOriginHeader(t, r.httpURL+"/health", "https://app.example"))
	assert.Empty(t, allowOriginHeader(t, r.httpURL+"/health", "https://other.example"))
	require.NoError(t, r.stop(t))
}

// A zero cors.Options is not "no CORS": it allows every origin.
func TestServer_CORSZeroOptionsAllowEveryOrigin(t *testing.T) {
	r := start(t, server.WithGatewayCORS(cors.Options{}))
	assert.Equal(t, "*", allowOriginHeader(t, r.httpURL+"/health", "https://other.example"))
	require.NoError(t, r.stop(t))
}
