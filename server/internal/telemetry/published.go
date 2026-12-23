package telemetry

import (
	"context"
	"log/slog"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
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

// globalsMu serializes the publications of the servers of a process: one kind of
// delegate at a time, so that the delegates of one kind are never half published.
// Two servers that start together may interleave their kinds (the tracer provider of
// one, the meter provider of the other); a worker takes what is current when it asks.
// No setter of a global runs while it, or any other lock of netgex, is held.
var globalsMu sync.Mutex

// setDefaultMu serializes the calls of slog.SetDefault of the servers of a process, so
// that the default logger and the output of package log, which it rewires, are those
// of one server, not of two that interleaved. It is held for nothing else, never
// together with globalsMu or any other lock of netgex, and never while anything but
// slog.SetDefault runs. That call waits for the lock of package log, which a log
// handler that writes through package log may hold for good (see docs/telemetry.md):
// a server stuck there blocks only the servers that set the default logger after it,
// never a publication of the providers.
var setDefaultMu sync.Mutex

// slogSetDefault is slog.SetDefault; the tests replace it.
var slogSetDefault = slog.SetDefault

// setDefaultLogger makes logger the default one, one server at a time.
func setDefaultLogger(logger *slog.Logger) {
	setDefaultMu.Lock()
	defer setDefaultMu.Unlock()
	slogSetDefault(logger)
}

// process is what this process publishes. It is a variable for the tests, which
// start from a process that has published nothing.
var process = newProcessGlobals()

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

// install takes a server's part in putting the object of one kind into the
// OpenTelemetry globals, at most once per process, and has publish make the server's
// delegate current at the right moment (see ensureInstalled). It must be called with
// no lock held. The first server to need an object writes it; another that needs it
// waits until it is written, or ctx ends. OpenTelemetry may be stuck in its own
// handler for an error of the application, and that stays between it and the servers
// that wait for it: no lock of netgex is held meanwhile.
func (g *processGlobals) install(ctx context.Context, k kind, publish func() bool) installResult {
	switch k {
	case kindTracer:
		return g.tracer.ensureInstalled(ctx, publish, func() { setTracerProvider(g.tracer) })
	case kindMeter:
		return g.meter.ensureInstalled(ctx, publish, func() { setMeterProvider(g.meter) })
	default:
		return g.propagator.ensureInstalled(ctx, publish, func() { setTextMapPropagator(g.propagator) })
	}
}

// processTracerProvider is the tracer provider of the process.
//
// It embeds the no-op provider of OpenTelemetry, not the marker of the API, so that a
// method that a later version adds to the interface is a method that does nothing,
// not a program that no longer builds against it.
type processTracerProvider struct {
	tracenoop.TracerProvider
	*slot[trace.TracerProvider]
}

// Tracer returns a tracer that records into the provider that is current when a
// span starts, and nothing while none is. It is always the one that follows, also
// while no server is running: a tracer kept from then records once one starts.
func (p *processTracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return &processTracer{provider: p, name: name, scope: traceInstrumentation(opts)}
}

// instrumentation is the scope a caller asked for, applied once when the tracer or
// the meter is made: nothing of the caller's slices, the options or the attributes
// they hold, is read again, so that they may be reused or changed once it is handed
// out. The version and the schema URL are options built once, and shared, as nothing
// changes them: nil when there are none. The attributes are an immutable set, copied
// into a new option on every call, and only then: the SDK sorts the slice it is given
// in place, and one slice shared by the calls of many goroutines would be a data race.
// Only the options of the kind of handle that was made are set.
type instrumentation struct {
	version, schemaURL string
	attributes         attribute.Set
	traceBase          []trace.TracerOption
	meterBase          []metric.MeterOption
}

func traceInstrumentation(opts []trace.TracerOption) instrumentation {
	cfg := trace.NewTracerConfig(opts...)
	i := instrumentation{version: cfg.InstrumentationVersion(), schemaURL: cfg.SchemaURL(), attributes: cfg.InstrumentationAttributes()}
	if i.version != "" {
		i.traceBase = append(i.traceBase, trace.WithInstrumentationVersion(i.version))
	}
	if i.schemaURL != "" {
		i.traceBase = append(i.traceBase, trace.WithSchemaURL(i.schemaURL))
	}
	return i
}

func meterInstrumentation(opts []metric.MeterOption) instrumentation {
	cfg := metric.NewMeterConfig(opts...)
	i := instrumentation{version: cfg.InstrumentationVersion(), schemaURL: cfg.SchemaURL(), attributes: cfg.InstrumentationAttributes()}
	if i.version != "" {
		i.meterBase = append(i.meterBase, metric.WithInstrumentationVersion(i.version))
	}
	if i.schemaURL != "" {
		i.meterBase = append(i.meterBase, metric.WithSchemaURL(i.schemaURL))
	}
	return i
}

// tracerOptions are the options for the SDK's tracer: the shared ones as they are,
// when there are no attributes, and a copy with the attributes added otherwise.
func (i *instrumentation) tracerOptions() []trace.TracerOption {
	if i.attributes.Len() == 0 {
		return i.traceBase
	}
	opts := make([]trace.TracerOption, len(i.traceBase), len(i.traceBase)+1)
	copy(opts, i.traceBase)
	return append(opts, trace.WithInstrumentationAttributes(i.attributes.ToSlice()...))
}

func (i *instrumentation) meterOptions() []metric.MeterOption {
	if i.attributes.Len() == 0 {
		return i.meterBase
	}
	opts := make([]metric.MeterOption, len(i.meterBase), len(i.meterBase)+1)
	copy(opts, i.meterBase)
	return append(opts, metric.WithInstrumentationAttributes(i.attributes.ToSlice()...))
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
// so the ones handed out before a server stopped stop recording with it. It holds
// nothing of any delegate, so that an idle one keeps no provider of a server that
// has stopped alive: it asks the current provider for its tracer on every span, which
// the SDK's providers keep by name.
type processTracer struct {
	tracenoop.Tracer
	provider *processTracerProvider
	name     string
	scope    instrumentation // resolved once, when the tracer is made
}

// Start starts a span with the tracer of the current delegate.
func (t *processTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return t.provider.current.Load().value.Tracer(t.name, t.scope.tracerOptions()...).Start(ctx, name, opts...)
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
//
// It embeds the no-op provider of OpenTelemetry, like the tracer provider.
type processMeterProvider struct {
	metricnoop.MeterProvider
	*slot[metric.MeterProvider]
}

// Meter returns a meter that follows the provider that is current, and creates its
// instruments with it: an instrument stays with the provider that was current when it
// was created, and does nothing once that has stopped. While no server is running the
// meter creates instruments that do nothing, and creates working ones again once a
// server runs, also when it was kept from before.
func (p *processMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return &processMeter{provider: p, name: name, instrumentation: meterInstrumentation(opts)}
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
