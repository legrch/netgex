package scheduler

import (
	"context"

	"github.com/legrch/netgex/worker"
)

// WorkerConfig describes a Worker.
//
// Deprecated: use worker.Config.
type WorkerConfig = worker.Config

// PassResult is what became of one pass of a Worker.
//
// Deprecated: use worker.Result.
type PassResult = worker.Result

// PanicError is the error of a pass of a Worker that panicked, with WorkerConfig.RecoverPanic.
//
// Deprecated: use worker.PanicError.
type PanicError = worker.PanicError

// Worker is a process of a server that works in passes.
//
// Deprecated: use worker.Worker.
type Worker = worker.Worker

// NewPeriodic returns a worker that waits for its next tick after every pass.
//
// Deprecated: use worker.NewPeriodic.
//
//nolint:gocritic // the API takes a value
func NewPeriodic(cfg WorkerConfig, pass func(ctx context.Context) error) *Worker {
	return worker.NewPeriodic(cfg, pass)
}

// NewPolling returns a worker that goes straight on after a pass that found work.
//
// Deprecated: use worker.NewPolling.
//
//nolint:gocritic // the API takes a value
func NewPolling(cfg WorkerConfig, pass func(ctx context.Context) (worked bool, err error)) *Worker {
	return worker.NewPolling(cfg, pass)
}
