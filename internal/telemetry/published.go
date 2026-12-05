package telemetry

import (
	"context"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	metricembedded "go.opentelemetry.io/otel/metric/embedded"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	traceembedded "go.opentelemetry.io/otel/trace/embedded"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// A server makes its providers the process-wide ones when it has started, and
// retires them when it stops. The process-wide providers are three objects of
// netgex, one tracer provider, one meter provider and one propagator, that every
// server of the process shares. Each is put into the OpenTelemetry globals once
// per process, with no lock of netgex held: OpenTelemetry binds what was taken
// before anything was set when it is set, and calls the application's error
// handler there, which may call OpenTelemetry again. What a server publishes is
// the delegate those objects hand their work to, swapped under globalsMu, which
// never calls into OpenTelemetry. A server that stops retires its own delegate, if
// it is still the current one: the object then does nothing, and what another server
// published after it, or the application set itself, is left alone. It writes no
// global when it stops.
//
// The SDK binds its default providers, the proxies that spans, tracers and
// propagators taken before anything was set go through, to the first provider ever
// set, once and for good. That is one of these objects, and so they follow the
// delegate of whichever server publishes last. The instruments of a meter are the
// exception: they belong to the meter provider of the server that was current when
// they were created, and record nothing once that server has stopped.

// globalsMu serializes the publications of the servers of a process, so that two
// servers that start together do not interleave their delegates. No setter of a
// global runs while it, or any other lock of netgex, is held.
var globalsMu sync.Mutex

// process is what this process publishes. It is a variable for the tests, which
// start from a process that has published nothing.
var process = newProcessGlobals()

// delegatesMu guards the delegates of the process-wide objects. It is a leaf: nothing
// is called with it held.
var delegatesMu sync.Mutex

// delegate is what one server published to a slot. Retiring it gives the slot back to
// the one that was there before, if that is still running, so a server that fails to
// start does not take the providers of another that runs.
type delegate[T any] struct {
	value T
	prev  *delegate[T]
	dead  bool // guarded by delegatesMu
}

// slot is where a process-wide object keeps what it delegates to.
type slot[T any] struct {
	current   atomic.Pointer[delegate[T]]
	noop      *delegate[T]
	wanted    atomic.Bool
	installed atomic.Bool
}

func newSlot[T any](noop T) *slot[T] {
	s := &slot[T]{noop: &delegate[T]{value: noop}}
	s.current.Store(s.noop)
	return s
}

// publish makes value what the slot delegates to, and returns the function that
// retires it.
func (s *slot[T]) publish(value T) (retire func()) {
	delegatesMu.Lock()
	defer delegatesMu.Unlock()
	mine := &delegate[T]{value: value, prev: s.current.Load()}
	s.current.Store(mine)
	s.wanted.Store(true)
	return func() {
		delegatesMu.Lock()
		defer delegatesMu.Unlock()
		mine.dead = true
		if s.current.Load() != mine {
			return // another server published after this one, or took over since
		}
		next := mine.prev
		for next.dead {
			next = next.prev
		}
		s.current.Store(next)
	}
}

// processGlobals is the three process-wide objects.
type processGlobals struct {
	tracer     *processTracerProvider
	meter      *processMeterProvider
	propagator *processPropagator
}

func newProcessGlobals() *processGlobals {
	return &processGlobals{
		tracer:     &processTracerProvider{slot: newSlot[trace.TracerProvider](tracenoop.NewTracerProvider())},
		meter:      &processMeterProvider{slot: newSlot[metric.MeterProvider](metricnoop.NewMeterProvider())},
		propagator: &processPropagator{slot: newSlot[propagation.TextMapPropagator](propagation.NewCompositeTextMapPropagator())},
	}
}

// install puts the objects a server has published into the OpenTelemetry globals,
// each at most once per process, by the first caller that finds it wanted. It must
// be called with no lock held, and does not wait for another caller that is
// installing: OpenTelemetry may be stuck in its own handler for an error of the
// application.
func (g *processGlobals) install() {
	if g.tracer.wanted.Load() && g.tracer.installed.CompareAndSwap(false, true) {
		otel.SetTracerProvider(g.tracer)
	}
	if g.meter.wanted.Load() && g.meter.installed.CompareAndSwap(false, true) {
		otel.SetMeterProvider(g.meter)
	}
	if g.propagator.wanted.Load() && g.propagator.installed.CompareAndSwap(false, true) {
		otel.SetTextMapPropagator(g.propagator)
	}
}

// processTracerProvider is the tracer provider of the process.
type processTracerProvider struct {
	traceembedded.TracerProvider
	*slot[trace.TracerProvider]
}

// Tracer returns a tracer that records into the provider that is current when a
// span starts, and nothing while none is.
func (p *processTracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	if p.current.Load() == p.noop {
		return tracenoop.NewTracerProvider().Tracer(name, opts...)
	}
	return &processTracer{provider: p, name: name, opts: opts}
}

// ForceFlush flushes the provider that is current: what the SDK's providers offer,
// and a caller that has the provider of the process asks for, is not lost behind
// the provider of the server.
func (p *processTracerProvider) ForceFlush(ctx context.Context) error {
	if flusher, ok := p.current.Load().value.(interface{ ForceFlush(context.Context) error }); ok {
		return flusher.ForceFlush(ctx)
	}
	return nil
}

// processTracer is a tracer of the process-wide provider: it follows the delegate,
// so the ones handed out before a server stopped stop recording with it.
type processTracer struct {
	traceembedded.Tracer
	provider *processTracerProvider
	name     string
	opts     []trace.TracerOption
	cache    atomic.Pointer[followed]
}

// followed is the tracer of one delegate.
type followed struct {
	delegate *delegate[trace.TracerProvider]
	tracer   trace.Tracer
}

// Start starts a span with the tracer of the current delegate.
func (t *processTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	delegate := t.provider.current.Load()
	cached := t.cache.Load()
	if cached == nil || cached.delegate != delegate {
		cached = &followed{delegate, delegate.value.Tracer(t.name, t.opts...)}
		t.cache.Store(cached)
	}
	return cached.tracer.Start(ctx, name, opts...)
}

// publishTracerProvider makes tp what the process-wide tracer provider delegates to,
// and returns the function that retires it. It writes no global: install does,
// outside the lock.
func publishTracerProvider(tp trace.TracerProvider) (retire func()) {
	return process.tracer.publish(tp)
}

// processMeterProvider is the meter provider of the process. Its instruments are
// the ones of the server's own provider, which stops when the server does, and
// which hands out instruments that do nothing from then on: the provider is shut
// down right after it is retired, and its readers with it.
type processMeterProvider struct {
	metricembedded.MeterProvider
	*slot[metric.MeterProvider]
}

// Meter returns a meter of the provider that is current, which does nothing while
// none is.
func (p *processMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return p.current.Load().value.Meter(name, opts...)
}

// ForceFlush flushes the provider that is current.
func (p *processMeterProvider) ForceFlush(ctx context.Context) error {
	if flusher, ok := p.current.Load().value.(interface{ ForceFlush(context.Context) error }); ok {
		return flusher.ForceFlush(ctx)
	}
	return nil
}

// publishMeterProvider makes mp what the process-wide meter provider delegates to,
// and returns the function that retires it.
func publishMeterProvider(mp metric.MeterProvider) (retire func()) { return process.meter.publish(mp) }

// processPropagator is the propagator of the process. Once its server is retired
// it does nothing, even in the hands of whoever took it before it was set: the
// SDK's default propagator is a proxy that is bound to the first propagator ever
// set, for good, and so would otherwise go on delegating to it.
type processPropagator struct {
	*slot[propagation.TextMapPropagator]
}

// Inject writes what the current propagator writes.
func (p *processPropagator) Inject(ctx context.Context, carrier propagation.TextMapCarrier) {
	p.current.Load().value.Inject(ctx, carrier)
}

// Extract returns what the current propagator extracts.
func (p *processPropagator) Extract(ctx context.Context, carrier propagation.TextMapCarrier) context.Context {
	return p.current.Load().value.Extract(ctx, carrier)
}

// Fields reports the fields of the current propagator.
func (p *processPropagator) Fields() []string { return p.current.Load().value.Fields() }

// publishPropagator makes pr what the process-wide propagator delegates to, and
// returns the function that retires it.
func publishPropagator(pr propagation.TextMapPropagator) (retire func()) {
	return process.propagator.publish(pr)
}
