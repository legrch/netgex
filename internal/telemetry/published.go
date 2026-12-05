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
// start does not take the providers of another that runs. The chain of delegates holds
// the ones that run, and the no-op one at its end: a retired delegate is unlinked from
// it, so that its providers can be collected.
type delegate[T any] struct {
	value T
	prev  *delegate[T] // guarded by delegatesMu
}

// installation is the writing of a process-wide object into the OpenTelemetry
// globals: whoever claims it writes, whoever finds it claimed waits for done.
type installation struct {
	claimed atomic.Bool
	done    chan struct{}
}

func newInstallation() *installation { return &installation{done: make(chan struct{})} }

// slot is where a process-wide object keeps what it delegates to.
type slot[T any] struct {
	current atomic.Pointer[delegate[T]]
	noop    *delegate[T]
	install atomic.Pointer[installation]
}

func newSlot[T any](noop T) *slot[T] {
	s := &slot[T]{noop: &delegate[T]{value: noop}}
	s.current.Store(s.noop)
	s.install.Store(newInstallation())
	return s
}

// publish makes value what the slot delegates to, and returns the function that
// retires it.
func (s *slot[T]) publish(value T) (retire func()) {
	delegatesMu.Lock()
	defer delegatesMu.Unlock()
	mine := &delegate[T]{value: value, prev: s.current.Load()}
	s.current.Store(mine)
	return func() {
		delegatesMu.Lock()
		defer delegatesMu.Unlock()
		if s.current.Load() == mine {
			s.current.Store(mine.prev)
		} else {
			// Another server published after this one: it is unlinked from the
			// chain below that one, which is left as it is
			for n := s.current.Load(); n != nil; n = n.prev {
				if n.prev == mine {
					n.prev = mine.prev
					break
				}
			}
		}
		mine.prev = nil
	}
}

// ensureInstalled writes the object into the OpenTelemetry globals with set, once per
// process: the first caller writes, outside every lock of netgex, and any other waits
// until it has, or until ctx ends, in which case it reports false. A set that does not
// return, by a panic of the error handler of the application, say, leaves the object
// to be installed again by the next caller.
func (s *slot[T]) ensureInstalled(ctx context.Context, set func()) bool {
	for {
		inst := s.install.Load()
		if inst.claimed.CompareAndSwap(false, true) {
			s.write(inst, set)
			return true
		}
		select {
		case <-inst.done:
		case <-ctx.Done():
			return false
		}
		if s.install.Load() == inst {
			return true
		}
	}
}

func (s *slot[T]) write(inst *installation, set func()) {
	returned := false
	defer func() {
		if !returned {
			s.install.CompareAndSwap(inst, newInstallation())
		}
		close(inst.done)
	}()
	set()
	returned = true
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

// The setters of the OpenTelemetry globals, which the tests replace to hold or fail
// an installation.
var (
	setTracerProvider    = otel.SetTracerProvider
	setMeterProvider     = otel.SetMeterProvider
	setTextMapPropagator = otel.SetTextMapPropagator
)

// kind names a process-wide object.
type kind uint8

const (
	kindTracer kind = 1 << iota
	kindMeter
	kindPropagator
)

// install puts the objects of kinds, which a server has published, into the
// OpenTelemetry globals, each at most once per process. It must be called with no
// lock held. The first server to need one writes it; another that needs it waits
// until it is written, or ctx ends, and then reports false: a server whose workers
// start must find the globals as they are going to stay. OpenTelemetry may be stuck
// in its own handler for an error of the application, and that stays between it and
// the servers that wait for it: no lock of netgex is held meanwhile.
func (g *processGlobals) install(ctx context.Context, kinds kind) bool {
	if kinds&kindTracer != 0 && !g.tracer.ensureInstalled(ctx, func() { setTracerProvider(g.tracer) }) {
		return false
	}
	if kinds&kindMeter != 0 && !g.meter.ensureInstalled(ctx, func() { setMeterProvider(g.meter) }) {
		return false
	}
	if kinds&kindPropagator != 0 && !g.propagator.ensureInstalled(ctx, func() { setTextMapPropagator(g.propagator) }) {
		return false
	}
	return true
}

// processTracerProvider is the tracer provider of the process.
type processTracerProvider struct {
	traceembedded.TracerProvider
	*slot[trace.TracerProvider]
}

// Tracer returns a tracer that records into the provider that is current when a
// span starts, and nothing while none is. It is always the one that follows, also
// while no server is running: a tracer kept from then records once one starts.
func (p *processTracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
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

// Meter returns a meter that follows the provider that is current, and creates its
// instruments with it: an instrument stays with the provider that was current when it
// was created, and does nothing once that has stopped. While no server is running the
// meter creates instruments that do nothing, and creates working ones again once a
// server runs, also when it was kept from before.
func (p *processMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return &processMeter{provider: p, name: name, opts: opts}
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

// processMeter is a meter of the process-wide provider.
type processMeter struct {
	metricembedded.Meter
	provider *processMeterProvider
	name     string
	opts     []metric.MeterOption
	cache    atomic.Pointer[followedMeter]
}

// followedMeter is the meter of one delegate.
type followedMeter struct {
	delegate *delegate[metric.MeterProvider]
	meter    metric.Meter
}

// current is the meter of the delegate that is current.
func (m *processMeter) current() metric.Meter {
	d := m.provider.current.Load()
	cached := m.cache.Load()
	if cached == nil || cached.delegate != d {
		cached = &followedMeter{d, d.value.Meter(m.name, m.opts...)}
		m.cache.Store(cached)
	}
	return cached.meter
}

func (m *processMeter) Int64Counter(name string, o ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	return m.current().Int64Counter(name, o...)
}

func (m *processMeter) Int64UpDownCounter(name string, o ...metric.Int64UpDownCounterOption) (metric.Int64UpDownCounter, error) {
	return m.current().Int64UpDownCounter(name, o...)
}

func (m *processMeter) Int64Histogram(name string, o ...metric.Int64HistogramOption) (metric.Int64Histogram, error) {
	return m.current().Int64Histogram(name, o...)
}

func (m *processMeter) Int64Gauge(name string, o ...metric.Int64GaugeOption) (metric.Int64Gauge, error) {
	return m.current().Int64Gauge(name, o...)
}

func (m *processMeter) Int64ObservableCounter(
	name string, o ...metric.Int64ObservableCounterOption,
) (metric.Int64ObservableCounter, error) {
	return m.current().Int64ObservableCounter(name, o...)
}

func (m *processMeter) Int64ObservableUpDownCounter(
	name string, o ...metric.Int64ObservableUpDownCounterOption,
) (metric.Int64ObservableUpDownCounter, error) {
	return m.current().Int64ObservableUpDownCounter(name, o...)
}

func (m *processMeter) Int64ObservableGauge(name string, o ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	return m.current().Int64ObservableGauge(name, o...)
}

func (m *processMeter) Float64Counter(name string, o ...metric.Float64CounterOption) (metric.Float64Counter, error) {
	return m.current().Float64Counter(name, o...)
}

func (m *processMeter) Float64UpDownCounter(name string, o ...metric.Float64UpDownCounterOption) (metric.Float64UpDownCounter, error) {
	return m.current().Float64UpDownCounter(name, o...)
}

func (m *processMeter) Float64Histogram(name string, o ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	return m.current().Float64Histogram(name, o...)
}

func (m *processMeter) Float64Gauge(name string, o ...metric.Float64GaugeOption) (metric.Float64Gauge, error) {
	return m.current().Float64Gauge(name, o...)
}

func (m *processMeter) Float64ObservableCounter(
	name string, o ...metric.Float64ObservableCounterOption,
) (metric.Float64ObservableCounter, error) {
	return m.current().Float64ObservableCounter(name, o...)
}

func (m *processMeter) Float64ObservableUpDownCounter(
	name string, o ...metric.Float64ObservableUpDownCounterOption,
) (metric.Float64ObservableUpDownCounter, error) {
	return m.current().Float64ObservableUpDownCounter(name, o...)
}

func (m *processMeter) Float64ObservableGauge(
	name string, o ...metric.Float64ObservableGaugeOption,
) (metric.Float64ObservableGauge, error) {
	return m.current().Float64ObservableGauge(name, o...)
}

func (m *processMeter) RegisterCallback(f metric.Callback, instruments ...metric.Observable) (metric.Registration, error) {
	return m.current().RegisterCallback(f, instruments...)
}
