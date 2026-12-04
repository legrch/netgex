package server

import (
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listening(address string) bool {
	conn, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
	return err == nil && conn.Close() == nil
}

func TestServer_PprofSwitch(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		address := freeAddress(t)
		r := start(t, WithPprofAddress(address), WithPprof(enabled))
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

	r := start(t, WithSwaggerDir(dir))
	code, _ := get(t, r.httpURL+"/swagger/doc.json")
	assert.Equal(t, http.StatusOK, code)
	require.NoError(t, r.stop(t))

	r = start(t, WithSwaggerDir(dir), WithSwagger(false))
	code, _ = get(t, r.httpURL+"/swagger/doc.json")
	assert.Equal(t, http.StatusNotFound, code)
	require.NoError(t, r.stop(t))
}

// printed returns what f writes to stdout.
func printed(t *testing.T, f func()) string {
	t.Helper()
	read, write, err := os.Pipe()
	require.NoError(t, err)
	stdout := os.Stdout
	os.Stdout = write
	defer func() { os.Stdout = stdout }()

	f()
	require.NoError(t, write.Close())
	out, err := io.ReadAll(read)
	require.NoError(t, err)
	return string(out)
}

func TestServer_SplashSwitch(t *testing.T) {
	assert.Contains(t, printed(t, NewServer().displaySplash), "Endpoints:")
	assert.Empty(t, printed(t, NewServer(WithSplash(false)).displaySplash))
}

func TestServer_SplashOmitsDisabledPprof(t *testing.T) {
	assert.Contains(t, NewServer().splashScreen().String(), "Profiling: :6060")
	assert.NotContains(t, NewServer(WithPprof(false)).splashScreen().String(), "Profiling:")
}
