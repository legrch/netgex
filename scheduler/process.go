package scheduler

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-co-op/gocron/v2"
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

// Shutdown stops scheduling work, cancels running jobs and waits for them to finish.
// It can be called before Run. Waiting is bounded by the caller's context; WithShutdownTimeout
// bounds the wait for jobs, which begins after any preparation in progress.
func (s *Scheduler) Shutdown(ctx context.Context) error {
	s.admissionClosed.Store(true)
	// mu is not taken: a slow preparation or start holds it, and ctx must bound this call.
	s.stopOnce.Do(func() {
		s.beginStop()
		// Shutdown outlives the caller's context on purpose; ctx bounds only the wait.
		go s.stop()
	})

	select {
	case <-s.shutdownDone:
		return s.shutdownErr
	case <-ctx.Done():
		return fmt.Errorf("scheduler shutdown: %w", ctx.Err())
	}
}

func (s *Scheduler) stop() {
	// Waits for a preparation or start in progress. Later ones see stopping and do nothing.
	s.mu.Lock()
	inner := s.inner
	s.mu.Unlock()
	// Created after the wait for mu, so that wait does not eat the time given to the jobs.
	ctx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()
	if inner != nil {
		if err := s.drain(ctx, inner); err != nil {
			s.shutdownErr = fmt.Errorf("scheduler shutdown: %w", err)
		}
	}
	s.mu.Lock()
	s.unregisterMetricsLocked()
	s.mu.Unlock()
	close(s.shutdownDone)
}

// drain waits for the runs in progress, whose contexts have ended with stopping, and then shuts gocron down.
// The wait is not left to gocron: it asks in a loop without a pause whether the jobs have ended (v2.21.2,
// executor.stop), which keeps a processor core busy for as long as a job takes to return.
// The jobs are removed first: gocron's own shutdown would stop their timers, and it comes only after the wait.
func (s *Scheduler) drain(ctx context.Context, inner gocron.Scheduler) error {
	// Removing a job stops its timer and ends the contexts of its runs, which stopping has ended already. It waits for no run.
	for _, job := range inner.Jobs() {
		_ = inner.RemoveJob(job.ID()) // fails only for a job that is gone
	}
	idle := make(chan struct{})
	go func() {
		s.runs.Wait()
		close(idle)
	}()
	select {
	case <-idle:
		return inner.ShutdownWithContext(ctx)
	case <-ctx.Done():
		// gocron has no jobs left to start, and is shut down once the late runs have returned.
		go func() {
			<-idle
			_ = inner.Shutdown() // nobody waits for it: Shutdown has reported the timeout
		}()
		return gocron.ErrStopJobsTimedOut
	}
}
