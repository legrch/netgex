package server

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	deadlockChild = "NETGEX_DEADLOCK_CHILD"
	deadlockMode  = "NETGEX_DEADLOCK_MODE"
)

// The global logging backend makes the logger of the server the default logger of
// the process. slog redirects the log package into the default logger when its
// handler is not slog's own, so a handler that writes through the log package, as
// the one of an application that never configured one does, would be called by the
// log package that it is called from, on the same goroutine, and wait for a lock
// that it holds. The server must publish a logger that does not do that: it starts
// and stops, and the process logs through both packages afterwards. Each case runs
// in a process of its own, with a deadline.
func TestServer_GlobalLoggingBackendDoesNotDeadlockTheLogPackage(t *testing.T) {
	for _, mode := range []string{"no_logger", "default_logger"} {
		t.Run(mode, func(t *testing.T) {
			if os.Getenv(deadlockChild) == "" {
				cmd := exec.Command(os.Args[0], "-test.run=^TestServer_GlobalLoggingBackendDoesNotDeadlockTheLogPackage$/^"+mode+"$",
					"-test.count=1", "-test.v", "-test.timeout=60s")
				cmd.Env = append(os.Environ(), deadlockChild+"=1", deadlockMode+"="+mode)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				passed := "--- PASS: TestServer_GlobalLoggingBackendDoesNotDeadlockTheLogPackage/" + mode
				assert.Contains(t, string(out), passed, "the child did not run the test")
				return
			}

			// Nothing here is restored: the process is this test's own
			log.SetOutput(&logBuffer{})
			opts := []Option{
				WithGRPCAddress(freeAddress(t)),
				WithHTTPAddress(freeAddress(t)),
				WithMetricsAddress(freeAddress(t)),
				WithPprofAddress(freeAddress(t)),
				WithCloseTimeout(2 * time.Second),
				WithTelemetry(),
			}
			if mode == "default_logger" {
				opts = append(opts, WithLogger(slog.Default()))
			}
			srv := NewServer(opts...)
			srv.cfg.Telemetry.Logging.Enabled = true
			srv.cfg.Telemetry.Logging.Backend = "global"

			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				err := srv.Run(ctx)
				log.Print("through the log package")
				slog.Info("through slog")
				done <- err
			}()

			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(15 * time.Second):
				t.Fatal("the server, or the log package after it, is deadlocked")
			}
		})
	}
}
