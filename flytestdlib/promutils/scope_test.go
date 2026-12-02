package promutils

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"k8s.io/apimachinery/pkg/util/rand"
)

func TestDurationToString(t *testing.T) {
	assert.Equal(t, "m", DurationToString(time.Minute))
	assert.Equal(t, "m", DurationToString(time.Minute*10))
	assert.Equal(t, "h", DurationToString(time.Hour))
	assert.Equal(t, "h", DurationToString(time.Hour*10))
	assert.Equal(t, "s", DurationToString(time.Second))
	assert.Equal(t, "s", DurationToString(time.Second*10))
	assert.Equal(t, "us", DurationToString(time.Microsecond*10))
	assert.Equal(t, "us", DurationToString(time.Microsecond))
	assert.Equal(t, "ms", DurationToString(time.Millisecond*10))
	assert.Equal(t, "ms", DurationToString(time.Millisecond))
	assert.Equal(t, "ns", DurationToString(1))
}

func ExampleStopWatch_Start() {
	scope := NewTestScope()
	stopWatch, _ := scope.NewStopWatch("test", "This is a test stop watch", time.Millisecond)

	{
		timer := stopWatch.Start()
		defer timer.Stop()

		// Do the operation you want to measure
		time.Sleep(time.Second)
	}
}

func TestNewScope(t *testing.T) {
	assert.Panics(t, func() {
		NewScope("")
	})
	s := NewScope("test")
	assert.Equal(t, "test:", s.CurrentScope())
	assert.Equal(t, "test:hello:", s.NewSubScope("hello").CurrentScope())
	assert.Panics(t, func() {
		s.NewSubScope("")
	})
	assert.Equal(t, "test:timer_x", s.NewScopedMetricName("timer_x"))
	assert.Equal(t, "test:hello:timer:", s.NewSubScope("hello").NewSubScope("timer").CurrentScope())
	assert.Equal(t, "test:hello:timer:", s.NewSubScope("hello").NewSubScope("timer:").CurrentScope())
	assert.Equal(t, "test:k8s_array:test_1:", s.NewSubScope("k8s-array").NewSubScope("test-1:").CurrentScope())
}

func TestMetricsScope(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	scope := NewScopeWithProvider("root", provider).NewSubScope("child")
	h := scope.MustNewHistogramVecWithOptions("latency", "Latency", HistogramOptions{Buckets: []float64{1, 5}}, "method")
	h.WithLabelValues("get").Observe(2)
	_, err := h.GetMetricWith(map[string]string{"wrong": "get"})
	require.Error(t, err)
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &data))
	require.Len(t, data.ScopeMetrics, 1)
	require.Len(t, data.ScopeMetrics[0].Metrics, 1)
	m := data.ScopeMetrics[0].Metrics[0]
	require.Equal(t, "root.child.latency", m.Name)
	points := m.Data.(metricdata.Histogram[float64]).DataPoints
	require.Len(t, points, 1)
	require.Equal(t, []uint64{0, 1, 0}, points[0].BucketCounts)
}

func TestStopWatch_Start(t *testing.T) {
	scope := NewTestScope()
	s, e := scope.NewStopWatch("yt"+rand.String(3), "timer", time.Millisecond)
	assert.NoError(t, e)
	assert.Equal(t, time.Millisecond, s.outputScale)
	i := s.Start()
	assert.Equal(t, time.Millisecond, i.outputScale)
	assert.NotNil(t, i.start)
	i.Stop()
}

func TestStopWatch_Observe(t *testing.T) {
	scope := NewTestScope()
	s, e := scope.NewStopWatch("yt"+rand.String(3), "timer", time.Millisecond)
	assert.NoError(t, e)
	assert.Equal(t, time.Millisecond, s.outputScale)
	s.Observe(time.Now(), time.Now().Add(time.Second))
}

func TestStopWatch_Time(t *testing.T) {
	scope := NewTestScope()
	s, e := scope.NewStopWatch("yt"+rand.String(3), "timer", time.Millisecond)
	assert.NoError(t, e)
	assert.Equal(t, time.Millisecond, s.outputScale)
	s.Time(func() {
	})
}

func TestStopWatchVec_WithLabelValues(t *testing.T) {
	scope := NewTestScope()
	v, e := scope.NewStopWatchVec("yt"+rand.String(3), "timer", time.Millisecond, "workflow", "label")
	assert.NoError(t, e)
	assert.Equal(t, time.Millisecond, v.outputScale)
	s := v.WithLabelValues("my_wf", "something")
	assert.NotNil(t, s)
	i := s.Start()
	assert.Equal(t, time.Millisecond, i.outputScale)
	assert.NotNil(t, i.start)
	i.Stop()
}

func TestHistogramStopWatch_Start(t *testing.T) {
	scope := NewTestScope()
	stopwatch, err := scope.NewHistogramStopWatch("yt"+rand.String(3), "timer")
	assert.NoError(t, err)
	assert.Equal(t, time.Second, stopwatch.outputScale)
	timer := stopwatch.Start()
	assert.Equal(t, time.Second, timer.outputScale)
	assert.NotNil(t, timer.start)
}

func TestHistogramStopWatch_Observe(t *testing.T) {
	scope := NewTestScope()
	stopwatch, err := scope.NewHistogramStopWatch("yt"+rand.String(3), "timer")
	assert.NoError(t, err)
	assert.Equal(t, time.Second, stopwatch.outputScale)
	stopwatch.Observe(time.Now(), time.Now().Add(time.Second))
}

func TestHistogramStopWatch_Time(t *testing.T) {
	scope := NewTestScope()
	stopwatch, err := scope.NewHistogramStopWatch("yt"+rand.String(3), "timer")
	assert.NoError(t, err)
	assert.Equal(t, time.Second, stopwatch.outputScale)
	stopwatch.Time(func() {
	})
}

func TestHistogramStopWatchVec_WithLabelValues(t *testing.T) {
	scope := NewTestScope()
	vec, err := scope.NewHistogramStopWatchVec("yt"+rand.String(3), "timer", "workflow", "label")
	assert.NoError(t, err)
	assert.Equal(t, time.Second, vec.outputScale)
	stopwatch := vec.WithLabelValues("my_wf", "something")
	assert.NotNil(t, stopwatch)
	i := stopwatch.Start()
	assert.Equal(t, time.Second, i.outputScale)
	assert.NotNil(t, i.start)
	i.Stop()
}
