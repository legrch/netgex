package telemetry

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
)

// processMeter is a meter of the process-wide provider. It follows the provider that
// is current: it holds none, so that a meter kept while nothing runs keeps no provider
// of a server that has stopped alive, and asks the current one for its meter whenever
// it creates an instrument, which the SDK's providers keep by name.
//
// It embeds the no-op meter of OpenTelemetry, not the marker of the API, so that a
// method a later version adds to the interface does nothing instead of breaking the
// build; the choice is in the CHANGELOG.
type processMeter struct {
	metricnoop.Meter
	provider *processMeterProvider
	name     string
	// resolved once, when the meter is made, from the options of the caller
	instrumentation instrumentation
}

// created says where an observable instrument was created: the delegate that was
// current then, and its meter.
type created struct {
	delegate *delegate[metric.MeterProvider]
	meter    metric.Meter
	scope    scopeKey
	noop     bool
}

// scopeKey is the whole instrumentation scope of a meter: two meters of one name but
// another version, schema URL or attributes are different meters, and their
// instruments cannot be observed by one callback.
type scopeKey struct {
	name, version, schemaURL string
	attributes               attribute.Distinct
}

func (m *processMeter) scope() scopeKey {
	i := m.instrumentation
	return scopeKey{m.name, i.version, i.schemaURL, i.attributes.Equivalent()}
}

// resolve is the meter of the delegate that is current.
func (m *processMeter) resolve() (metric.Meter, created) {
	d := m.provider.current.Load()
	meter := d.value.Meter(m.name, m.instrumentation.meterOptions()...)
	return meter, created{delegate: d, meter: meter, scope: m.scope(), noop: d == m.provider.noop}
}

func (m *processMeter) current() metric.Meter {
	meter, _ := m.resolve()
	return meter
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

// The observable instruments are wrapped, to remember where they were created: a
// callback is registered on the meter that made its instruments, which is not
// necessarily the one that is current when it is registered.

// observable is an observable instrument made by a processMeter.
type observable interface {
	origin() created
	sdk() metric.Observable
}

type (
	int64ObservableCounter struct {
		metric.Int64ObservableCounter
		from created
	}
	int64ObservableUpDownCounter struct {
		metric.Int64ObservableUpDownCounter
		from created
	}
	int64ObservableGauge struct {
		metric.Int64ObservableGauge
		from created
	}
	float64ObservableCounter struct {
		metric.Float64ObservableCounter
		from created
	}
	float64ObservableUpDownCounter struct {
		metric.Float64ObservableUpDownCounter
		from created
	}
	float64ObservableGauge struct {
		metric.Float64ObservableGauge
		from created
	}
)

func (o *int64ObservableCounter) origin() created              { return o.from }
func (o *int64ObservableCounter) sdk() metric.Observable       { return o.Int64ObservableCounter }
func (o *int64ObservableUpDownCounter) origin() created        { return o.from }
func (o *int64ObservableUpDownCounter) sdk() metric.Observable { return o.Int64ObservableUpDownCounter }
func (o *int64ObservableGauge) origin() created                { return o.from }
func (o *int64ObservableGauge) sdk() metric.Observable         { return o.Int64ObservableGauge }
func (o *float64ObservableCounter) origin() created            { return o.from }
func (o *float64ObservableCounter) sdk() metric.Observable     { return o.Float64ObservableCounter }
func (o *float64ObservableUpDownCounter) origin() created      { return o.from }
func (o *float64ObservableUpDownCounter) sdk() metric.Observable {
	return o.Float64ObservableUpDownCounter
}
func (o *float64ObservableGauge) origin() created        { return o.from }
func (o *float64ObservableGauge) sdk() metric.Observable { return o.Float64ObservableGauge }

func (m *processMeter) Int64ObservableCounter(
	name string, o ...metric.Int64ObservableCounterOption,
) (metric.Int64ObservableCounter, error) {
	meter, from := m.resolve()
	inst, err := meter.Int64ObservableCounter(name, o...)
	if inst == nil {
		return nil, err
	}
	// An instrument that comes with an error, the SDK makes one for a name it does
	// not accept, is still wrapped: a callback of this meter accepts it
	return &int64ObservableCounter{inst, from}, err
}

func (m *processMeter) Int64ObservableUpDownCounter(
	name string, o ...metric.Int64ObservableUpDownCounterOption,
) (metric.Int64ObservableUpDownCounter, error) {
	meter, from := m.resolve()
	inst, err := meter.Int64ObservableUpDownCounter(name, o...)
	if inst == nil {
		return nil, err
	}
	// An instrument that comes with an error, the SDK makes one for a name it does
	// not accept, is still wrapped: a callback of this meter accepts it
	return &int64ObservableUpDownCounter{inst, from}, err
}

func (m *processMeter) Int64ObservableGauge(
	name string, o ...metric.Int64ObservableGaugeOption,
) (metric.Int64ObservableGauge, error) {
	meter, from := m.resolve()
	inst, err := meter.Int64ObservableGauge(name, o...)
	if inst == nil {
		return nil, err
	}
	// An instrument that comes with an error, the SDK makes one for a name it does
	// not accept, is still wrapped: a callback of this meter accepts it
	return &int64ObservableGauge{inst, from}, err
}

func (m *processMeter) Float64ObservableCounter(
	name string, o ...metric.Float64ObservableCounterOption,
) (metric.Float64ObservableCounter, error) {
	meter, from := m.resolve()
	inst, err := meter.Float64ObservableCounter(name, o...)
	if inst == nil {
		return nil, err
	}
	// An instrument that comes with an error, the SDK makes one for a name it does
	// not accept, is still wrapped: a callback of this meter accepts it
	return &float64ObservableCounter{inst, from}, err
}

func (m *processMeter) Float64ObservableUpDownCounter(
	name string, o ...metric.Float64ObservableUpDownCounterOption,
) (metric.Float64ObservableUpDownCounter, error) {
	meter, from := m.resolve()
	inst, err := meter.Float64ObservableUpDownCounter(name, o...)
	if inst == nil {
		return nil, err
	}
	// An instrument that comes with an error, the SDK makes one for a name it does
	// not accept, is still wrapped: a callback of this meter accepts it
	return &float64ObservableUpDownCounter{inst, from}, err
}

func (m *processMeter) Float64ObservableGauge(
	name string, o ...metric.Float64ObservableGaugeOption,
) (metric.Float64ObservableGauge, error) {
	meter, from := m.resolve()
	inst, err := meter.Float64ObservableGauge(name, o...)
	if inst == nil {
		return nil, err
	}
	// An instrument that comes with an error, the SDK makes one for a name it does
	// not accept, is still wrapped: a callback of this meter accepts it
	return &float64ObservableGauge{inst, from}, err
}

// Errors of RegisterCallback. The registration returned with them does nothing, and
// can be used as any other.
var (
	// errForeignInstrument is returned for an instrument that this package did not make,
	// or that another meter made.
	errForeignInstrument = errors.New("netgex: the callback has an observable instrument of another meter")
	// errMixedDelegates is returned for instruments made while different servers
	// published, or by meters of different instrumentation scopes.
	errMixedDelegates = errors.New(
		"netgex: the instruments of the callback were made while different servers published, " +
			"or by meters of different scopes (name, version, schema URL or attributes), " +
			"and one callback cannot observe both")
	// errNoDelegate is returned for instruments made while no server published.
	errNoDelegate = errors.New("netgex: the instruments of the callback were made while no server published, and observe nothing")
)

// RegisterCallback registers f on the meter that made its instruments: the one of the
// server that published when they were created, which is not necessarily the current
// one. Instruments made by different servers, or while no server published, cannot be
// observed by one callback: that is an error, and the registration is one that does
// nothing.
func (m *processMeter) RegisterCallback(f metric.Callback, instruments ...metric.Observable) (metric.Registration, error) {
	var first *created
	inner := make([]metric.Observable, 0, len(instruments))
	for _, instrument := range instruments {
		o, ok := instrument.(observable)
		if !ok {
			return metricnoop.Registration{}, errForeignInstrument
		}
		from := o.origin()
		if from.noop {
			return metricnoop.Registration{}, errNoDelegate
		}
		if first == nil {
			if from.scope != m.scope() {
				return metricnoop.Registration{}, errForeignInstrument // made by another meter
			}
			first = &from
		} else if from.delegate != first.delegate || from.scope != first.scope {
			return metricnoop.Registration{}, errMixedDelegates
		}
		inner = append(inner, o.sdk())
	}
	if first == nil {
		return m.current().RegisterCallback(f)
	}
	return first.meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		return f(ctx, unwrappingObserver{observer: observer})
	}, inner...)
}

// unwrappingObserver gives the callback an observer that takes the instruments the
// callback has, which are the wrapped ones, and hands the SDK's own to the SDK.
type unwrappingObserver struct {
	metricnoop.Observer
	observer metric.Observer
}

func (u unwrappingObserver) ObserveFloat64(instrument metric.Float64Observable, value float64, opts ...metric.ObserveOption) {
	if o, ok := instrument.(observable); ok {
		if inner, ok := o.sdk().(metric.Float64Observable); ok {
			instrument = inner
		}
	}
	u.observer.ObserveFloat64(instrument, value, opts...)
}

func (u unwrappingObserver) ObserveInt64(instrument metric.Int64Observable, value int64, opts ...metric.ObserveOption) {
	if o, ok := instrument.(observable); ok {
		if inner, ok := o.sdk().(metric.Int64Observable); ok {
			instrument = inner
		}
	}
	u.observer.ObserveInt64(instrument, value, opts...)
}
