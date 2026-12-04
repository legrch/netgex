package server

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A profile in progress holds up the pprof server's shutdown. The application's
// listeners must close without waiting for it.
func TestServer_ProfileDoesNotDelayTheApplication(t *testing.T) {
	pprofAddress := freeAddress(t)
	r := start(t, WithPprofAddress(pprofAddress), WithCloseTimeout(3*time.Second))
	require.Eventually(t, func() bool { return listening(pprofAddress) }, 2*time.Second, 20*time.Millisecond)

	go func() {
		resp, err := http.Get("http://" + pprofAddress + "/debug/pprof/profile?seconds=30") //nolint:noctx // the server ends it
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	// The profile is under way once its handler is on a goroutine of the pprof server
	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + pprofAddress + "/debug/pprof/goroutine?debug=2") //nolint:noctx // the server ends it
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		dump, _ := io.ReadAll(resp.Body)
		return strings.Contains(string(dump), "pprof.Profile(")
	}, 5*time.Second, 20*time.Millisecond, "the profile did not start")
	r.cancel()

	for _, address := range []string{r.httpURL[len("http://"):], r.grpcAddress} {
		assert.Eventually(t, func() bool { return !listening(address) }, time.Second, 20*time.Millisecond,
			"listener %s is still open", address)
	}
	assert.True(t, listening(pprofAddress) || listening(r.metricsURL[len("http://"):]),
		"diagnostics stay available during the drain")
	require.Error(t, receive(t, r.done), "the unfinished profile is still reported")
}
