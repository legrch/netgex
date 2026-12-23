package telemetry

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// publishedReader publishes a server with a meter provider that can be read.
func publishedReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	setGlobals(t)
	reader := sdkmetric.NewManualReader()
	s := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	s.Publish(context.Background())
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	return reader
}

// collected returns the data of every instrument by its name.
func collected(t *testing.T, reader sdkmetric.Reader) map[string]metricdata.Aggregation {
	t.Helper()
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &data))
	byName := map[string]metricdata.Aggregation{}
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			byName[m.Name] = m.Data
		}
	}
	return byName
}

// sumOf is the value of a sum of one point, with whether it only goes up.
func sumOf[N int64 | float64](t *testing.T, data metricdata.Aggregation) (value N, monotonic bool) {
	t.Helper()
	sum, ok := data.(metricdata.Sum[N])
	require.True(t, ok, "%T is not a sum", data)
	require.Len(t, sum.DataPoints, 1)
	return sum.DataPoints[0].Value, sum.IsMonotonic
}

func gaugeValue[N int64 | float64](t *testing.T, data metricdata.Aggregation) N {
	t.Helper()
	gauge, ok := data.(metricdata.Gauge[N])
	require.True(t, ok, "%T is not a gauge", data)
	require.Len(t, gauge.DataPoints, 1)
	return gauge.DataPoints[0].Value
}

func histogramSum[N int64 | float64](t *testing.T, data metricdata.Aggregation) N {
	t.Helper()
	histogram, ok := data.(metricdata.Histogram[N])
	require.True(t, ok, "%T is not a histogram", data)
	require.Len(t, histogram.DataPoints, 1)
	return histogram.DataPoints[0].Sum
}

func made[T any](t *testing.T) func(T, error) T {
	return func(instrument T, err error) T {
		t.Helper()
		require.NoError(t, err)
		return instrument
	}
}

// Every synchronous instrument of the process-wide meter is of its own kind in the
// provider of the server that publishes.
func TestProcessMeter_SynchronousInstrumentsRecordIntoThePublishedProvider(t *testing.T) {
	reader := publishedReader(t)
	meter := process.meter.Meter("app")
	ctx := context.Background()

	made[metric.Int64Counter](t)(meter.Int64Counter("ic")).Add(ctx, 1)
	made[metric.Int64UpDownCounter](t)(meter.Int64UpDownCounter("iu")).Add(ctx, -2)
	made[metric.Int64Histogram](t)(meter.Int64Histogram("ih")).Record(ctx, 3)
	made[metric.Int64Gauge](t)(meter.Int64Gauge("ig")).Record(ctx, 4)
	made[metric.Float64Counter](t)(meter.Float64Counter("fc")).Add(ctx, 1.5)
	made[metric.Float64UpDownCounter](t)(meter.Float64UpDownCounter("fu")).Add(ctx, -2.5)
	made[metric.Float64Histogram](t)(meter.Float64Histogram("fh")).Record(ctx, 3.5)
	made[metric.Float64Gauge](t)(meter.Float64Gauge("fg")).Record(ctx, 4.5)

	got := collected(t, reader)
	ic, up := sumOf[int64](t, got["ic"])
	assert.Equal(t, int64(1), ic)
	assert.True(t, up)
	iu, up := sumOf[int64](t, got["iu"])
	assert.Equal(t, int64(-2), iu)
	assert.False(t, up)
	assert.Equal(t, int64(3), histogramSum[int64](t, got["ih"]))
	assert.Equal(t, int64(4), gaugeValue[int64](t, got["ig"]))
	fc, up := sumOf[float64](t, got["fc"])
	assert.InDelta(t, 1.5, fc, 0)
	assert.True(t, up)
	fu, up := sumOf[float64](t, got["fu"])
	assert.InDelta(t, -2.5, fu, 0)
	assert.False(t, up)
	assert.InDelta(t, 3.5, histogramSum[float64](t, got["fh"]), 0)
	assert.InDelta(t, 4.5, gaugeValue[float64](t, got["fg"]), 0)
}

// The callback observes the instruments it was given, the wrapped ones, and their
// values reach the provider.
func TestProcessMeter_CallbackValuesOfEveryObservableKind(t *testing.T) {
	reader := publishedReader(t)
	meter := process.meter.Meter("app")

	ic := made[metric.Int64ObservableCounter](t)(meter.Int64ObservableCounter("ic"))
	iu := made[metric.Int64ObservableUpDownCounter](t)(meter.Int64ObservableUpDownCounter("iu"))
	ig := made[metric.Int64ObservableGauge](t)(meter.Int64ObservableGauge("ig"))
	fc := made[metric.Float64ObservableCounter](t)(meter.Float64ObservableCounter("fc"))
	fu := made[metric.Float64ObservableUpDownCounter](t)(meter.Float64ObservableUpDownCounter("fu"))
	fg := made[metric.Float64ObservableGauge](t)(meter.Float64ObservableGauge("fg"))
	registration, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(ic, 1)
		o.ObserveInt64(iu, -2)
		o.ObserveInt64(ig, 3)
		o.ObserveFloat64(fc, 1.5)
		o.ObserveFloat64(fu, -2.5)
		o.ObserveFloat64(fg, 3.5)
		return nil
	}, ic, iu, ig, fc, fu, fg)
	require.NoError(t, err)

	got := collected(t, reader)
	icValue, up := sumOf[int64](t, got["ic"])
	assert.Equal(t, int64(1), icValue)
	assert.True(t, up)
	iuValue, up := sumOf[int64](t, got["iu"])
	assert.Equal(t, int64(-2), iuValue)
	assert.False(t, up)
	assert.Equal(t, int64(3), gaugeValue[int64](t, got["ig"]))
	fcValue, up := sumOf[float64](t, got["fc"])
	assert.InDelta(t, 1.5, fcValue, 0)
	assert.True(t, up)
	fuValue, up := sumOf[float64](t, got["fu"])
	assert.InDelta(t, -2.5, fuValue, 0)
	assert.False(t, up)
	assert.InDelta(t, 3.5, gaugeValue[float64](t, got["fg"]), 0)

	require.NoError(t, registration.Unregister())
	assert.Empty(t, collected(t, reader), "an unregistered callback still observes")
}

// While no server publishes, instruments are usable and do nothing, and a callback
// over them is refused with a registration that can be used as any other.
func TestProcessMeter_WithoutAPublishedServer(t *testing.T) {
	setGlobals(t)
	meter := process.meter.Meter("app")

	counter, err := meter.Int64Counter("requests")
	require.NoError(t, err)
	counter.Add(context.Background(), 1)

	gauge, err := meter.Int64ObservableGauge("depth")
	require.NoError(t, err)
	registration, err := meter.RegisterCallback(func(context.Context, metric.Observer) error { return nil }, gauge)
	require.ErrorIs(t, err, errNoDelegate)
	require.NoError(t, registration.Unregister())
}

// An instrument of another meter, one of the SDK's own included, cannot be observed.
func TestProcessMeter_CallbackRefusesAForeignInstrument(t *testing.T) {
	publishedReader(t)
	other := sdkmetric.NewMeterProvider()
	t.Cleanup(func() { _ = other.Shutdown(context.Background()) })
	foreign, err := other.Meter("app").Int64ObservableGauge("depth")
	require.NoError(t, err)

	registration, err := process.meter.Meter("app").RegisterCallback(
		func(context.Context, metric.Observer) error { return nil }, foreign)

	require.ErrorIs(t, err, errForeignInstrument)
	require.NoError(t, registration.Unregister())
}

func observeAs(meter metric.Meter, gauge metric.Int64ObservableGauge, value int64) (metric.Registration, error) {
	return meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(gauge, value)
		return nil
	}, gauge)
}

// An observable instrument belongs to the meter of the server that was current when
// it was created: a callback registered after another server published is registered
// there, and reports.
func TestProcessMeter_CallbackIsRegisteredOnTheMeterThatMadeTheInstrument(t *testing.T) {
	setGlobals(t)
	readerA, readerB := sdkmetric.NewManualReader(), sdkmetric.NewManualReader()
	a := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerA)))
	b := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(readerB)))
	a.Publish(context.Background())

	meter := otel.GetMeterProvider().Meter("observed")
	gauge, err := meter.Int64ObservableGauge("observed_gauge")
	require.NoError(t, err)
	b.Publish(context.Background()) // before the callback is registered

	reg, err := observeAs(meter, gauge, 7)
	require.NoError(t, err)
	value, ok := gaugeOf(t, readerA, "observed_gauge")
	assert.True(t, ok, "the callback was not registered on the meter that made the instrument")
	assert.EqualValues(t, 7, value)
	_, ok = gaugeOf(t, readerB, "observed_gauge")
	assert.False(t, ok, "the callback was registered on the meter of another server")
	require.NoError(t, reg.Unregister())

	require.NoError(t, b.Shutdown(context.Background()))
	require.NoError(t, a.Shutdown(context.Background()))
}

// One callback cannot observe the instruments of different servers, or of none: it is
// an error, and the registration returned with it can be used.
func TestProcessMeter_CallbackOverInstrumentsOfDifferentDelegatesIsAnError(t *testing.T) {
	setGlobals(t)
	a := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	b := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	meter := process.meter.Meter("mixed")

	idle, err := meter.Int64ObservableGauge("made_while_nothing_ran")
	require.NoError(t, err)
	a.Publish(context.Background())
	gaugeA, err := meter.Int64ObservableGauge("made_under_a")
	require.NoError(t, err)
	b.Publish(context.Background())
	gaugeB, err := meter.Int64ObservableGauge("made_under_b")
	require.NoError(t, err)

	callback := func(context.Context, metric.Observer) error { return nil }
	for name, instruments := range map[string][]metric.Observable{
		"mixed":       {gaugeA, gaugeB},
		"no delegate": {idle},
		"foreign":     {metricnoop.Int64ObservableGauge{}},
	} {
		reg, err := meter.RegisterCallback(callback, instruments...)
		require.Error(t, err, name)
		require.NotNil(t, reg, "%s: a nil registration is returned with the error", name)
		require.NoError(t, reg.Unregister(), name)
	}

	reg, err := meter.RegisterCallback(callback, gaugeA)
	require.NoError(t, err)
	require.NoError(t, reg.Unregister())
	require.NoError(t, b.Shutdown(context.Background()))
	require.NoError(t, a.Shutdown(context.Background()))
}

// One callback cannot observe instruments of meters that differ in more than the name:
// the version, the schema URL and the attributes are part of the scope. It is
// rejected before anything is registered.
func TestProcessMeter_CallbackOverInstrumentsOfDifferentScopesIsRejected(t *testing.T) {
	setGlobals(t)
	reader := sdkmetric.NewManualReader()
	s := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	s.Publish(context.Background())
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	v1 := process.meter.Meter("scoped", metric.WithInstrumentationVersion("1"))
	for name, other := range map[string]metric.Meter{
		"version":    process.meter.Meter("scoped", metric.WithInstrumentationVersion("2")),
		"schema URL": process.meter.Meter("scoped", metric.WithInstrumentationVersion("1"), metric.WithSchemaURL("https://example.test/1")),
		"attributes": process.meter.Meter("scoped", metric.WithInstrumentationVersion("1"),
			metric.WithInstrumentationAttributes(attribute.String("k", "v"))),
	} {
		gauge1, err := v1.Int64ObservableGauge("gauge_" + strings.ReplaceAll(name, " ", "_") + "_1")
		require.NoError(t, err)
		gauge2, err := other.Int64ObservableGauge("gauge_" + strings.ReplaceAll(name, " ", "_") + "_2")
		require.NoError(t, err)

		var called atomic.Int32
		reg, err := v1.RegisterCallback(func(_ context.Context, o metric.Observer) error {
			called.Add(1)
			o.ObserveInt64(gauge1, 1)
			o.ObserveInt64(gauge2, 1)
			return nil
		}, gauge1, gauge2)
		require.Error(t, err, name)
		require.NotNil(t, reg, name)

		// The SDK registers what it accepts of a callback and reports the rest: a
		// callback that was rejected must be one it was never given
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(context.Background(), &rm))
		assert.Zero(t, called.Load(), "%s: a callback that was rejected is installed", name)
		require.NoError(t, reg.Unregister(), name)
	}

	// An instrument that another meter made is not observed by this one, whatever
	// the scope of the rest
	elsewhere, err := process.meter.Meter("elsewhere").Int64ObservableGauge("gauge_elsewhere")
	require.NoError(t, err)
	var elsewhereCalled atomic.Int32
	reg, err := v1.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		elsewhereCalled.Add(1)
		o.ObserveInt64(elsewhere, 1)
		return nil
	}, elsewhere)
	require.Error(t, err, "an instrument of another meter was accepted")
	require.NoError(t, reader.Collect(context.Background(), new(metricdata.ResourceMetrics)))
	assert.Zero(t, elsewhereCalled.Load(), "a callback over the instrument of another meter is installed")
	require.NoError(t, reg.Unregister())

	// The same scope, listed twice over, is one scope
	same, err := process.meter.Meter("scoped", metric.WithInstrumentationVersion("1")).Int64ObservableGauge("gauge_same")
	require.NoError(t, err)
	var called atomic.Int32
	reg, err = v1.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		called.Add(1)
		o.ObserveInt64(same, 1)
		return nil
	}, same)
	require.NoError(t, err)
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	assert.EqualValues(t, 1, called.Load())
	require.NoError(t, reg.Unregister())
}

// An observable instrument the SDK returns with an error, as it does for a name it does
// not accept, is a working one: it is wrapped like any other, and a callback of the
// meter that made it is registered.
func TestProcessMeter_ObservableThatComesWithAnErrorStillRegistersACallback(t *testing.T) {
	setGlobals(t)
	s := publisher(tracenoop.NewTracerProvider(), sdkmetric.NewMeterProvider())
	s.Publish(context.Background())
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	meter := process.meter.Meter("invalid_names")

	i64c, err1 := meter.Int64ObservableCounter("_")
	i64u, err2 := meter.Int64ObservableUpDownCounter("_")
	i64g, err3 := meter.Int64ObservableGauge("_")
	f64c, err4 := meter.Float64ObservableCounter("_")
	f64u, err5 := meter.Float64ObservableUpDownCounter("_")
	f64g, err6 := meter.Float64ObservableGauge("_")
	for _, err := range []error{err1, err2, err3, err4, err5, err6} {
		require.Error(t, err, "the SDK accepted a name it should not; this test needs one it rejects")
	}
	callback := func(context.Context, metric.Observer) error { return nil }
	for name, instrument := range map[string]metric.Observable{
		"int64 counter": i64c, "int64 up-down counter": i64u, "int64 gauge": i64g,
		"float64 counter": f64c, "float64 up-down counter": f64u, "float64 gauge": f64g,
	} {
		require.NotNil(t, instrument, name)
		reg, err := meter.RegisterCallback(callback, instrument)
		require.NoError(t, err, "%s: the callback of the meter that made the instrument was refused", name)
		require.NoError(t, reg.Unregister(), name)
	}
}
