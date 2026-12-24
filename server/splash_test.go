package server

import (
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServer_DisplaySplash(t *testing.T) {
	// Arrange
	s := NewServer(
		WithGRPCAddress(":50051"),
		WithHTTPAddress(":8081"),
		WithMetricsAddress(":9091"),
		WithPprofAddress(":6060"),
		WithReflection(true),
		WithHealthCheck(true),
		WithSwaggerDir("./api"),
		WithSwaggerBasePath("/api/v1"),
	)

	// Act & Assert - Just make sure it doesn't panic
	require.NotPanics(t, func() {
		s.displaySplash()
	})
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

// Without the directory the gateway has no Swagger UI, and a link to it would be broken.
func TestSplashScreen_Swagger(t *testing.T) {
	assert.Contains(t, NewServer(WithSwaggerDir(t.TempDir())).splashScreen().String(), "Swagger UI")
	assert.NotContains(t, NewServer(WithSwaggerDir("absent")).splashScreen().String(), "Swagger UI")
	assert.NotContains(t, NewServer(WithSwaggerDir(t.TempDir()), WithSwagger(false)).splashScreen().String(), "Swagger UI")
}
