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

// A server makes its providers the process-wide ones when it has started, by
// installing providers of its own that delegate to them, and when it stops it
// retires those: they hand out providers that do nothing from then on. It writes
// no global when it stops. OpenTelemetry has no compare-and-swap for its globals,
// so a write on the way out, even one that first looks at what is there, can
// overwrite a provider the application installed in the meantime; and what is not
// written cannot be overwritten. What the application, or another server, set
// after this server published stays as it is.
//
// The SDK binds its default providers, the proxies that spans and instruments
// taken before anything was set go through, to the first provider ever set, once
// and for good. That is one of these providers: after its server has stopped,
// whatever is bound to it records nothing, and the default providers are never
// pointed at one that has been stopped.

// globalsMu serializes the publications of the servers of a process, so that two
// servers that start together do not interleave their providers and their
// propagators. Retiring writes nothing, and needs no lock.
var globalsMu sync.Mutex

// retirement is the flag of a published provider.
type retirement struct{ atomic.Bool }

// retirableTracerProvider is the tracer provider a server sets: it delegates to the
// server's own, until it is retired.
type retirableTracerProvider struct {
	traceembedded.TracerProvider
	delegate trace.TracerProvider
	retired  *retirement
}

// Tracer returns a tracer that records nothing once the provider is retired.
func (p *retirableTracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	if p.retired.Load() {
		return tracenoop.NewTracerProvider().Tracer(name, opts...)
	}
	return &retirableTracer{delegate: p.delegate.Tracer(name, opts...), retired: p.retired, name: name, opts: opts}
}

// retirableTracer is a tracer of a retirable provider: the ones already handed out
// stop recording when it is retired, and do not reach the provider that stops.
type retirableTracer struct {
	traceembedded.Tracer
	delegate trace.Tracer
	retired  *retirement
	name     string
	opts     []trace.TracerOption
}

// Start starts a span that records nothing once the provider is retired.
func (t *retirableTracer) Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if t.retired.Load() {
		return tracenoop.NewTracerProvider().Tracer(t.name, t.opts...).Start(ctx, name, opts...)
	}
	return t.delegate.Start(ctx, name, opts...)
}

// ForceFlush flushes the provider it delegates to, while it is not retired: what
// the SDK's providers offer, and a caller that has the provider of the process asks
// for, is not lost behind the provider of the server.
func (p *retirableTracerProvider) ForceFlush(ctx context.Context) error {
	if p.retired.Load() {
		return nil
	}
	if flusher, ok := p.delegate.(interface{ ForceFlush(context.Context) error }); ok {
		return flusher.ForceFlush(ctx)
	}
	return nil
}

// publishTracerProvider makes a provider that delegates to tp the process-wide
// tracer provider, and returns the function that retires it.
func publishTracerProvider(tp trace.TracerProvider) (retire func()) {
	retired := new(retirement)
	otel.SetTracerProvider(&retirableTracerProvider{delegate: tp, retired: retired})
	return func() { retired.Store(true) }
}

// retirableMeterProvider is the meter provider a server sets. Its instruments are
// the ones of the server's own provider, which stops when the server does, and
// which hands out instruments that do nothing from then on: the provider is shut
// down right after it is retired, and its readers with it.
type retirableMeterProvider struct {
	metricembedded.MeterProvider
	delegate metric.MeterProvider
	retired  *retirement
}

// Meter returns a meter that does nothing once the provider is retired.
func (p *retirableMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	if p.retired.Load() {
		return metricnoop.NewMeterProvider().Meter(name, opts...)
	}
	return p.delegate.Meter(name, opts...)
}

// ForceFlush flushes the provider it delegates to, while it is not retired.
func (p *retirableMeterProvider) ForceFlush(ctx context.Context) error {
	if p.retired.Load() {
		return nil
	}
	if flusher, ok := p.delegate.(interface{ ForceFlush(context.Context) error }); ok {
		return flusher.ForceFlush(ctx)
	}
	return nil
}

// publishMeterProvider makes a provider that delegates to mp the process-wide
// meter provider, and returns the function that retires it.
func publishMeterProvider(mp metric.MeterProvider) (retire func()) {
	retired := new(retirement)
	otel.SetMeterProvider(&retirableMeterProvider{delegate: mp, retired: retired})
	return func() { retired.Store(true) }
}

// publishedPropagator is the propagator a server sets. Once it is retired it does
// nothing, even in the hands of whoever took it before it was set: the SDK's
// default propagator is a proxy that is bound to the first propagator ever set,
// for good, and so keeps delegating to it after the server is gone.
type publishedPropagator struct {
	inner   propagation.TextMapPropagator
	retired atomic.Bool
}

// Inject writes nothing once the propagator is retired.
func (p *publishedPropagator) Inject(ctx context.Context, carrier propagation.TextMapCarrier) {
	if p.retired.Load() {
		return
	}
	p.inner.Inject(ctx, carrier)
}

// Extract returns ctx as it is once the propagator is retired.
func (p *publishedPropagator) Extract(ctx context.Context, carrier propagation.TextMapCarrier) context.Context {
	if p.retired.Load() {
		return ctx
	}
	return p.inner.Extract(ctx, carrier)
}

// Fields reports no field once the propagator is retired.
func (p *publishedPropagator) Fields() []string {
	if p.retired.Load() {
		return nil
	}
	return p.inner.Fields()
}

// publishPropagator makes p the process-wide propagator, and returns the function
// that retires it.
func publishPropagator(p propagation.TextMapPropagator) (retire func()) {
	published := &publishedPropagator{inner: p}
	otel.SetTextMapPropagator(published)
	return func() { published.retired.Store(true) }
}
