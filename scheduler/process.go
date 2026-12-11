package scheduler

import (
	"context"
	"errors"
	"fmt"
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
	case <-s.stopping:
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

func (s *Scheduler) isStopping() bool {
	select {
	case <-s.stopping:
		return true
	default:
		return false
	}
}

// Shutdown stops scheduling work, cancels running jobs and waits for them to finish.
// It can be called before Run. Waiting is bounded by the caller's context and WithShutdownTimeout.
func (s *Scheduler) Shutdown(ctx context.Context) error {
	s.admissionClosed.Store(true)
	s.mu.Lock()
	if !s.isStopping() {
		close(s.stopping)
		go s.stop() //nolint:gosec // G118: shutdown outlives the caller's context on purpose; ctx bounds only the wait.
	}
	s.mu.Unlock()

	select {
	case <-s.shutdownDone:
		return s.shutdownErr
	case <-ctx.Done():
		return fmt.Errorf("scheduler shutdown: %w", ctx.Err())
	}
}

func (s *Scheduler) stop() {
	ctx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()
	s.mu.Lock()
	inner := s.inner
	s.mu.Unlock()
	if inner != nil {
		if err := inner.ShutdownWithContext(ctx); err != nil {
			s.shutdownErr = fmt.Errorf("scheduler shutdown: %w", err)
		}
	}
	s.mu.Lock()
	s.unregisterMetricsLocked()
	s.mu.Unlock()
	close(s.shutdownDone)
}
