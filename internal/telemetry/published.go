package telemetry

import (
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

// publishTracerProvider makes tp the process-wide tracer provider, and returns
// the function that retires it.
func publishTracerProvider(tp trace.TracerProvider) (retire func()) {
	otel.SetTracerProvider(tp)
	return func() {
		if same(otel.GetTracerProvider(), tp) {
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
			otel.SetMeterProvider(metricnoop.NewMeterProvider())
		}
	}
}

// publishedPropagator is the propagator a server sets. It is a pointer type, which
// can be compared: the composite propagator is a slice.
type publishedPropagator struct{ propagation.TextMapPropagator }

// publishPropagator makes p the process-wide propagator, and returns the function
// that retires it, which leaves a propagator that injects and extracts nothing.
func publishPropagator(p propagation.TextMapPropagator) (retire func()) {
	published := &publishedPropagator{p}
	otel.SetTextMapPropagator(published)
	return func() {
		if same(otel.GetTextMapPropagator(), propagation.TextMapPropagator(published)) {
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
