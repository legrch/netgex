package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
)

// slowStop is a process that overruns the budget of its own shutdown.
type slowStop struct{ took time.Duration }

func (slowStop) PreRun(context.Context) error { return nil }
func (slowStop) Run(context.Context) error    { return nil }
func (p slowStop) Shutdown(context.Context) error {
	time.Sleep(p.took)
	return nil
}

// budget notes the state of the context its shutdown receives.
type budget struct{ got chan error }

func (budget) PreRun(context.Context) error { return nil }
func (budget) Run(context.Context) error    { return nil }
func (b budget) Shutdown(ctx context.Context) error {
	b.got <- ctx.Err()
	return nil
}

// A process stopped after a slow drain, such as the telemetry service that must
// flush what it has, still gets a live context.
func TestServer_LateShutdownGetsALiveContext(t *testing.T) {
	late := budget{got: make(chan error, 1)}
	s := NewServer(WithLogger(testkit.QuietLogger()), WithCloseTimeout(200*time.Millisecond))

	// Processes stop last to first: the slow drain goes before the late one
	require.Empty(t, s.shutdown(context.Background(), []Process{late, slowStop{took: 400 * time.Millisecond}}))

	assert.NoError(t, testkit.Receive(t, late.got), "the context had expired before the process was asked to stop")
}

// prepared is a process that notes whether it has been stopped again.
type prepared struct{ stopped chan struct{} }

func (prepared) PreRun(context.Context) error { return nil }
func (prepared) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}
func (p prepared) Shutdown(context.Context) error {
	close(p.stopped)
	return nil
}

// holding is a process whose Run, or Shutdown, or both, ignore their contexts
// until the test lets them go.
type holding struct {
	release        chan struct{}
	run, shutdown  bool
	stopped        chan struct{}
	shutdownCalled chan struct{}
}

func newHolding(t *testing.T, run, shutdown bool) *holding {
	t.Helper()
	h := &holding{
		release: make(chan struct{}), run: run, shutdown: shutdown,
		stopped: make(chan struct{}), shutdownCalled: make(chan struct{}),
	}
	t.Cleanup(func() { close(h.release) })
	return h
}

func (*holding) PreRun(context.Context) error { return nil }
func (h *holding) Run(ctx context.Context) error {
	if h.run {
		<-h.release
		return nil
	}
	<-ctx.Done()
	return nil
}
func (h *holding) Shutdown(context.Context) error {
	close(h.shutdownCalled)
	if h.shutdown {
		<-h.release
	}
	close(h.stopped)
	return nil
}

// A Shutdown that ignores its context does not keep the others from stopping: it
// is given its budget, reported as a timeout, and the next process is stopped.
func TestShutdown_ThatIgnoresItsContextIsHeldToItsBudget(t *testing.T) {
	previous := shutdownSlack
	shutdownSlack = 100 * time.Millisecond
	t.Cleanup(func() { shutdownSlack = previous })

	hung := newHolding(t, false, true)
	neighbor := prepared{stopped: make(chan struct{})}
	srv := NewServer(WithLogger(testkit.QuietLogger()), WithCloseTimeout(200*time.Millisecond))

	errs := srv.shutdown(t.Context(), []Process{neighbor, hung}) // last to first: hung goes first

	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], ErrShutdownTimeout)
	testkit.Receive(t, neighbor.stopped) // the process after the hung one was still stopped
}
