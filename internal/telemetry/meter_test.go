package telemetry

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric"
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
