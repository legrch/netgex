package server_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

// store is a process that a worker uses.
type store struct{ closed chan struct{} }

func (store) PreRun(context.Context) error     { return nil }
func (store) Run(context.Context) error        { return nil }
func (s store) Shutdown(context.Context) error { close(s.closed); return nil }

func TestServer_WorkerIsDoneBeforeWhatItUses(t *testing.T) {
	db := store{closed: make(chan struct{})}
	started, usable := make(chan struct{}), make(chan bool, 1)
	r := start(t, server.WithProcesses(db, server.NewWorker("sweep", func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		select {
		case <-db.closed:
			usable <- false
		default:
			usable <- true
		}
		return ctx.Err() // the error of the stop is no failure
	})))
	testkit.Receive(t, started)
	require.NoError(t, r.stop(t))
	assert.True(t, testkit.Receive(t, usable))
	testkit.Receive(t, db.closed)
}

func TestServer_WorkerThatFailsStopsTheServer(t *testing.T) {
	broken, fail := errors.New("broken"), make(chan struct{})
	r := start(t, server.WithProcesses(server.NewWorker("sweep", func(context.Context) error { <-fail; return broken })))
	close(fail)
	err := testkit.Receive(t, r.done)
	require.ErrorIs(t, err, broken)
	require.ErrorContains(t, err, `worker "sweep"`)
}
