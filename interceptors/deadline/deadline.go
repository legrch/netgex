// Package deadline limits the time of calls on the server's side.
package deadline

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
)

var errBudget = errors.New("deadline: server budget exceeded")

// Policy sets the limits. All durations must be nonnegative.
type Policy struct {
	Default time.Duration // For every unary method. Zero adds no limit.

	// Procedures replaces Default for the methods it names, such as
	// "/acme.v1.Billing/GetPlan". Zero adds no limit for that method.
	Procedures map[string]time.Duration
}

// New returns an interceptor that ends the context of a unary call when its limit
// is over. An earlier deadline of the caller still applies. A method that has not asked
// for its request by then, because an interceptor took too long, does not start.
//
// The limit is cooperative: a method that ignores its context keeps running and
// keeps the caller waiting. A call whose limit is over when the method returns
// ends with context.DeadlineExceeded whatever the method answered, so an action may
// have taken effect: its outcome is unknown. The response is held back until then,
// because a transport such as HTTP cannot take back what it sent.
func New(policy Policy) (connect.ServerInterceptor, error) {
	if policy.Default < 0 {
		return nil, fmt.Errorf("deadline: the default must be nonnegative, got %s", policy.Default)
	}
	limits := make(map[string]time.Duration, len(policy.Procedures))
	for procedure, limit := range policy.Procedures {
		if limit < 0 {
			return nil, fmt.Errorf("deadline: the limit of %s must be nonnegative, got %s", procedure, limit)
		}
		limits[procedure] = limit
	}
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			limit, ok := limits[spec.Procedure]
			if !ok {
				limit = policy.Default
			}
			if limit == 0 || spec.StreamType != connect.StreamTypeUnary {
				return next(ctx, spec, stream)
			}
			limited, cancel := context.WithTimeoutCause(ctx, limit, errBudget)
			defer cancel()
			held := &heldStream{ServerStream: stream, over: limited.Err}
			err := next(limited, spec, held)
			if errors.Is(context.Cause(limited), errBudget) {
				err = context.DeadlineExceeded
			}
			return held.finish(err)
		}
	}, nil
}

// heldStream keeps the response of a unary call until the call is decided. The
// lock is for a method that an interceptor inside this one no longer waits for.
type heldStream struct {
	connect.ServerStream
	over func() error // why the call has no time left

	mu       sync.Mutex
	finished bool
	headers  bool
	sent     bool
	response any
}

var errFinished = errors.New("deadline: the call has ended")

// Receive keeps a method from starting after the limit.
func (s *heldStream) Receive(msg any) error {
	if err := s.over(); err != nil {
		return err
	}
	return s.ServerStream.Receive(msg)
}

func (s *heldStream) SendHeaders() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return errFinished
	}
	s.headers = true
	return nil
}

func (s *heldStream) Send(msg any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return errFinished
	}
	if s.sent {
		return errors.New("deadline: a unary method sent two responses")
	}
	s.sent, s.response = true, msg
	return nil
}

// finish sends what was held, unless the call failed.
func (s *heldStream) finish(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = true
	if err != nil {
		return err
	}
	if s.headers {
		if err := s.ServerStream.SendHeaders(); err != nil {
			return err
		}
	}
	if !s.sent {
		return nil
	}
	return s.ServerStream.Send(s.response)
}
