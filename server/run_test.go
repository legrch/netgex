package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// worker runs until its context ends, and its Shutdown waits for that.
type worker struct{ done chan struct{} }

func (worker) PreRun(context.Context) error { return nil }

func (w worker) Run(ctx context.Context) error {
	<-ctx.Done()
	close(w.done)
	return nil
}

func (w worker) Shutdown(ctx context.Context) error {
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type failing struct{ err error }

func (failing) PreRun(context.Context) error   { return nil }
func (f failing) Run(context.Context) error    { return f.err }
func (failing) Shutdown(context.Context) error { return nil }

func TestServer_FailedProcessStopsTheOthers(t *testing.T) {
	w := worker{done: make(chan struct{})}
	boom := errors.New("boom")
	srv := NewServer(
		WithLogger(quietLogger()),
		WithGRPCAddress(freeAddress(t)),
		WithHTTPAddress(freeAddress(t)),
		WithMetricsAddress(freeAddress(t)),
		WithPprofAddress(freeAddress(t)),
		WithCloseTimeout(2*time.Second),
		WithProcesses(w, failing{boom}),
	)

	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background()) }()

	select {
	case err := <-result:
		require.ErrorIs(t, err, boom)
	case <-time.After(10 * time.Second):
		t.Fatal("server did not stop")
	}
	select {
	case <-w.done:
	default:
		assert.Fail(t, "the worker's context was never canceled")
	}
}
