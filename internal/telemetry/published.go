package telemetry

import (
	"context"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// A server makes its providers the process-wide ones when it has started, and
// when it stops it retires them: each global that is still the one it set is
// replaced by a provider that does nothing. It does not put back what was there
// before. The SDK binds its default providers to the first provider ever set, once
// and for good, so the default proxies, if they were set again, would go on
// delegating to a provider that has been stopped; and what a later server or the
// application has set since is not this server's to take back. A global that is no
// longer the one this server set is left alone, whoever owns it now.
//
// Whatever the order two servers of one process stop in, the globals end as
// providers that record nothing, or as the application's own, never as a provider
// that has been stopped.

// globalsMu serializes every change a server makes to the process-wide state,
// publishing and retiring alike, across all the servers of the process. A retire
// is a compare and a replace: without one lock for the whole process, a server that
// stops could replace, with a provider that does nothing, the provider another
// server published between its compare and its replace. A per-server lock cannot
// help, the servers do not share one. Publishing and retiring run with it held.
var globalsMu sync.Mutex

// betweenCheckAndReplace runs in a retire after it found its global to be its own
// and before it replaces it, the window globalsMu closes. It is a test seam.
var betweenCheckAndReplace = func() {}

// publishTracerProvider makes tp the process-wide tracer provider, and returns
// the function that retires it.
func publishTracerProvider(tp trace.TracerProvider) (retire func()) {
	otel.SetTracerProvider(tp)
	return func() {
		if same(otel.GetTracerProvider(), tp) {
			betweenCheckAndReplace()
			otel.SetTracerProvider(tracenoop.NewTracerProvider())
		}
	}
}

// publishMeterProvider makes mp the process-wide meter provider, and returns
// the function that retires it.
func publishMeterProvider(mp metric.MeterProvider) (retire func()) {
	otel.SetMeterProvider(mp)
	return func() {
		if same(otel.GetMeterProvider(), mp) {
			betweenCheckAndReplace()
			otel.SetMeterProvider(metricnoop.NewMeterProvider())
		}
	}
}

// publishedPropagator is the propagator a server sets. It is a pointer type, which
// can be compared: the composite propagator is a slice. Once it is retired it does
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
// that retires it: it injects and extracts nothing from then on, and if it is
// still the global one it is replaced by a propagator that does nothing.
func publishPropagator(p propagation.TextMapPropagator) (retire func()) {
	published := &publishedPropagator{inner: p}
	otel.SetTextMapPropagator(published)
	return func() {
		// Whoever holds it, even if it is no longer the global one
		published.retired.Store(true)
		if same(otel.GetTextMapPropagator(), propagation.TextMapPropagator(published)) {
			betweenCheckAndReplace()
			otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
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
