package promutils

import (
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"k8s.io/apimachinery/pkg/util/rand"
)

const defaultScopeDelimiterStr = ":"
const defaultMetricDelimiterStr = "_"

var defaultBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

func panicIfError(err error) {
	if err != nil {
		panic("Failed to register metrics. Error: " + err.Error())
	}
}

// StopWatch records elapsed time with an OpenTelemetry histogram.
// It will scale the output to match the expected time scale (milliseconds, seconds etc)
// NOTE: Do not create a StopWatch object by hand, use a Scope to get a new instance of the StopWatch object
type StopWatch struct {
	Observer
	outputScale time.Duration
}

// Start creates a new Instance of the StopWatch called a Timer that is closeable/stoppable.
// Common pattern to time a scope would be
func (s StopWatch) Start() Timer {
	return Timer{
		start:       time.Now(),
		outputScale: s.outputScale,
		timer:       s.Observer,
	}
}

// Observe records a specified duration between the start and end time
func (s StopWatch) Observe(start, end time.Time) {
	observed := end.Sub(start).Nanoseconds()
	outputScaleDuration := s.outputScale.Nanoseconds()
	if outputScaleDuration == 0 {
		s.Observer.Observe(0)
		return
	}
	scaled := float64(observed) / float64(outputScaleDuration)
	s.Observer.Observe(scaled)
}

// Time Observes/records the time to execute the given function synchronously
func (s StopWatch) Time(f func()) {
	t := s.Start()
	f()
	t.Stop()
}

// Records elapsed time with an OpenTelemetry histogram.
// It will scale the output to match the expected time scale (milliseconds, seconds etc)
// NOTE: Do not create a StopWatch object by hand, use a Scope to get a new instance of the StopWatch object
type StopWatchVec struct {
	*SummaryVec
	outputScale time.Duration
}

// Gets a concrete StopWatch instance that can be used to start a timer and record observations.
func (s StopWatchVec) WithLabelValues(values ...string) StopWatch {
	return StopWatch{
		Observer:    s.SummaryVec.WithLabelValues(values...),
		outputScale: s.outputScale,
	}
}

func (s StopWatchVec) GetMetricWith(labels map[string]string) (StopWatch, error) {
	sVec, err := s.SummaryVec.GetMetricWith(labels)
	if err != nil {
		return StopWatch{}, err
	}
	return StopWatch{
		Observer:    sVec,
		outputScale: s.outputScale,
	}, nil
}

// Records elapsed time with an OpenTelemetry histogram.
// NOTE: Do not create a HistogramStopWatch object by hand, use a Scope to get a new instance of the StopWatch object
type HistogramStopWatch struct {
	StopWatch
}

// Records elapsed time with an OpenTelemetry histogram.
// NOTE: Do not create a HistogramStopWatchVec object by hand, use a Scope to get a new instance of the StopWatch object
type HistogramStopWatchVec struct {
	*HistogramVec
	outputScale time.Duration
}

// Gets a concrete StopWatch instance that can be used to start a timer and record observations.
func (h HistogramStopWatchVec) WithLabelValues(values ...string) HistogramStopWatch {
	return HistogramStopWatch{
		StopWatch: StopWatch{
			Observer:    h.HistogramVec.WithLabelValues(values...),
			outputScale: h.outputScale,
		},
	}
}

func (h HistogramStopWatchVec) GetMetricWith(labels map[string]string) (HistogramStopWatch, error) {
	hVec, err := h.HistogramVec.GetMetricWith(labels)
	if err != nil {
		return HistogramStopWatch{}, err
	}
	return HistogramStopWatch{
		StopWatch{
			Observer:    hVec,
			outputScale: h.outputScale,
		},
	}, nil
}

// Timer is a stoppable instance of a StopWatch or a Timer
// A Timer can only be stopped. On stopping it will output the elapsed duration to the histogram
type Timer struct {
	start       time.Time
	outputScale time.Duration
	timer       Observer
}

// Stop observes the elapsed duration since the creation of the timer. The timer is created using a StopWatch
func (s Timer) Stop() float64 {
	observed := time.Since(s.start).Nanoseconds()
	outputScaleDuration := s.outputScale.Nanoseconds()
	if outputScaleDuration == 0 {
		s.timer.Observe(0)
		return 0
	}
	scaled := float64(observed) / float64(outputScaleDuration)
	s.timer.Observe(scaled)
	return scaled
}

type HistogramOptions struct {
	// Buckets is a list of pre-determined buckets for the histogram
	Buckets []float64
}

// Scope groups related instruments under a common metric name prefix.
type Scope interface {
	NewGauge(name, description string) (Gauge, error)
	MustNewGauge(name, description string) Gauge

	NewGaugeVec(name, description string, labelNames ...string) (*GaugeVec, error)
	MustNewGaugeVec(name, description string, labelNames ...string) *GaugeVec

	NewSummary(name, description string) (Summary, error)
	MustNewSummary(name, description string) Summary

	NewSummaryVec(name, description string, labelNames ...string) (*SummaryVec, error)
	MustNewSummaryVec(name, description string, labelNames ...string) *SummaryVec

	NewHistogram(name, description string) (Histogram, error)
	MustNewHistogram(name, description string) Histogram

	NewHistogramVec(name, description string, labelNames ...string) (*HistogramVec, error)
	MustNewHistogramVec(name, description string, labelNames ...string) *HistogramVec

	NewHistogramVecWithOptions(name, description string, options HistogramOptions, labelNames ...string) (*HistogramVec, error)
	MustNewHistogramVecWithOptions(name, description string, options HistogramOptions, labelNames ...string) *HistogramVec

	NewCounter(name, description string) (Counter, error)
	MustNewCounter(name, description string) Counter

	NewCounterVec(name, description string, labelNames ...string) (*CounterVec, error)
	MustNewCounterVec(name, description string, labelNames ...string) *CounterVec

	NewStopWatch(name, description string, scale time.Duration) (StopWatch, error)
	MustNewStopWatch(name, description string, scale time.Duration) StopWatch

	NewStopWatchVec(name, description string, scale time.Duration, labelNames ...string) (*StopWatchVec, error)
	MustNewStopWatchVec(name, description string, scale time.Duration, labelNames ...string) *StopWatchVec

	NewHistogramStopWatch(name, description string) (HistogramStopWatch, error)
	MustNewHistogramStopWatch(name, description string) HistogramStopWatch

	NewHistogramStopWatchVec(name, description string, labelNames ...string) (*HistogramStopWatchVec, error)
	MustNewHistogramStopWatchVec(name, description string, labelNames ...string) *HistogramStopWatchVec

	NewSubScope(name string) Scope

	CurrentScope() string

	NewScopedMetricName(name string) string
}

type metricsScope struct {
	scope string
	meter metric.Meter
}

func (m metricsScope) NewGauge(name, description string) (Gauge, error) {
	v, err := m.NewGaugeVec(name, description)
	if err != nil {
		return nil, err
	}
	return v.WithLabelValues(), nil
}

func (m metricsScope) MustNewGauge(name, description string) Gauge {
	v, err := m.NewGauge(name, description)
	panicIfError(err)
	return v
}

func (m metricsScope) NewGaugeVec(name, description string, labelNames ...string) (*GaugeVec, error) {
	i, err := m.meter.Float64Gauge(m.instrumentName(name), metric.WithDescription(description))
	if err != nil {
		return nil, err
	}
	return newGaugeVec(i, labelNames), nil
}

func (m metricsScope) MustNewGaugeVec(name, description string, labelNames ...string) *GaugeVec {
	v, err := m.NewGaugeVec(name, description, labelNames...)
	panicIfError(err)
	return v
}

func (m metricsScope) NewCounter(name, description string) (Counter, error) {
	v, err := m.NewCounterVec(name, description)
	if err != nil {
		return nil, err
	}
	return v.WithLabelValues(), nil
}

func (m metricsScope) MustNewCounter(name, description string) Counter {
	v, err := m.NewCounter(name, description)
	panicIfError(err)
	return v
}

func (m metricsScope) NewCounterVec(name, description string, labelNames ...string) (*CounterVec, error) {
	i, err := m.meter.Float64Counter(m.instrumentName(name), metric.WithDescription(description))
	if err != nil {
		return nil, err
	}
	return newCounterVec(i, labelNames), nil
}

func (m metricsScope) MustNewCounterVec(name, description string, labelNames ...string) *CounterVec {
	v, err := m.NewCounterVec(name, description, labelNames...)
	panicIfError(err)
	return v
}

func (m metricsScope) NewHistogram(name, description string) (Histogram, error) {
	v, err := m.NewHistogramVec(name, description)
	if err != nil {
		return nil, err
	}
	return v.WithLabelValues(), nil
}

func (m metricsScope) MustNewHistogram(name, description string) Histogram {
	v, err := m.NewHistogram(name, description)
	panicIfError(err)
	return v
}

func (m metricsScope) NewHistogramVec(name, description string, labelNames ...string) (*HistogramVec, error) {
	return m.NewHistogramVecWithOptions(name, description, HistogramOptions{Buckets: defaultBuckets}, labelNames...)
}

func (m metricsScope) MustNewHistogramVec(name, description string, labelNames ...string) *HistogramVec {
	v, err := m.NewHistogramVec(name, description, labelNames...)
	panicIfError(err)
	return v
}

func (m metricsScope) NewSummary(name, description string) (Summary, error) {
	v, err := m.NewSummaryVec(name, description)
	if err != nil {
		return nil, err
	}
	return v.WithLabelValues(), nil
}

func (m metricsScope) MustNewSummary(name, description string) Summary {
	v, err := m.NewSummary(name, description)
	panicIfError(err)
	return v
}

func (m metricsScope) NewSummaryVec(name, description string, labelNames ...string) (*SummaryVec, error) {
	i, err := m.meter.Float64Histogram(m.instrumentName(name), metric.WithDescription(description))
	if err != nil {
		return nil, err
	}
	return newHistogramVec(i, labelNames), nil
}

func (m metricsScope) MustNewSummaryVec(name, description string, labelNames ...string) *SummaryVec {
	v, err := m.NewSummaryVec(name, description, labelNames...)
	panicIfError(err)
	return v
}

func (m metricsScope) instrumentName(name string) string {
	return strings.ReplaceAll(m.NewScopedMetricName(name), ":", ".")
}

func (m metricsScope) NewHistogramVecWithOptions(name, description string, options HistogramOptions, labelNames ...string) (*HistogramVec, error) {
	i, err := m.meter.Float64Histogram(m.instrumentName(name), metric.WithDescription(description), metric.WithExplicitBucketBoundaries(options.Buckets...))
	if err != nil {
		return nil, err
	}
	return newHistogramVec(i, labelNames), nil
}

func (m metricsScope) MustNewHistogramVecWithOptions(name, description string, options HistogramOptions, labelNames ...string) *HistogramVec {
	v, err := m.NewHistogramVecWithOptions(name, description, options, labelNames...)
	panicIfError(err)
	return v
}

func (m metricsScope) NewStopWatch(name, description string, scale time.Duration) (StopWatch, error) {
	vec, err := m.NewStopWatchVec(name, description, scale)
	if err != nil {
		return StopWatch{}, err
	}
	return vec.WithLabelValues(), nil
}

func (m metricsScope) MustNewStopWatch(name, description string, scale time.Duration) StopWatch {
	s, err := m.NewStopWatch(name, description, scale)
	panicIfError(err)
	return s
}

func (m metricsScope) NewStopWatchVec(name, description string, scale time.Duration, labelNames ...string) (*StopWatchVec, error) {
	if !strings.HasSuffix(name, defaultMetricDelimiterStr) {
		name += defaultMetricDelimiterStr
	}
	name += DurationToString(scale)
	unit := DurationToString(scale)
	if unit == "m" {
		unit = "min"
	}
	histogram, err := m.meter.Float64Histogram(m.instrumentName(name), metric.WithDescription(description), metric.WithUnit(unit))
	if err != nil {
		return &StopWatchVec{}, err
	}

	return &StopWatchVec{
		SummaryVec:  newHistogramVec(histogram, labelNames),
		outputScale: scale,
	}, nil
}

func (m metricsScope) MustNewStopWatchVec(name, description string, scale time.Duration, labelNames ...string) *StopWatchVec {
	s, err := m.NewStopWatchVec(name, description, scale, labelNames...)
	panicIfError(err)
	return s
}

func (m metricsScope) NewHistogramStopWatch(name, description string) (HistogramStopWatch, error) {
	h, err := m.NewHistogram(name, description)
	if err != nil {
		return HistogramStopWatch{}, err
	}

	return HistogramStopWatch{
		StopWatch: StopWatch{
			Observer:    h,
			outputScale: time.Second,
		},
	}, nil
}

func (m metricsScope) MustNewHistogramStopWatch(name, description string) HistogramStopWatch {
	s, err := m.NewHistogramStopWatch(name, description)
	panicIfError(err)
	return s
}

func (m metricsScope) NewHistogramStopWatchVec(name, description string, labelNames ...string) (*HistogramStopWatchVec, error) {
	h, err := m.NewHistogramVec(name, description, labelNames...)
	if err != nil {
		return &HistogramStopWatchVec{}, err
	}

	return &HistogramStopWatchVec{
		HistogramVec: h,
		outputScale:  time.Second,
	}, nil
}

func (m metricsScope) MustNewHistogramStopWatchVec(name, description string, labelNames ...string) *HistogramStopWatchVec {
	h, err := m.NewHistogramStopWatchVec(name, description, labelNames...)
	panicIfError(err)
	return h
}

func (m metricsScope) CurrentScope() string {
	return m.scope
}

// NewScopedMetricName creates a metric name under the scope. Scope will always have a defaultScopeDelimiterRune as the
// last character
func (m metricsScope) NewScopedMetricName(name string) string {
	if name == "" {
		panic("metric name cannot be an empty string")
	}

	return SanitizeMetricName(m.scope + name)
}

func (m metricsScope) NewSubScope(subscopeName string) Scope {
	if subscopeName == "" {
		panic("scope name cannot be an empty string")
	}

	// If the last character of the new subscope is already a defaultScopeDelimiterRune, do not add anything
	if !strings.HasSuffix(subscopeName, defaultScopeDelimiterStr) {
		subscopeName += defaultScopeDelimiterStr
	}

	// Always add a new defaultScopeDelimiterRune to every scope name
	return metricsScope{scope: SanitizeMetricName(m.scope + subscopeName), meter: m.meter}
}

// NewScope creates a new scope in the format `name + defaultScopeDelimiterRune`
// If the last character is already a defaultScopeDelimiterRune, then it does not add it to the scope name
func NewScope(name string) Scope {
	return NewScopeWithProvider(name, otel.GetMeterProvider())
}

// NewScopeWithProvider attributes instruments to the service that owns the scope.
func NewScopeWithProvider(name string, provider metric.MeterProvider) Scope {
	if name == "" {
		panic("base scope for a metric cannot be an empty string")
	}

	// If the last character of the new subscope is already a defaultScopeDelimiterRune, do not add anything
	if !strings.HasSuffix(name, defaultScopeDelimiterStr) {
		name += defaultScopeDelimiterStr
	}

	return metricsScope{
		scope: SanitizeMetricName(name), meter: provider.Meter("github.com/flyteorg/flyte/v2/flytestdlib"),
	}
}

// SanitizeMetricName ensures the generates metric name is compatible with the scoped naming convention.
func SanitizeMetricName(name string) string {
	out := strings.Builder{}
	for i, b := range name {
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == ':' || (b >= '0' && b <= '9' && i > 0) {
			out.WriteRune(b)
		} else if b == '-' {
			out.WriteRune('_')
		}
	}

	return out.String()
}

// NewTestScope returns a randomly-named scope for use in tests.
func NewTestScope() Scope {
	return NewScope("test" + rand.String(6))
}

// DurationToString converts the duration to a string suffix that indicates the scale of the timer.
func DurationToString(duration time.Duration) string {
	if duration >= time.Hour {
		return "h"
	}
	if duration >= time.Minute {
		return "m"
	}
	if duration >= time.Second {
		return "s"
	}
	if duration >= time.Millisecond {
		return "ms"
	}
	if duration >= time.Microsecond {
		return "us"
	}
	return "ns"
}
