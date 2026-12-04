package server

import (
	"net/http"
	"testing"

	"github.com/rs/cors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func allowOriginHeader(t *testing.T, url, origin string) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Origin", origin)
	resp, err := noKeepAlive.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.Header.Get("Access-Control-Allow-Origin")
}

// The metrics collectors still live in the process-wide registry here, so this
// file runs one server only.
func TestServer_CORSOnlyWhenRequested(t *testing.T) {
	r := start(t)
	assert.Empty(t, allowOriginHeader(t, r.httpURL+"/health", "https://other.example"))
	require.NoError(t, r.stop(t))
}

func TestServer_GatewayOptionsCarryCORSAllowlist(t *testing.T) {
	s := NewServer(WithLogger(quietLogger()), WithGatewayCORS(cors.Options{AllowedOrigins: []string{"https://app.example"}}))
	assert.True(t, s.gwCORSEnabled)
}
