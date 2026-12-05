package telemetry

import (
	"io"
	"log"
	"log/slog"
	"slices"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// A server makes its providers the process-wide ones for as long as it runs and
// gives the process back what it had when it stops. Without that, whatever ends a
// run, a process that fails a moment after the publication, a context that is
// canceled, leaves the globals pointing at providers that are being stopped, and
// the SDK cannot unbind them once something has taken a tracer from them.
//
// Each global has a slot. A claim on a slot sets the value and remembers what was
// there; releasing it puts that back, but only while the value is still the one
// the claim set: a server that published after this one owns the global by then,
// and an application that set its own has the last word. Claims released out of
// order are unlinked from the chain, so that the one made after them does not
// restore, on its own release, a provider that has been stopped in between.

// slot is one process-wide value that servers claim.
type slot[T any] struct {
	mu      sync.Mutex
	current func() T
	set     func(T)
	// claims are the live claims, oldest first
	claims []*claim[T]
	// first and last are called when the first claim is made and the last released
	first, last func()
}

// claim is the value a server set and the one it replaced.
type claim[T any] struct{ value, previous T }

// claim makes value the process-wide one and returns the function that gives the
// previous one back. It may be called once.
func (s *slot[T]) claim(value T) (release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.claims) == 0 && s.first != nil {
		s.first()
	}
	c := &claim[T]{value: value, previous: s.current()}
	s.set(value)
	s.claims = append(s.claims, c)

	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		i := slices.Index(s.claims, c)
		if i < 0 {
			return
		}
		s.claims = slices.Delete(s.claims, i, i+1)
		for _, later := range s.claims {
			if same(later.previous, c.value) {
				later.previous = c.previous
			}
		}
		if same(s.current(), c.value) {
			s.set(c.previous)
		}
		if len(s.claims) == 0 && s.last != nil {
			s.last()
		}
	}
}

// same reports whether two values are the same one. Values of a type that cannot
// be compared are not.
func same[T any](a, b T) (equal bool) {
	defer func() {
		if recover() != nil {
			equal = false
		}
	}()
	return any(a) == any(b)
}

var (
	tracerProviders = &slot[trace.TracerProvider]{
		current: otel.GetTracerProvider,
		set:     otel.SetTracerProvider,
	}
	meterProviders = &slot[metric.MeterProvider]{
		current: otel.GetMeterProvider,
		set:     otel.SetMeterProvider,
	}
	propagators = &slot[propagation.TextMapPropagator]{
		current: otel.GetTextMapPropagator,
		set:     otel.SetTextMapPropagator,
	}
	loggers = newLoggerSlot()
)

// publishedPropagator is the propagator a server sets. It is a pointer type, which
// can be compared: the composite propagator is a slice.
type publishedPropagator struct{ propagation.TextMapPropagator }

// newLoggerSlot creates the slot of the default logger. Setting the default
// logger also points the log package at it, which setting the previous one back
// does not undo: the writer and the flags of the log package are put back with it.
func newLoggerSlot() *slot[*slog.Logger] {
	var writer io.Writer
	var flags int
	return &slot[*slog.Logger]{
		current: slog.Default,
		set:     slog.SetDefault,
		first: func() {
			writer, flags = log.Writer(), log.Flags()
		},
		last: func() {
			log.SetOutput(writer)
			log.SetFlags(flags)
		},
	}
}
