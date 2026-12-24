package scheduler

import (
	"context"
	"errors"
)

// PreRun prepares the scheduler for the server lifecycle.
func (s *Scheduler) PreRun(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.isStopping() {
		return nil
	}
	return s.prepareLocked()
}

// Run starts the scheduler once and waits for ctx to end or Shutdown to begin.
// Shutdown cancels and drains jobs separately, in server process order.
func (s *Scheduler) Run(ctx context.Context) error {
	if err := s.start(ctx); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
	case <-s.stopping.Done():
	}
	s.admissionClosed.Store(true)
	return nil
}

func (s *Scheduler) start(ctx context.Context) error {
	if err := s.prepare(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case ctx.Err() != nil, s.isStopping():
		return nil
	case s.started:
		return errors.New("scheduler already started")
	}
	// Serialize Start with Shutdown so shutdown cannot interrupt gocron's startup handshake.
	s.runCtx = ctx
	s.inner.Start()
	s.started = true
	return nil
}

func (s *Scheduler) prepare(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.isStopping() {
		return nil
	}
	return s.prepareLocked()
}

func (s *Scheduler) isStopping() bool { return s.stopping.Err() != nil }
