package scheduler

import (
	"context"
	"errors"
	"fmt"
)

// PreRun prepares the scheduler for the server lifecycle.
func (*Scheduler) PreRun(context.Context) error { return nil }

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
	return nil
}

func (s *Scheduler) start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case ctx.Err() != nil, s.isStopping():
		return nil
	case s.started:
		return errors.New("scheduler already started")
	}
	// Serialize Start with Shutdown so shutdown cannot interrupt gocron's startup handshake.
	s.inner.Start()
	s.started = true
	return nil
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
	s.mu.Lock()
	if !s.isStopping() {
		close(s.stopping)
		go s.stop()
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
	if err := s.inner.ShutdownWithContext(ctx); err != nil {
		s.shutdownErr = fmt.Errorf("scheduler shutdown: %w", err)
	}
	close(s.shutdownDone)
}
