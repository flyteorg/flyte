package promutils

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type Observer interface{ Observe(float64) }
type Summary = Observer
type Histogram = Observer
type Counter interface {
	Inc()
	Add(float64)
}
type Gauge interface {
	Inc()
	Dec()
	Set(float64)
	Add(float64)
	Sub(float64)
	SetToCurrentTime()
}

// Vector binds a fixed set of attribute keys to an instrument.
type Vector[T any] struct {
	keys []string
	bind func(attribute.Set) T
}

func (v *Vector[T]) WithLabelValues(values ...string) T {
	if len(values) != len(v.keys) {
		panic("incorrect number of metric label values")
	}
	attrs := make([]attribute.KeyValue, len(values))
	for i, key := range v.keys {
		attrs[i] = attribute.String(key, values[i])
	}
	return v.bind(attribute.NewSet(attrs...))
}

func (v *Vector[T]) GetMetricWith(labels map[string]string) (T, error) {
	var zero T
	if len(labels) != len(v.keys) {
		return zero, fmt.Errorf("expected %d metric labels, got %d", len(v.keys), len(labels))
	}
	values := make([]string, len(v.keys))
	for i, k := range v.keys {
		value, ok := labels[k]
		if !ok {
			return zero, fmt.Errorf("missing metric label %q", k)
		}
		values[i] = value
	}
	return v.WithLabelValues(values...), nil
}

func (v *Vector[T]) With(labels map[string]string) T {
	m, err := v.GetMetricWith(labels)
	panicIfError(err)
	return m
}

type CounterVec = Vector[Counter]
type HistogramVec = Vector[Observer]
type SummaryVec = HistogramVec
type GaugeVec = Vector[Gauge]

type counter struct {
	instrument metric.Float64Counter
	attrs      metric.MeasurementOption
}

func (c counter) Inc() { c.Add(1) }
func (c counter) Add(n float64) {
	if n < 0 {
		panic("negative counter increment")
	}
	c.instrument.Add(context.Background(), n, c.attrs)
}

func newCounterVec(i metric.Float64Counter, keys []string) *CounterVec {
	return &CounterVec{keys, func(a attribute.Set) Counter { return counter{i, metric.WithAttributeSet(a)} }}
}

type observer struct {
	instrument metric.Float64Histogram
	attrs      metric.MeasurementOption
}

func (h observer) Observe(n float64) { h.instrument.Record(context.Background(), n, h.attrs) }
func newHistogramVec(i metric.Float64Histogram, keys []string) *HistogramVec {
	return &HistogramVec{keys, func(a attribute.Set) Observer { return observer{i, metric.WithAttributeSet(a)} }}
}

// Gauge callers can mix absolute values and deltas. Serialize updates and recording
// so concurrent increments cannot overwrite a later observation with an older one.
type gauge struct {
	mu         sync.Mutex
	value      float64
	instrument metric.Float64Gauge
	attrs      metric.MeasurementOption
}

func (g *gauge) Set(n float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.value = n
	g.instrument.Record(context.Background(), g.value, g.attrs)
}

func (g *gauge) Add(n float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.value += n
	g.instrument.Record(context.Background(), g.value, g.attrs)
}

func (g *gauge) Inc()              { g.Add(1) }
func (g *gauge) Dec()              { g.Add(-1) }
func (g *gauge) Sub(n float64)     { g.Add(-n) }
func (g *gauge) SetToCurrentTime() { g.Set(float64(time.Now().UnixNano()) / 1e9) }
func newGaugeVec(i metric.Float64Gauge, keys []string) *GaugeVec {
	var mu sync.Mutex
	series := make(map[attribute.Distinct]*gauge)
	return &GaugeVec{keys, func(a attribute.Set) Gauge {
		mu.Lock()
		defer mu.Unlock()
		key := a.Equivalent()
		if g := series[key]; g != nil {
			return g
		}
		g := &gauge{instrument: i, attrs: metric.WithAttributeSet(a)}
		series[key] = g
		return g
	}}
}
