package server_test

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

func listening(address string) bool {
	conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
	return err == nil && conn.Close() == nil
}

func TestServer_PprofSwitch(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		address := testkit.FreeAddress(t)
		r := start(t, server.WithPprofAddress(address), server.WithPprof(enabled))
		if enabled {
			assert.Eventually(t, func() bool { return listening(address) }, 2*time.Second, 20*time.Millisecond)
		} else {
			assert.Never(t, func() bool { return listening(address) }, 300*time.Millisecond, 50*time.Millisecond)
		}
		require.NoError(t, r.stop(t))
	}
}

func TestServer_SwaggerSwitch(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "api.swagger.json"), []byte("{}"), 0o600))

	r := start(t, server.WithSwaggerDir(dir))
	code, _ := get(t, r.httpURL+"/swagger/doc.json")
	assert.Equal(t, http.StatusOK, code)
	require.NoError(t, r.stop(t))

	r = start(t, server.WithSwaggerDir(dir), server.WithSwagger(false))
	code, _ = get(t, r.httpURL+"/swagger/doc.json")
	assert.Equal(t, http.StatusNotFound, code)
	require.NoError(t, r.stop(t))
}
